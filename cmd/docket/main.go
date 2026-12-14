// Command docket is a single binary exposing Gmail and Google Calendar as
// composable subcommands with structured output, designed to be driven by
// an LLM agent. See docket-design.md for the full design.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/emersion/go-webdav/caldav"
	"github.com/teambition/rrule-go"
	"golang.org/x/oauth2"
	"google.golang.org/api/gmail/v1"

	"github.com/zachpmanson/docket/gmail/auth"
	"github.com/zachpmanson/docket/gmail/cal"
	"github.com/zachpmanson/docket/gmail/mail"
	"github.com/zachpmanson/docket/internal/out"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "__guarded" {
		os.Exit(runGuarded(os.Args[2], os.Args[3:]))
	}
	os.Exit(run(os.Args[1:]))
}

type accountContextKey struct{}

func accountFromContext(ctx context.Context) string {
	account, _ := ctx.Value(accountContextKey{}).(string)
	return account
}

// extractAccountFlag accepts --account before or after the command and keeps
// the subcommand flag sets focused on their own options.
func extractAccountFlag(args []string) ([]string, string, error) {
	var filtered []string
	account := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			filtered = append(filtered, args[i:]...)
			break
		}
		if arg == "--account" || arg == "-account" {
			if account != "" || i+1 >= len(args) {
				return nil, "", fmt.Errorf("--account requires one value and may be used once")
			}
			i++
			account = args[i]
			if account == "" || strings.HasPrefix(account, "-") {
				return nil, "", fmt.Errorf("--account requires an account name, not another flag")
			}
			continue
		}
		if strings.HasPrefix(arg, "--account=") || strings.HasPrefix(arg, "-account=") {
			if account != "" {
				return nil, "", fmt.Errorf("--account may be used once")
			}
			account = strings.SplitN(arg, "=", 2)[1]
			if account == "" {
				return nil, "", fmt.Errorf("--account must not be empty")
			}
			continue
		}
		filtered = append(filtered, arg)
		// A flag's value is data, even when it spells --account=work. Match
		// flag.FlagSet's bool/value rules rather than stealing subject/query/
		// body-file values and accidentally authorizing a different account.
		if strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") {
			switch strings.TrimLeft(arg, "-") {
			case "confirm", "dry-run", "verbose", "all", "html", "unread", "reply-all", "all-day", "stdout", "help", "h":
			default:
				if i+1 < len(args) {
					i++
					filtered = append(filtered, args[i])
				}
			}
		}
	}
	return filtered, account, nil
}

func run(args []string) int {
	args, account, err := extractAccountFlag(args)
	if err != nil {
		return usageError(err.Error(), "docket [--account <name>] <auth|mail|cal> <subcommand> [flags]")
	}
	if len(args) < 1 {
		return usageError("missing command", "docket [--account <name>] <auth|mail|cal> <subcommand> [flags]")
	}

	ctx := context.WithValue(context.Background(), accountContextKey{}, account)

	switch args[0] {
	case "auth":
		return runAuth(ctx, args[1:])
	case "mail":
		return runMail(ctx, args[1:])
	case "cal":
		return runCal(ctx, args[1:])
	default:
		return usageError(
			fmt.Sprintf("unknown command %q", args[0]),
			"docket <auth|mail|cal> <subcommand> [flags]; valid commands: auth, mail, cal")
	}
}

// usageError produces an LLM-friendly usage failure: what was wrong with
// this invocation, and what a corrected call looks like. See
// docket-design.md §1 principle 7.
func usageError(problem, correctUsage string) int {
	msg := fmt.Sprintf("%s. Usage: %s", problem, correctUsage)
	return out.Fail(out.ExitUsage, "USAGE_ERROR", msg, false)
}

// newFlagSet builds a FlagSet for a subcommand with its default usage
// output suppressed. Without this, the standard library prints its own
// "flag provided but not defined" + flag-by-flag usage text straight to
// stderr on every parse error — noise that duplicates (inconsistently
// formatted) what usageError already puts in the JSON envelope. See
// docket-design.md §1 principle 7: errors are for the agent, not a
// terminal, and every response should be the one structured envelope.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// writeGate keeps confirmation/dry-run separate from the early permission
// preflight. Recheck the same config snapshot and deployment upper bounds before
// emitting a preview or executing; never resolve a different account here.
func writeGate(ctx context.Context, confirm, dryRun bool, preview any, rerun string) (proceed bool, code int) {
	policy, ok := ctx.Value(policyContextKey{}).(*commandPolicy)
	if !ok {
		return false, permissionFailure(fmt.Errorf("command has not passed permission preflight"))
	}
	account := accountFromContext(ctx)
	if err := policy.config.CheckPermission(account, policy.operation, nil); err != nil {
		return false, permissionFailure(err)
	}
	if dryRun {
		return false, out.Emit(map[string]any{"dry_run": true, "preview": preview})
	}
	if !confirm {
		if account != "" {
			rerun = withOptionalFlag(rerun, "account", account)
		}
		return false, out.Fail(out.ExitConfirmMissing, "CONFIRM_REQUIRED",
			"this is a mutating command and requires --confirm to execute; re-run exactly as "+
				"shown but with --confirm added: "+rerun, false)
	}
	return true, out.ExitOK
}

// calOwnEventsOnly reports whether this deployment restricts cal update/
// delete to events docket itself created (see docket-design.md §5's "soft
// write" mode) — a middle ground between fully read-only and full write
// access, e.g. for an agent that should manage its own calendar entries but
// never touch anything a human created directly.
func calOwnEventsOnly() bool {
	return os.Getenv("DOCKET_CAL_OWN_EVENTS_ONLY") != ""
}

// withOptionalFlag appends --name "value" to cmd if value is non-empty, for
// building a --confirm rerun hint that reflects every flag the agent
// actually passed — dropping one here means the "re-run exactly as shown"
// promise in writeGate silently produces a different result than what was
// just previewed.
func withOptionalFlag(cmd, name, value string) string {
	if value == "" {
		return cmd
	}
	return fmt.Sprintf("%s --%s %q", cmd, name, value)
}

// splitCommaList splits a comma-separated flag value, trimming whitespace
// and dropping empty entries, so "" and ",," both yield an empty slice
// rather than a slice of empty strings.
func splitCommaList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// readBodyFile reads path, or stdin if path is "-".
func readBodyFile(path string) (string, error) {
	if path == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("reading body from stdin: %w", err)
		}
		return string(b), nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading --body-file %q: %w", path, err)
	}
	return string(b), nil
}

func runAuth(ctx context.Context, args []string) int {
	var code int
	ctx, code = authorizeCommand(ctx, "auth", args)
	if code != out.ExitOK {
		return code
	}
	if len(args) < 1 {
		return usageError("missing auth subcommand", "docket auth <login|add|whoami|import|export|list|accounts|remove>")
	}
	switch args[0] {
	case "login":
		return cmdLogin(ctx, args[1:])
	case "add":
		if accountFromContext(ctx) == "" {
			return usageError("auth add requires --account <name>", "docket auth add --account <name>")
		}
		return cmdLogin(ctx, args[1:])
	case "whoami":
		return cmdWhoAmI(ctx)
	case "import":
		return cmdImport(ctx)
	case "export":
		return cmdExport(ctx)
	case "accounts":
		return cmdAccounts(ctx)
	case "list":
		return cmdAccounts(ctx)
	case "remove":
		return cmdRemoveAccount(ctx, args[1:])
	default:
		return usageError(
			fmt.Sprintf("unknown auth subcommand %q", args[0]),
			"docket auth <login|add|whoami|import|export|list|accounts|remove>")
	}
}

func runMail(ctx context.Context, args []string) int {
	var code int
	ctx, code = authorizeCommand(ctx, "mail", args)
	if code != out.ExitOK {
		return code
	}
	if len(args) < 1 {
		return usageError("missing mail subcommand",
			"docket mail <search|list|read|thread|attachment|send|reply|label|label-create> [flags]")
	}
	switch args[0] {
	case "search":
		return cmdMailSearch(ctx, args[1:])
	case "list":
		return cmdMailList(ctx, args[1:])
	case "read":
		return cmdMailRead(ctx, args[1:])
	case "thread":
		return cmdMailThread(ctx, args[1:])
	case "attachment":
		return cmdMailAttachment(ctx, args[1:])
	case "send":
		return cmdMailSend(ctx, args[1:])
	case "reply":
		return cmdMailReply(ctx, args[1:])
	case "label":
		return cmdMailLabel(ctx, args[1:])
	case "label-create":
		return cmdMailLabelCreate(ctx, args[1:])
	default:
		return usageError(
			fmt.Sprintf("unknown mail subcommand %q", args[0]),
			"docket mail <search|list|read|thread|attachment|send|reply|label|label-create> [flags]")
	}
}

func runCal(ctx context.Context, args []string) int {
	var code int
	ctx, code = authorizeCommand(ctx, "cal", args)
	if code != out.ExitOK {
		return code
	}
	if len(args) < 1 {
		return usageError("missing cal subcommand",
			"docket cal <list|agenda|search|show|freebusy|find-slot|create|update|delete> [flags]")
	}
	switch args[0] {
	case "list":
		return cmdCalList(ctx, args[1:])
	case "agenda":
		return cmdCalAgenda(ctx, args[1:])
	case "search":
		return cmdCalSearch(ctx, args[1:])
	case "show":
		return cmdCalShow(ctx, args[1:])
	case "freebusy":
		return cmdCalFreeBusy(ctx, args[1:])
	case "find-slot":
		return cmdCalFindSlot(ctx, args[1:])
	case "create":
		return cmdCalCreate(ctx, args[1:])
	case "update":
		return cmdCalUpdate(ctx, args[1:])
	case "delete":
		return cmdCalDelete(ctx, args[1:])
	default:
		return usageError(
			fmt.Sprintf("unknown cal subcommand %q", args[0]),
			"docket cal <list|agenda|search|show|freebusy|find-slot|create|update|delete> [flags]")
	}
}

// --- auth ---

func parseLoginPort(args []string) (int, error) {
	fs := newFlagSet("auth login")
	port := fs.Int("port", auth.DefaultLoginPort, "loopback listener port (1-65535)")
	if err := fs.Parse(args); err != nil {
		return 0, err
	}
	if fs.NArg() != 0 {
		return 0, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *port < 1 || *port > 65535 {
		return 0, fmt.Errorf("--port must be between 1 and 65535")
	}
	return *port, nil
}

func cmdLogin(ctx context.Context, args []string) int {
	return loginWith(ctx, args, auth.LoginWithPort)
}

// loginWith keeps tests entirely offline, including successful consent paths.
func loginWith(ctx context.Context, args []string, login func(context.Context, auth.Provider, int) (*oauth2.Token, error)) int {
	port, err := parseLoginPort(args)
	if err != nil {
		return usageError(err.Error(), "docket auth login [--account <name>] [--port <1-65535>]")
	}
	account, err := auth.LoginAccount(accountFromContext(ctx))
	if err != nil {
		return out.Fail(out.ExitUsage, "ACCOUNT_SELECTION", err.Error(), false)
	}
	cfg, err := configFromContext(ctx)
	if err != nil {
		return out.Fail(out.ExitError, "CONFIG_ERROR", err.Error(), false)
	}

	if agentAuthMode() {
		if err := auth.CheckNewAccount(account); err != nil {
			return out.Fail(out.ExitUsage, "ACCOUNT_SELECTION", err.Error(), false)
		}
	}
	tok, err := login(ctx, cfg.Provider, port)
	if err != nil {
		return out.Fail(out.ExitAuthRequired, "AUTH_FAILED", err.Error(), false)
	}

	if agentAuthMode() {
		if err := auth.InstallNewAccount(account, tok); err != nil {
			return out.Fail(out.ExitError, "ACCOUNT_INSTALL", err.Error(), false)
		}
	} else {
		path, err := auth.AccountTokenPath(account)
		if err != nil {
			return out.Fail(out.ExitError, "TOKEN_PATH", err.Error(), false)
		}
		if err := auth.SaveToken(tok, path); err != nil {
			return out.Fail(out.ExitError, "TOKEN_WRITE", err.Error(), false)
		}
		if err := auth.RegisterAccount(account, ""); err != nil {
			return out.Fail(out.ExitError, "ACCOUNT_REGISTER", err.Error(), false)
		}
	}

	return out.Emit(map[string]any{"status": "logged in", "account": account})
}

// accountSelectionFail renders a profile-selection failure as a usage error,
// so a caller who omitted or mistyped --account is told to fix the invocation
// rather than to log in again. Reports false for anything else, leaving those
// errors to the caller's own classification.
func accountSelectionFail(err error) (int, bool) {
	var selection *auth.SelectionError
	if errors.As(err, &selection) {
		return out.Fail(out.ExitUsage, "ACCOUNT_SELECTION", err.Error(), false), true
	}
	return 0, false
}

func cmdWhoAmI(ctx context.Context) int {
	cfg, err := configFromContext(ctx)
	if err != nil {
		return out.Fail(out.ExitError, "CONFIG_ERROR", err.Error(), false)
	}
	src, err := auth.TokenSourceForAccount(ctx, cfg, accountFromContext(ctx))
	if err != nil {
		if code, ok := accountSelectionFail(err); ok {
			return code
		}
		return out.Fail(out.ExitAuthRequired, "AUTH_REQUIRED", err.Error()+
			" (run `docket auth login --account <name>` first)", false)
	}
	who, err := auth.WhoAmIFromToken(ctx, src)
	if err != nil {
		return out.Fail(out.ExitAuthRequired, "AUTH_EXPIRED", err.Error(), true)
	}
	return out.Emit(who)
}

func cmdImport(ctx context.Context) int {
	account, err := auth.LoginAccount(accountFromContext(ctx))
	if err != nil {
		return out.Fail(out.ExitUsage, "ACCOUNT_SELECTION", err.Error(), false)
	}
	if err := auth.ImportTokenForAccount(os.Stdin, account); err != nil {
		return out.Fail(out.ExitError, "IMPORT_FAILED", err.Error(), false)
	}
	return out.Emit(map[string]any{"status": "imported"})
}

func cmdExport(ctx context.Context) int {
	account, err := auth.ResolveAccount(accountFromContext(ctx))
	if err != nil {
		return out.Fail(out.ExitUsage, "ACCOUNT_SELECTION", err.Error(), false)
	}
	if err := auth.ExportTokenForAccount(os.Stdout, account); err != nil {
		return out.Fail(out.ExitError, "EXPORT_FAILED", err.Error(), false)
	}
	return out.ExitOK
}

func cmdAccounts(ctx context.Context) int {
	policy, ok := ctx.Value(policyContextKey{}).(*commandPolicy)
	if !ok {
		return permissionFailure(fmt.Errorf("command has not passed permission preflight"))
	}
	accounts := policy.accounts
	if len(accounts) == 0 {
		return out.Emit(map[string]any{"accounts": []any{}})
	}
	cfg, err := configFromContext(ctx)
	if err != nil {
		return out.Fail(out.ExitError, "CONFIG_ERROR", err.Error(), false)
	}
	results := make([]map[string]any, 0, len(accounts))
	for _, account := range accounts {
		item := map[string]any{"name": account, "status": "invalid"}
		if email, err := auth.AccountEmail(account); err == nil && email != "" {
			item["email"] = email
		}
		src, err := auth.TokenSourceForAccount(ctx, cfg, account)
		if err == nil {
			var who *auth.WhoAmI
			who, err = auth.WhoAmIFromToken(ctx, src)
			if err == nil {
				item["email"] = who.Email
				item["status"] = "valid"
				if registerErr := auth.RegisterAccount(account, who.Email); registerErr != nil {
					item["error"] = registerErr.Error()
					item["status"] = "invalid"
				}
			}
		}
		if err != nil {
			item["error"] = err.Error()
		}
		results = append(results, item)
	}
	return out.Emit(map[string]any{"accounts": results})
}

func cmdRemoveAccount(ctx context.Context, args []string) int {
	fs := newFlagSet("auth remove")
	confirm := fs.Bool("confirm", false, "remove the profile (required in agent auth mode)")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket auth remove --account <name> [--confirm]")
	}
	if fs.NArg() != 0 {
		return usageError("unexpected arguments", "docket auth remove --account <name> [--confirm]")
	}
	account := accountFromContext(ctx)
	if account == "" {
		return out.Fail(out.ExitUsage, "ACCOUNT_REQUIRED", "docket auth remove requires --account <name>", false)
	}
	if agentAuthMode() && !*confirm {
		return out.Fail(out.ExitConfirmMissing, "CONFIRM_REQUIRED",
			fmt.Sprintf("removing a profile requires --confirm; re-run: docket auth remove --account %q --confirm", account), false)
	}
	remove := auth.RemoveAccount
	if agentAuthMode() {
		remove = auth.RemoveAccountGuarded
	}
	if err := remove(account); err != nil {
		return out.Fail(out.ExitError, "ACCOUNT_REMOVE_FAILED", err.Error(), false)
	}
	return out.Emit(map[string]any{"status": "removed", "account": account})
}

// --- mail ---

// mailContext builds the Gmail client and label cache shared by every mail
// subcommand. Returns a Fail exit code (never 0) on error.
func mailContext(ctx context.Context) (*gmail.Service, *mail.LabelCache, int) {
	cfg, err := configFromContext(ctx)
	if err != nil {
		return nil, nil, out.Fail(out.ExitError, "CONFIG_ERROR", err.Error(), false)
	}
	src, err := auth.TokenSourceForAccount(ctx, cfg, accountFromContext(ctx))
	if err != nil {
		if code, ok := accountSelectionFail(err); ok {
			return nil, nil, code
		}
		return nil, nil, out.Fail(out.ExitAuthRequired, "AUTH_REQUIRED",
			err.Error()+" (run `docket auth login` first)", false)
	}
	svc, err := mail.NewService(ctx, src)
	if err != nil {
		return nil, nil, out.Fail(out.ExitError, "GMAIL_CLIENT_ERROR", err.Error(), false)
	}
	labels, err := mail.LoadLabels(ctx, svc)
	if err != nil {
		return nil, nil, failMailAPI(err)
	}
	return svc, labels, out.ExitOK
}

// failMailAPI reports a Gmail API error with the cause classified, so a
// caller can tell a rate limit it should wait out from a query it should fix
// or a token a human must re-authorise. See mail.Classify for why an
// unrecognised cause is not claimed to be retryable.
func failMailAPI(err error) int {
	f := mail.Classify(err)
	return out.Fail(f.Exit, f.Code, err.Error(), f.Retryable)
}

// failMailLookup is failMailAPI for a command addressing one message or
// thread, keeping that command's established "not found" code for a genuine
// 404 while letting every other cause report itself. A rate-limited read that
// answered MESSAGE_NOT_FOUND would tell a backfill the message is gone and to
// stop asking for it.
func failMailLookup(notFoundCode string, err error) int {
	f := mail.Classify(err)
	if f.Code == mail.CodeNotFound {
		f.Code = notFoundCode
	}
	return out.Fail(f.Exit, f.Code, err.Error(), f.Retryable)
}

// verboseFlag registers --verbose and its deprecated --all alias, returning a
// getter for the combined value. The flag adds columns to terminal output
// only — JSON always carries every field — so it does nothing for a
// programmatic caller. Beside --limit, the name --all reads as "all results",
// which is not what it selects; it survives as an alias because callers
// already pass it, and dropping it would fail their next invocation.
func verboseFlag(fs *flag.FlagSet) func() bool {
	verbose := fs.Bool("verbose", false,
		"show threading/cc headers in terminal output (JSON output always includes them)")
	all := fs.Bool("all", false, "deprecated alias for --verbose")
	return func() bool { return *verbose || *all }
}

// checkLimit rejects a --limit above mail.MaxLimit as a usage error. It is a
// usage error rather than an API error because retrying the identical command
// can never succeed, and retryable is what a client reads to decide whether
// to back off and try again.
func checkLimit(limit int64, correctUsage string) (code int, ok bool) {
	if limit > mail.MaxLimit {
		return usageError(
			fmt.Sprintf("--limit %d exceeds the maximum of %d; request one page at a time and "+
				"follow page.next_page_token to reach the rest", limit, mail.MaxLimit),
			correctUsage), false
	}
	return out.ExitOK, true
}

// pageOf describes a page of results for the envelope. Gmail's next page
// token is the only truncation signal available, so has_more follows it
// directly: over-reporting one more page that turns out to be empty costs a
// caller one call, whereas under-reporting loses results silently.
func pageOf(result *mail.ListResult, limit int64) *out.Page {
	return &out.Page{
		Returned:      len(result.Envelopes),
		Limit:         limit,
		HasMore:       result.NextPageToken != "",
		NextPageToken: result.NextPageToken,
	}
}

func cmdMailSearch(ctx context.Context, args []string) int {
	const usage = "docket mail search --query \"...\" [--limit 25 (max 500)] " +
		"[--page-token <token>] [--verbose]"

	fs := newFlagSet("mail search")
	query := fs.String("query", "", "Gmail search query, e.g. \"from:emiel is:unread\"")
	limit := fs.Int64("limit", mail.DefaultLimit,
		fmt.Sprintf("results per page (max %d)", mail.MaxLimit))
	pageToken := fs.String("page-token", "",
		"continue an earlier search from its page.next_page_token")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if *query == "" {
		return usageError("--query is required and must not be empty", usage)
	}
	if code, ok := checkLimit(*limit, usage); !ok {
		return code
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	result, err := mail.List(ctx, svc, labels, mail.ListOptions{
		Query: *query, Limit: *limit, PageToken: *pageToken,
	})
	if err != nil {
		return failMailAPI(err)
	}
	return out.EmitResult(out.Result{
		Data:    result.Envelopes,
		Page:    pageOf(result, *limit),
		Verbose: verbose(),
	})
}

func cmdMailList(ctx context.Context, args []string) int {
	const usage = "docket mail list --label INBOX [--limit 25 (max 500)] " +
		"[--page-token <token>] [--unread] [--verbose]"

	fs := newFlagSet("mail list")
	label := fs.String("label", "INBOX", "label name to list, e.g. INBOX")
	limit := fs.Int64("limit", mail.DefaultLimit,
		fmt.Sprintf("results per page (max %d)", mail.MaxLimit))
	pageToken := fs.String("page-token", "",
		"continue an earlier listing from its page.next_page_token")
	unread := fs.Bool("unread", false, "only unread messages")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if code, ok := checkLimit(*limit, usage); !ok {
		return code
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	labelID, ok := labels.ID(*label)
	if !ok {
		return usageError(
			fmt.Sprintf("no label named %q", *label),
			fmt.Sprintf("docket mail list --label <name>; known labels: %v", labels.AllNames()))
	}

	ids := []string{labelID}
	if *unread {
		if unreadID, ok := labels.ID("UNREAD"); ok {
			ids = append(ids, unreadID)
		}
	}

	result, err := mail.List(ctx, svc, labels, mail.ListOptions{
		LabelIDs: ids, Limit: *limit, PageToken: *pageToken,
	})
	if err != nil {
		return failMailAPI(err)
	}
	return out.EmitResult(out.Result{
		Data:    result.Envelopes,
		Page:    pageOf(result, *limit),
		Verbose: verbose(),
	})
}

func cmdMailRead(ctx context.Context, args []string) int {
	const usage = "docket mail read --id <gm-id> [--max-bytes 20000 (0 = no cap)] [--html] [--verbose]"

	fs := newFlagSet("mail read")
	id := fs.String("id", "", "Gmail message id, from a search/list/thread result")
	maxBytes := fs.Int("max-bytes", mail.DefaultMaxBytes,
		"truncate body at this many bytes; 0 returns the whole body")
	withHTML := fs.Bool("html", false,
		"also return the raw text/html part as body_html, with html_status saying whether there was one")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			usage+"; ids come from `mail search`/`mail list` output, not from a subject line or index")
	}
	if *maxBytes < 0 {
		return usageError(
			fmt.Sprintf("--max-bytes %d is negative; pass 0 for no cap, or a positive byte count", *maxBytes),
			usage)
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	msg, err := mail.Read(ctx, svc, labels, *id, mail.ReadOptions{MaxBytes: *maxBytes, IncludeHTML: *withHTML})
	if err != nil {
		return failMailLookup("MESSAGE_NOT_FOUND", err)
	}
	return out.EmitResult(out.Result{Data: msg, Verbose: verbose()})
}

func cmdMailThread(ctx context.Context, args []string) int {
	const usage = "docket mail thread --id <gm-thread-id> [--html [--max-bytes 20000 (0 = no cap)]] [--verbose]"

	fs := newFlagSet("mail thread")
	id := fs.String("id", "", "Gmail thread id, from a search/list/read result's thread_id")
	withHTML := fs.Bool("html", false,
		"return every message's body and raw text/html part, not just its envelope")
	maxBytes := fs.Int("max-bytes", mail.DefaultMaxBytes,
		"with --html, truncate each body at this many bytes; 0 returns whole bodies")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			usage+"; thread ids come from an Envelope's thread_id field, not the message id")
	}
	if *maxBytes < 0 {
		return usageError(
			fmt.Sprintf("--max-bytes %d is negative; pass 0 for no cap, or a positive byte count", *maxBytes),
			usage)
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	thread, err := mail.GetThread(ctx, svc, labels, *id,
		mail.ReadOptions{MaxBytes: *maxBytes, IncludeHTML: *withHTML})
	if err != nil {
		return failMailLookup("THREAD_NOT_FOUND", err)
	}
	return out.EmitResult(out.Result{Data: thread, Verbose: verbose()})
}

// cmdMailAttachment fetches one part's bytes to a file or the JSON response. One part per
// invocation: the Gmail API has no batch attachments endpoint, so fetching
// several in one call would save a subprocess spawn and not a single round
// trip, and it would need a per-part result shape that the envelope's one
// `ok` boolean cannot honestly express — a call where three of five parts are
// gone is neither a success nor a failure. A caller looping over its own
// metadata already has the outcome of each part separately, which is what it
// needs to record which ones are missing.
func cmdMailAttachment(ctx context.Context, args []string) int {
	const usage = "docket mail attachment --id <gm-id> --part <part-id> (--out <path> | --stdout) " +
		"[--max-bytes 10485760 (0 = no cap)]"

	fs := newFlagSet("mail attachment")
	id := fs.String("id", "", "Gmail message id, from a search/list/thread result")
	part := fs.String("part", "", "part id of the attachment, from an attachments entry in `mail read` output")
	outPath := fs.String("out", "", "file to write; relative to DOCKET_ATTACHMENT_ROOT when set; its directory must already exist")
	stdout := fs.Bool("stdout", false, "return content_base64 in the JSON result instead of writing a file")
	maxBytes := fs.Int("max-bytes", mail.DefaultAttachmentMaxBytes,
		"refuse an attachment larger than this many bytes; 0 fetches any size")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			usage+"; ids come from `mail search`/`mail list` output, not from a subject line or index")
	}
	if *part == "" {
		return usageError("--part is required and must not be empty",
			usage+"; part ids come from the attachments list in `mail read` output")
	}
	if fs.NArg() != 0 || (*outPath != "") == *stdout {
		return usageError("choose exactly one of --out <path> and --stdout, with no positional arguments", usage)
	}
	if *maxBytes < 0 {
		return usageError(
			fmt.Sprintf("--max-bytes %d is negative; pass 0 for no cap, or a positive byte count", *maxBytes),
			usage)
	}

	opts := mail.FetchOptions{
		PartID: *part, MaxBytes: *maxBytes, OutPath: *outPath,
		OutputRoot: os.Getenv("DOCKET_ATTACHMENT_ROOT"), ReturnContent: *stdout,
	}
	if opts.OutputRoot == "" {
		for _, env := range []string{"DOCKET_READONLY", "DOCKET_MAIL_READONLY", "DOCKET_CAL_READONLY", "DOCKET_CAL_OWN_EVENTS_ONLY"} {
			if os.Getenv(env) != "" {
				return failMailAttachment(fmt.Errorf("%w: attachment output in a restricted deployment requires an operator-configured DOCKET_ATTACHMENT_ROOT", mail.ErrOutputWrite))
			}
		}
	}
	if !*stdout {
		output, err := opts.PrepareOutput()
		if err != nil {
			return failMailAttachment(err)
		}
		defer output.Close()
	}

	svc, _, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	got, err := mail.FetchAttachment(ctx, svc, *id, opts)
	if err != nil {
		return failMailAttachment(err)
	}
	return out.Emit(got)
}

// failMailAttachment reports a fetch failure with the outcomes a bulk caller
// acts on kept apart: a message that is gone, a part id its stored metadata no
// longer describes, a part with nothing behind it, an attachment it asked not
// to be sent, and a local write that failed. Everything else is Gmail's, and
// Classify separates a rate limit it must wait out from a token a human must
// re-authorise.
//
// Folding any of the first three into MESSAGE_NOT_FOUND would tell a backfill
// walking months-old metadata to give up on a message that is still there.
func failMailAttachment(err error) int {
	switch {
	case errors.Is(err, mail.ErrPartNotFound):
		return out.Fail(out.ExitNotFound, "PART_NOT_FOUND", err.Error(), false)
	case errors.Is(err, mail.ErrAttachmentUnavailable):
		return out.Fail(out.ExitNotFound, "ATTACHMENT_UNAVAILABLE", err.Error(), false)
	case errors.Is(err, mail.ErrAttachmentTooLarge):
		return out.Fail(out.ExitError, "ATTACHMENT_TOO_LARGE", err.Error(), false)
	case errors.Is(err, mail.ErrOutputWrite):
		return out.Fail(out.ExitError, "OUTPUT_WRITE_FAILED", err.Error(), false)
	default:
		return failMailLookup("MESSAGE_NOT_FOUND", err)
	}
}

func cmdMailSend(ctx context.Context, args []string) int {
	fs := newFlagSet("mail send")
	to := fs.String("to", "", "recipient address(es), comma-separated")
	subject := fs.String("subject", "", "subject line")
	bodyFile := fs.String("body-file", "", "path to plain-text body, or - for stdin")
	confirm := fs.Bool("confirm", false, "actually send (required)")
	dryRun := fs.Bool("dry-run", false, "preview without sending")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket mail send --to ... --subject ... --body-file - [--confirm] [--verbose]")
	}
	if *to == "" || *subject == "" || *bodyFile == "" {
		return usageError("--to, --subject, and --body-file are all required",
			"docket mail send --to ... --subject ... --body-file - [--confirm] [--verbose]")
	}
	body, err := readBodyFile(*bodyFile)
	if err != nil {
		return usageError(err.Error(), "docket mail send --to ... --subject ... --body-file - [--confirm]")
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	plan, err := mail.PrepareSend(*to, *subject, mail.Body{Text: body})
	if err != nil {
		return usageError(err.Error(), "docket mail send --to ... --subject ... --body-file - [--confirm]")
	}

	rerun := fmt.Sprintf("docket mail send --to %q --subject %q --body-file %s --confirm", *to, *subject, *bodyFile)
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	env, err := plan.Execute(ctx, svc, labels)
	if err != nil {
		// Not retryable whatever the cause: the Gmail send may have
		// succeeded before the error surfaced, and a caller that backs off
		// and re-runs sends the message twice. A human decides here.
		return out.Fail(out.ExitError, "SEND_FAILED", err.Error(), false)
	}
	return out.EmitResult(out.Result{Data: env, Verbose: verbose()})
}

func cmdMailReply(ctx context.Context, args []string) int {
	fs := newFlagSet("mail reply")
	id := fs.String("id", "", "id of the message being replied to")
	bodyFile := fs.String("body-file", "", "path to plain-text body, or - for stdin")
	replyAll := fs.Bool("reply-all", false, "answer everyone the message was addressed to, not only its sender")
	confirm := fs.Bool("confirm", false, "actually send (required)")
	dryRun := fs.Bool("dry-run", false, "preview without sending")
	verbose := verboseFlag(fs)
	usage := "docket mail reply --id <gm-id> --body-file - [--reply-all] [--confirm] [--verbose]"
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if *id == "" || *bodyFile == "" {
		return usageError("--id and --body-file are both required", usage)
	}
	body, err := readBodyFile(*bodyFile)
	if err != nil {
		return usageError(err.Error(), usage)
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	prepare := mail.PrepareReply
	if *replyAll {
		prepare = mail.PrepareReplyAll
	}
	plan, err := prepare(ctx, svc, *id, mail.Body{Text: body})
	if err != nil {
		return failMailLookup("MESSAGE_NOT_FOUND", err)
	}

	// The gate's re-run line repeats what was asked for, so a reader who confirms
	// from it sends the same message to the same people rather than to a different
	// set than the preview showed.
	rerun := fmt.Sprintf("docket mail reply --id %s --body-file %s --confirm", *id, *bodyFile)
	if *replyAll {
		rerun = fmt.Sprintf("docket mail reply --id %s --body-file %s --reply-all --confirm", *id, *bodyFile)
	}
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	env, err := plan.Execute(ctx, svc, labels)
	if err != nil {
		// Not retryable whatever the cause: the Gmail send may have
		// succeeded before the error surfaced, and a caller that backs off
		// and re-runs sends the message twice. A human decides here.
		return out.Fail(out.ExitError, "SEND_FAILED", err.Error(), false)
	}
	return out.EmitResult(out.Result{Data: env, Verbose: verbose()})
}

func cmdMailLabel(ctx context.Context, args []string) int {
	fs := newFlagSet("mail label")
	id := fs.String("id", "", "message id")
	add := fs.String("add", "", "comma-separated label names to add")
	remove := fs.String("remove", "", "comma-separated label names to remove")
	confirm := fs.Bool("confirm", false, "actually apply the change (required)")
	dryRun := fs.Bool("dry-run", false, "preview without applying")
	verbose := verboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket mail label --id <gm-id> --add Foo --remove INBOX [--confirm] [--verbose]")
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			"docket mail label --id <gm-id> --add Foo --remove INBOX [--confirm] [--verbose]")
	}
	addNames := splitCommaList(*add)
	removeNames := splitCommaList(*remove)
	if len(addNames) == 0 && len(removeNames) == 0 {
		return usageError("at least one of --add or --remove is required",
			"docket mail label --id <gm-id> --add Foo --remove INBOX [--confirm]")
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	plan, err := mail.PrepareLabel(labels, *id, addNames, removeNames)
	if err != nil {
		return usageError(err.Error(),
			"docket mail label --id <gm-id> --add <name> --remove <name> [--confirm]")
	}

	rerun := fmt.Sprintf("docket mail label --id %s --add %q --remove %q --confirm", *id, *add, *remove)
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	env, err := plan.Execute(ctx, svc, labels)
	if err != nil {
		return failMailAPI(err)
	}
	return out.EmitResult(out.Result{Data: env, Verbose: verbose()})
}

// cmdMailLabelCreate creates a user label. An existing label of the same name
// (ignoring case) is returned as is, so re-running it is safe.
func cmdMailLabelCreate(ctx context.Context, args []string) int {
	const usage = "docket mail label-create --name <name> [--confirm] [--dry-run]"
	fs := newFlagSet("mail label-create")
	name := fs.String("name", "", "name of the user label to create")
	confirm := fs.Bool("confirm", false, "actually create the label (required)")
	dryRun := fs.Bool("dry-run", false, "preview without creating")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if fs.NArg() != 0 {
		return usageError(fmt.Sprintf("unexpected argument %q", fs.Arg(0)), usage)
	}
	if strings.TrimSpace(*name) == "" {
		return usageError("--name is required and must not be empty", usage)
	}

	svc, labels, code := mailContext(ctx)
	if code != out.ExitOK {
		return code
	}

	plan, err := mail.PrepareLabelCreate(labels, *name)
	if err != nil {
		return usageError(err.Error(), usage)
	}

	rerun := fmt.Sprintf("docket mail label-create --name %q --confirm", *name)
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	created, err := plan.Execute(ctx, svc)
	if err != nil {
		return failMailAPI(err)
	}
	return out.Emit(created)
}

// --- cal ---

// calDefaultCalendar returns the configured default calendar id, or
// cal.PrimaryCalendar (the account's own calendar) when unset/unreadable.
// feeds the --calendar flag default in every cal subcommand, so the
// config's default_calendar key is what a bare `docket cal create ...`
// targets. An explicit --calendar flag still wins.
func calDefaultCalendar(ctx context.Context) string {
	cfg, err := configFromContext(ctx)
	if err != nil {
		return cal.PrimaryCalendar
	}
	if cfg.DefaultCalendar != "" {
		return cfg.DefaultCalendar
	}
	return cal.PrimaryCalendar
}

// calContext builds the CalDAV client shared by every cal subcommand, and
// resolves "primary" to the account's actual email address — Google's
// CalDAV interface has no literal "primary" calendar id the way the REST
// API does. Returns a Fail exit code (never 0) on error.
func calContext(ctx context.Context, calendarID string) (*caldav.Client, string, int) {
	cfg, err := configFromContext(ctx)
	if err != nil {
		return nil, "", out.Fail(out.ExitError, "CONFIG_ERROR", err.Error(), false)
	}
	src, err := auth.TokenSourceForAccount(ctx, cfg, accountFromContext(ctx))
	if err != nil {
		if code, ok := accountSelectionFail(err); ok {
			return nil, "", code
		}
		return nil, "", out.Fail(out.ExitAuthRequired, "AUTH_REQUIRED",
			err.Error()+" (run `docket auth login` first)", false)
	}
	client, err := cal.NewClient(ctx, src)
	if err != nil {
		return nil, "", out.Fail(out.ExitError, "CALENDAR_CLIENT_ERROR", err.Error(), false)
	}

	resolvedID := calendarID
	if calendarID == cal.PrimaryCalendar {
		who, err := auth.WhoAmIFromToken(ctx, src)
		if err != nil {
			return nil, "", out.Fail(out.ExitAuthRequired, "AUTH_EXPIRED", err.Error(), true)
		}
		resolvedID = cal.ResolveCalendarID(calendarID, who.Email)
	}

	return client, resolvedID, out.ExitOK
}

// calTarget resolves a --calendar value to a CalDAV client plus either a
// concrete resolved calendar id or, for the special value "all", the
// account's home id (its email address, resolved via primary) from which
// every calendar can be enumerated (see cal.ListCalendars).
func calTarget(ctx context.Context, calendarID string) (*caldav.Client, string, bool, int) {
	if calendarID == "all" {
		client, homeID, code := calContext(ctx, cal.PrimaryCalendar)
		return client, homeID, true, code
	}
	client, id, code := calContext(ctx, calendarID)
	return client, id, false, code
}

// requireTZ resolves --tz. Unlike the REST API, Google's CalDAV interface
// has no cheap way to ask a calendar its configured timezone, so --tz is
// required rather than defaulted — silently falling back to the server's
// local zone is exactly the off-by-hours bug docket-design.md §5 warns
// against.
func requireTZ(tzFlag, usage string) (*time.Location, int) {
	if tzFlag == "" {
		return nil, usageError(
			"--tz is required (Google's CalDAV interface can't cheaply report a "+
				"calendar's configured timezone, so it must be given explicitly)",
			usage+" --tz <IANA timezone, e.g. Australia/Melbourne>")
	}
	loc, err := time.LoadLocation(tzFlag)
	if err != nil {
		return nil, usageError(
			fmt.Sprintf("unrecognized --tz %q", tzFlag),
			usage+" --tz <IANA timezone, e.g. Australia/Melbourne>")
	}
	return loc, out.ExitOK
}

// cmdCalList lists collections, not events; no timezone or write gate is needed.
func cmdCalList(ctx context.Context, args []string) int {
	fs := newFlagSet("cal list")
	const usage = "docket [--account <name>] cal list"
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if fs.NArg() != 0 {
		return usageError("cal list accepts no positional arguments", usage)
	}
	client, homeID, code := calContext(ctx, cal.PrimaryCalendar)
	if code != out.ExitOK {
		return code
	}
	calendars, err := cal.DiscoverCalendars(ctx, client, homeID)
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(calendars)
}

func cmdCalSearch(ctx context.Context, args []string) int {
	fs := newFlagSet("cal search")
	query := fs.String("query", "", "text to find in event summary, description, location, or attendees")
	start := fs.String("start", "", "inclusive range start (YYYY-MM-DD or RFC3339)")
	end := fs.String("end", "", "exclusive range end (YYYY-MM-DD or RFC3339)")
	calendarID := fs.String("calendar", cal.PrimaryCalendar, "calendar id (all = every calendar)")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	usage := "docket cal search --query <text> --start <date/time> --end <date/time> [--calendar primary|all] --tz <zone>"
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), usage)
	}
	if strings.TrimSpace(*query) == "" || *start == "" || *end == "" {
		return usageError("--query, --start, and --end are required", usage)
	}
	loc, code := requireTZ(*tz, usage)
	if code != out.ExitOK {
		return code
	}
	parseBound := func(s string) (time.Time, error) {
		if len(s) == len("2006-01-02") {
			return cal.ParseDate(s, loc)
		}
		return cal.ParseTime(s, loc)
	}
	from, err := parseBound(*start)
	if err != nil {
		return usageError(err.Error(), usage)
	}
	to, err := parseBound(*end)
	if err != nil {
		return usageError(err.Error(), usage)
	}
	if !to.After(from) {
		return usageError("--end must be after --start", usage)
	}
	client, target, allCalendars, code := calTarget(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}
	var events []cal.Event
	if allCalendars {
		events, err = cal.AgendaAll(ctx, client, target, from, to, loc)
	} else {
		events, err = cal.Agenda(ctx, client, target, from, to, loc)
	}
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	needle := strings.ToLower(strings.TrimSpace(*query))
	matches := events[:0]
	for _, event := range events {
		text := strings.ToLower(strings.Join([]string{event.Summary, event.Description, event.Location, strings.Join(event.Attendees, " ")}, " "))
		if strings.Contains(text, needle) {
			matches = append(matches, event)
		}
	}
	return out.Emit(matches)
}

func cmdCalAgenda(ctx context.Context, args []string) int {
	fs := newFlagSet("cal agenda")
	days := fs.Int("days", 7, "how many days ahead to list")
	calendarID := fs.String("calendar", cal.PrimaryCalendar, "calendar id (all = every calendar)")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket cal agenda [--days 7] [--calendar primary|all] --tz <zone>")
	}
	if *days <= 0 {
		return usageError("--days must be positive",
			"docket cal agenda [--days 7] [--calendar primary|all] --tz <zone>")
	}
	loc, code := requireTZ(*tz, "docket cal agenda [--days 7] [--calendar primary|all]")
	if code != out.ExitOK {
		return code
	}

	client, target, allCalendars, code := calTarget(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	now := time.Now().In(loc)
	var events []cal.Event
	var err error
	if allCalendars {
		events, err = cal.AgendaAll(ctx, client, target, now, now.AddDate(0, 0, *days), loc)
	} else {
		events, err = cal.Agenda(ctx, client, target, now, now.AddDate(0, 0, *days), loc)
	}
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(events)
}

func cmdCalShow(ctx context.Context, args []string) int {
	fs := newFlagSet("cal show")
	id := fs.String("id", "", "event id, from an agenda/find-slot result")
	calendarID := fs.String("calendar", cal.PrimaryCalendar, "calendar id")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	raw := fs.Bool("raw", false, "show the stored ICS and server paths instead of the parsed event")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket cal show --id <event-id> [--calendar primary] --tz <zone>")
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			"docket cal show --id <event-id> [--calendar primary] --tz <zone>; event ids come "+
				"from `cal agenda` output, in the form \"<uid>::<RFC3339 start time>\"")
	}
	loc, code := requireTZ(*tz, "docket cal show --id <event-id> [--calendar primary]")
	if code != out.ExitOK {
		return code
	}

	client, calendarIDResolved, code := calContext(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	if *raw {
		stored, err := cal.ShowRaw(ctx, client, calendarIDResolved, *id, loc)
		if err != nil {
			return out.Fail(out.ExitNotFound, "EVENT_NOT_FOUND", err.Error(), false)
		}
		return out.Emit(stored)
	}

	event, err := cal.Show(ctx, client, calendarIDResolved, *id, loc)
	if err != nil {
		return out.Fail(out.ExitNotFound, "EVENT_NOT_FOUND", err.Error(), false)
	}
	return out.Emit(event)
}

func cmdCalFreeBusy(ctx context.Context, args []string) int {
	fs := newFlagSet("cal freebusy")
	start := fs.String("start", "", "start of the window, e.g. \"now\" or RFC3339")
	end := fs.String("end", "", "end of the window, e.g. \"+3d\" or RFC3339")
	calendarID := fs.String("calendar", cal.PrimaryCalendar, "calendar id (all = every calendar)")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket cal freebusy --start ... --end ... [--calendar primary|all] --tz <zone>")
	}
	if *start == "" || *end == "" {
		return usageError("--start and --end are both required",
			"docket cal freebusy --start now --end +3d [--calendar primary|all] --tz <zone>")
	}
	loc, code := requireTZ(*tz, "docket cal freebusy --start ... --end ... [--calendar primary|all]")
	if code != out.ExitOK {
		return code
	}

	client, target, allCalendars, code := calTarget(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	startT, err := cal.ParseTime(*start, loc)
	if err != nil {
		return usageError(err.Error(), "docket cal freebusy --start ... --end ...")
	}
	endT, err := cal.ParseTime(*end, loc)
	if err != nil {
		return usageError(err.Error(), "docket cal freebusy --start ... --end ...")
	}

	ids := []string{target}
	if allCalendars {
		cals, err := cal.ListCalendars(ctx, client, target)
		if err != nil {
			return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
		}
		ids = make([]string, 0, len(cals))
		for _, c := range cals {
			ids = append(ids, c.ID)
		}
	}

	fb, err := cal.FreeBusy(ctx, client, ids, startT, endT, loc)
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(map[string]any{
		"resolved_start": startT.Format(time.RFC3339),
		"resolved_end":   endT.Format(time.RFC3339),
		"busy":           fb.Busy,
	})
}

func cmdCalFindSlot(ctx context.Context, args []string) int {
	fs := newFlagSet("cal find-slot")
	duration := fs.String("duration", "", "minimum slot length, e.g. \"45m\"")
	within := fs.String("within", "5d", "how far ahead to search, e.g. \"5d\"")
	hours := fs.String("hours", "09:00-17:00", "daily search window, e.g. \"09:00-17:00\"")
	calendarID := fs.String("calendar", cal.PrimaryCalendar, "calendar id (all = across every calendar)")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(),
			"docket cal find-slot --duration 45m --within 5d --hours 09:00-17:00 [--calendar primary|all] --tz <zone>")
	}
	if *duration == "" {
		return usageError("--duration is required, e.g. \"--duration 45m\"",
			"docket cal find-slot --duration 45m --within 5d --hours 09:00-17:00 [--calendar primary|all] --tz <zone>")
	}
	loc, code := requireTZ(*tz, "docket cal find-slot --duration 45m --within 5d --hours 09:00-17:00")
	if code != out.ExitOK {
		return code
	}

	client, target, allCalendars, code := calTarget(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	dur, err := cal.ParseDuration(*duration)
	if err != nil {
		return usageError(err.Error(), "docket cal find-slot --duration 45m ...")
	}
	withinDur, err := cal.ParseDuration(*within)
	if err != nil {
		return usageError(err.Error(), "docket cal find-slot --within 5d ...")
	}
	hourRange, err := cal.ParseHourRange(*hours)
	if err != nil {
		return usageError(err.Error(), "docket cal find-slot --hours 09:00-17:00 ...")
	}

	now := time.Now().In(loc)
	ids := []string{target}
	if allCalendars {
		cals, err := cal.ListCalendars(ctx, client, target)
		if err != nil {
			return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
		}
		ids = make([]string, 0, len(cals))
		for _, c := range cals {
			ids = append(ids, c.ID)
		}
	}
	slots, err := cal.FindSlot(ctx, client, ids, dur, now, now.Add(withinDur), hourRange, loc)
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(slots)
}

func cmdCalCreate(ctx context.Context, args []string) int {
	fs := newFlagSet("cal create")
	summary := fs.String("summary", "", "event title")
	start := fs.String("start", "", "start time (timed) or date YYYY-MM-DD (with --all-day)")
	duration := fs.String("duration", "", "event length for timed events, e.g. \"45m\"")
	endDate := fs.String("end", "", "exclusive end date YYYY-MM-DD for --all-day events")
	allDay := fs.Bool("all-day", false, "create an all-day event; use date-only --start and exclusive --end")
	location := fs.String("location", "", "location (optional)")
	attendees := fs.String("attendees", "", "comma-separated attendee email addresses (optional)")
	rruleFlag := fs.String("rrule", "",
		"RFC 5545 recurrence rule, e.g. \"FREQ=WEEKLY;BYDAY=MO,WE,FR\" (optional; makes the event recurring)")
	calendarID := fs.String("calendar", calDefaultCalendar(ctx), "calendar id")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	idempotencyKey := fs.String("idempotency-key", "",
		"reuse the same value on retry so a resend doesn't create a duplicate event")
	confirm := fs.Bool("confirm", false, "actually create (required)")
	dryRun := fs.Bool("dry-run", false, "preview without creating")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(),
			"docket cal create --summary ... --start ... --duration ... --tz <zone> [--rrule ...] [--confirm]")
	}
	if *summary == "" || *start == "" {
		return usageError("--summary and --start are required",
			"docket cal create --summary ... --start ... --duration ... --tz <zone> [--confirm]")
	}
	if *allDay {
		if *duration != "" || *endDate == "" {
			return usageError("--all-day requires --end and cannot be combined with --duration",
				"docket cal create --summary ... --start YYYY-MM-DD --end YYYY-MM-DD --all-day --tz <zone> [--confirm]")
		}
	} else if *duration == "" || *endDate != "" {
		return usageError("timed events require --duration and cannot use --end",
			"docket cal create --summary ... --start ... --duration ... --tz <zone> [--confirm]")
	}
	loc, code := requireTZ(*tz, "docket cal create --summary ... --start ... --duration ...")
	if code != out.ExitOK {
		return code
	}

	var startT, endT time.Time
	var err error
	if *allDay {
		startT, err = cal.ParseDate(*start, loc)
		if err != nil {
			return usageError(err.Error(), "docket cal create --start YYYY-MM-DD --end YYYY-MM-DD --all-day ...")
		}
		endT, err = cal.ParseDate(*endDate, loc)
		if err != nil {
			return usageError(err.Error(), "docket cal create --start YYYY-MM-DD --end YYYY-MM-DD --all-day ...")
		}
	} else {
		startT, err = cal.ParseTime(*start, loc)
		if err != nil {
			return usageError(err.Error(), "docket cal create --start ...")
		}
		startT = startT.In(loc)
		dur, err := cal.ParseDuration(*duration)
		if err != nil {
			return usageError(err.Error(), "docket cal create --duration 45m ...")
		}
		endT = startT.Add(dur)
	}

	var rr *rrule.ROption
	if *rruleFlag != "" {
		rr, err = cal.ParseRRule(*rruleFlag)
		if err != nil {
			return usageError(err.Error(), "docket cal create --rrule \"FREQ=WEEKLY;BYDAY=MO,WE,FR\" ...")
		}
	}

	client, calendarIDResolved, code := calContext(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	plan, err := cal.PrepareCreate(calendarIDResolved, *summary, startT, endT, *allDay,
		*location, splitCommaList(*attendees), rr, *rruleFlag, *idempotencyKey)
	if err != nil {
		return usageError(err.Error(), "docket cal create --summary ... --start ... --duration ...")
	}

	rerun := fmt.Sprintf("docket cal create --summary %q --start %q --calendar %s --tz %s",
		*summary, *start, *calendarID, *tz)
	if *allDay {
		rerun += fmt.Sprintf(" --end %q --all-day", *endDate)
	} else {
		rerun += fmt.Sprintf(" --duration %s", *duration)
	}
	rerun = withOptionalFlag(rerun, "location", *location)
	rerun = withOptionalFlag(rerun, "attendees", *attendees)
	rerun = withOptionalFlag(rerun, "rrule", *rruleFlag)
	rerun = withOptionalFlag(rerun, "idempotency-key", *idempotencyKey)
	rerun += " --confirm"
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	ev, err := plan.Execute(ctx, client)
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(ev)
}

func cmdCalUpdate(ctx context.Context, args []string) int {
	fs := newFlagSet("cal update")
	id := fs.String("id", "", "event id, from `cal agenda` output")
	calendarID := fs.String("calendar", calDefaultCalendar(ctx), "calendar id")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	summary := fs.String("summary", "", "new title (optional)")
	start := fs.String("start", "", "new start time (optional; requires --duration too)")
	duration := fs.String("duration", "", "new duration (optional; requires --start too)")
	location := fs.String("location", "", "new location (optional)")
	confirm := fs.Bool("confirm", false, "actually update (required)")
	dryRun := fs.Bool("dry-run", false, "preview without updating")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(),
			"docket cal update --id <event-id> [--summary ...] [--start ... --duration ...] [--location ...] --tz <zone> [--confirm]")
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			"docket cal update --id <event-id> --tz <zone> [--summary ...] [--confirm]")
	}
	if (*start == "") != (*duration == "") {
		return usageError("--start and --duration must be given together",
			"docket cal update --id <event-id> --start ... --duration ... --tz <zone> [--confirm]")
	}
	if *summary == "" && *start == "" && *location == "" {
		return usageError("at least one of --summary, --start (with --duration), or --location is required",
			"docket cal update --id <event-id> --tz <zone> [--summary ...] [--start ... --duration ...] [--location ...] [--confirm]")
	}
	loc, code := requireTZ(*tz, "docket cal update --id <event-id>")
	if code != out.ExitOK {
		return code
	}

	client, calendarIDResolved, code := calContext(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	var summaryPtr, locationPtr *string
	if *summary != "" {
		summaryPtr = summary
	}
	if *location != "" {
		locationPtr = location
	}
	var startPtr, endPtr *time.Time
	if *start != "" {
		startT, err := cal.ParseTime(*start, loc)
		if err != nil {
			return usageError(err.Error(), "docket cal update --start ...")
		}
		startT = startT.In(loc)
		dur, err := cal.ParseDuration(*duration)
		if err != nil {
			return usageError(err.Error(), "docket cal update --duration 45m ...")
		}
		endT := startT.Add(dur)
		startPtr, endPtr = &startT, &endT
	}

	plan, err := cal.PrepareUpdate(ctx, client, calendarIDResolved, *id, loc, summaryPtr, startPtr, endPtr, false, locationPtr, calOwnEventsOnly())
	if err != nil {
		if errors.Is(err, cal.ErrNotOwned) {
			return out.Fail(out.ExitConfirmMissing, "NOT_OWNED", err.Error(), false)
		}
		return out.Fail(out.ExitNotFound, "EVENT_NOT_FOUND", err.Error(), false)
	}

	rerun := fmt.Sprintf("docket cal update --id %s --calendar %s --tz %s", *id, *calendarID, *tz)
	rerun = withOptionalFlag(rerun, "summary", *summary)
	rerun = withOptionalFlag(rerun, "location", *location)
	rerun = withOptionalFlag(rerun, "start", *start)
	rerun = withOptionalFlag(rerun, "duration", *duration)
	rerun += " --confirm"
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	ev, err := plan.Execute(ctx, client)
	if err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	return out.Emit(ev)
}

func cmdCalDelete(ctx context.Context, args []string) int {
	fs := newFlagSet("cal delete")
	id := fs.String("id", "", "event id, from `cal agenda` output")
	calendarID := fs.String("calendar", calDefaultCalendar(ctx), "calendar id")
	tz := fs.String("tz", "", "IANA timezone, e.g. Australia/Melbourne")
	confirm := fs.Bool("confirm", false, "actually delete (required)")
	dryRun := fs.Bool("dry-run", false, "preview without deleting")
	occurrence := fs.Bool("occurrence", false, "delete only this occurrence of a recurring event, not the whole series")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error(), "docket cal delete --id <event-id> --tz <zone> [--occurrence] [--confirm]")
	}
	if *id == "" {
		return usageError("--id is required and must not be empty",
			"docket cal delete --id <event-id> --tz <zone> [--occurrence] [--confirm]")
	}
	loc, code := requireTZ(*tz, "docket cal delete --id <event-id>")
	if code != out.ExitOK {
		return code
	}

	client, calendarIDResolved, code := calContext(ctx, *calendarID)
	if code != out.ExitOK {
		return code
	}

	plan, err := cal.PrepareDelete(ctx, client, calendarIDResolved, *id, loc, calOwnEventsOnly(), *occurrence)
	if err != nil {
		if errors.Is(err, cal.ErrNotOwned) {
			return out.Fail(out.ExitConfirmMissing, "NOT_OWNED", err.Error(), false)
		}
		return out.Fail(out.ExitNotFound, "EVENT_NOT_FOUND", err.Error(), false)
	}

	rerun := fmt.Sprintf("docket cal delete --id %s --calendar %s --tz %s --confirm", *id, *calendarID, *tz)
	if *occurrence {
		rerun += " --occurrence"
	}
	proceed, code := writeGate(ctx, *confirm, *dryRun, plan, rerun)
	if !proceed {
		return code
	}

	if err := plan.Execute(ctx, client); err != nil {
		return out.Fail(out.ExitError, "CALENDAR_API_ERROR", err.Error(), true)
	}
	status := "deleted"
	if *occurrence {
		status = "occurrence_deleted"
	}
	return out.Emit(map[string]any{"status": status, "id": *id, "summary": plan.Summary})
}
