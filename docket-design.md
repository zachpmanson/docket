# `docket` — agent-facing mail & calendar CLI

A single Go binary exposing Gmail and Google Calendar as composable subcommands with
structured output, designed to be driven by an LLM agent on a headless server.

Built in Go, with a Nix devshell (`flake.nix` / `shell.nix`) providing the Go toolchain
and any lint/build tooling so the dev environment is reproducible across machines.

---

## 1. Design principles

1. **Structured by default.** JSON when stdout isn't a TTY; human-readable table when it is.
2. **Stable IDs, never positions.** An agent must be able to `read` a message it saw three
   turns ago. Gmail message IDs and Calendar event IDs are stable; IMAP sequence numbers are not.
3. **Reads and writes are permission-gated per account.** Authorized mail/calendar
   mutations additionally require `--confirm` and support `--dry-run`.
4. **No interactive prompts, ever.** Anything that would block on stdin is a failure with a
   distinct exit code instead.
5. **Errors are data.** Machine-readable error codes with a `retryable` flag, so the agent
   can distinguish "back off and retry" from "stop and ask the human".
6. **Self-describing.** `docket schema` emits tool definitions generated from the same
   command registry, so the agent's tool list can never drift from the binary.
7. **Error messages are written for the LLM caller, not a human reading a terminal.** When
   an agent misuses a command — bad flag, missing `--confirm`, invalid id, unknown label —
   the `error.message` string must say exactly what was wrong with *this* invocation and
   what a corrected call looks like (valid flags/values, the exact `--confirm` incantation,
   an example id format), not just restate the error code. Treat every error path as a
   teaching moment for the model's next tool call, since there's no human in the loop to
   infer intent from a terse message.

Two bugs an audit of every command's usage/error string caught, both fixed:
- Go's `flag` package prints its own "flag provided but not defined" + per-flag usage text
  straight to stderr on every parse error, unprompted — noise duplicating (in a different,
  inconsistent format) what the JSON envelope already says. Suppressed via `fs.SetOutput
  (io.Discard)` on every `FlagSet` (see `newFlagSet` in `cmd/docket/main.go`) — the JSON
  envelope must be the *only* thing docket emits, on stdout or stderr.
- Two `--confirm` "re-run exactly as shown" hints didn't actually reproduce the invocation
  being previewed: `cal update`'s literally contained a `"..."` placeholder instead of the
  real flags (not valid shell syntax at all), and `cal create`'s silently dropped
  `--location`/`--attendees`/`--rrule`/`--idempotency-key` even when the agent had passed
  them — copying either verbatim would have created a different event than the one just
  previewed. A missing flag in a rerun hint is a correctness bug, not a cosmetic one:
  the whole point of showing it is that copying it verbatim reproduces the preview exactly.

---

## 2. Layout

```
flake.nix         devshell: Go toolchain, gofmt/golangci-lint, gopls
cmd/docket/main.go  thin CLI shell over the gmail library. See below.
gmail/            reusable library module (github.com/zachpmanson/docket/gmail)
  config/         default config.toml embedded into the auth package
  auth/           provider config, PKCE flow, token store
  mail/           Gmail REST v1 wrapper, MIME part walking
  cal/            CalDAV client, RRULE expansion, derived free/busy
  errors/         shared process exit codes
internal/
  out/            result envelope, TTY detection
```

The gmail library is a nested Go module (`gmail/go.mod`, module
`github.com/zachpmanson/docket/gmail`) so other projects can depend on
it as a versioned package. The root module requires it and overrides it
with a local `replace`, keeping the monorepo self-building; a consumer
does the same with a git version instead.

---

## 3. Auth

### Provider is configuration, not code

The single most important structural decision. The Thunderbird credentials go in a config
file, not a constant, so swapping to your own registered client later is an edit rather
than a refactor.

```go
type Provider struct {
    ClientID     string   `toml:"client_id"`
    ClientSecret string   `toml:"client_secret"`
    AuthURL      string   `toml:"auth_url"`
    TokenURL     string   `toml:"token_url"`
    RedirectURI  string   `toml:"redirect_uri"`
    Scopes       []string `toml:"scopes"`
    UsePKCE      bool     `toml:"use_pkce"`
}
```

`~/.config/docket/config.toml`:

```toml
[provider]
# Values pinned from searchfox.org/comm-central/source/mailnews/base/src/OAuth2Providers.sys.mjs
# Verify use_pkce and redirect_uri against current source — both have changed historically.
client_id     = "..."
client_secret = "..."
auth_url      = "https://accounts.google.com/o/oauth2/auth"
token_url     = "https://www.googleapis.com/oauth2/v3/token"
redirect_uri  = "http://localhost"
use_pkce      = true
scopes = [
  "https://mail.google.com/",
  "https://www.googleapis.com/auth/calendar",
  "email",
]
```

`email` is required for `auth whoami` to resolve the account address via Google's tokeninfo
endpoint — without it the token carries no identity claim and whoami's `email` field is empty.

The [sample config](gmail/config/config.toml) uses Thunderbird's public client
registration (see §8). Provisioning it does not grant access to any Google account.
Follow [first-time setup](permissions.md#first-time-account-setup) for login and
credential handling; managed deployments may impose stricter controls.

Ship a `--provider=custom` path that reads `client_id`/`client_secret` from env so that
migrating means setting two environment variables.

### Login on a headless box

`docket auth login` starts a loopback listener, prints the authorization URL, and prints
the exact SSH command to tunnel it:

```
ssh -L 8080:localhost:8080 server
```

Then open the URL in the laptop browser; the redirect tunnels back to the listener.

On trusted machines, explicitly authorized `auth export` writes the token to stdout
and `auth import` reads it from stdin. Refresh tokens aren't machine-bound; handle any
transfer as a credential (see [account setup](permissions.md#first-time-account-setup)).

A process that already serves HTTP (an embedded server) hosts the callback itself instead
of the CLI listener: call `BeginLogin(provider, redirectURI)` to obtain the authorization
URL + a `Pending` (state to verify, verifier to exchange), send the user to
`AuthURL()`, match the callback's `state=` against `Pending.State`, then
`ExchangeCode(ctx, pending, code)` and persist with `SaveToken`. For the Thunderbird
client the redirect URI must stay a pathless `http://localhost:<port>` (Google matches
loopback redirects by host+port). `docket auth login` is the same flow wrapped around a
temporary `127.0.0.1:8080` listener. `--port <1-65535>` selects another listener
port for `auth login` and its `auth add` alias; the pathless localhost redirect URI
and printed SSH tunnel use the selected port. Reusable callers can use
`LoginWithPort(ctx, provider, port)`; `Login(ctx, provider)` retains port 8080.

Request `access_type=offline` and `prompt=consent`. Without the latter you won't get a
refresh token on re-authorization, which produces a token that mysteriously dies after an hour.

### Token store

- `$XDG_STATE_HOME/docket/accounts/<name>/token.json`, mode `0600`, parent dir `0700`.
  The `default` profile also accepts the pre-multi-account path
  `$XDG_STATE_HOME/docket/token.json`: on first use it is **copied** (never moved or
  rewritten) to the profile path, so an existing install upgrades in place. Because
  the legacy path stays the documented provisioning target, a legacy token that is
  newer than the profile copy is copied across again — reinstalling a rotated token
  at the old path is not silently ignored. A normal refresh writes the profile copy,
  leaving it the newer of the two.
- Optional `--token-cmd` / `--token-encrypt-cmd` pair so the file can be age- or
  pass-encrypted rather than plaintext on disk.
- **Refresh must be flock-guarded.** Several agent invocations can run concurrently; two
  simultaneous refreshes race and one token gets invalidated. Take an exclusive `flock` on
  the token file, re-read it inside the lock (another process may have just refreshed),
  refresh only if still expiring, write, unlock.
- Wrap `oauth2.ReuseTokenSource` and persist on every change:

```go
type persistingSource struct {
    src   oauth2.TokenSource
    path  string
}

func (p *persistingSource) Token() (*oauth2.Token, error) {
    unlock := lockFile(p.path)
    defer unlock()
    if tok, ok := readIfFresh(p.path); ok {
        return tok, nil
    }
    tok, err := p.src.Token()
    if err != nil {
        return nil, err
    }
    return tok, writeToken(p.path, tok)
}
```

- On `invalid_grant`, exit with code 3 and a message naming the likely cause (password
  change invalidates mail-scoped tokens; six months unused invalidates any token). The agent
  should surface this to you rather than retry.

### Multiple accounts

Named profiles let one docket installation manage several Google accounts without mixing
credentials. Selection is by the configuration, never by reachability:

- `docket auth add --account <name>` (alias for `auth login --account`) runs the PKCE flow
  and stores the token under the profile path; `auth import --account <name>` does the same
  from a piped token. `auth list` reports each profile's verified email and token status;
  `auth remove --account <name>` deletes one profile (and its lock and directory).
- Profile names are validated (`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`) to prevent path
  traversal. A small registry at `$XDG_CONFIG_HOME/docket/accounts.json` records names and
  verified emails; it and the token files are written atomically (temp file, fsync,
  rename, directory fsync). Tokens are never printed by `auth list`.
- `--account` may appear before or after the subcommand; it is resolved once and threaded
  to the mail and calendar clients, so every command authenticates as the selected profile.
- Zero profiles: `default` is used and a missing token reports auth-required. One profile:
  it is selected implicitly. Two or more: `--account` is **required**, even if every other
  profile is offline or holds an invalid token — docket never chooses a profile from network
  state, and never falls back to another profile when the selected one cannot authenticate.
- A missing, unknown, or invalid `--account` is a usage error (exit code 2,
  `ACCOUNT_SELECTION`), not an auth failure — the fix is a different name, not a login.
- Calendar ownership (the `[docket]` description marker, §5) is checked with the selected
  account's client, so an update or delete can only ever reach an event through that
  profile's credentials.

### Per-account operation authorization

The complete schema and rollout contract live in **[permissions.md](permissions.md)**.
Settings stay TOML: nested exact-operation boolean maps require no new dependency or
JSON migration. Account overrides inherit from operation defaults; absent reads allow
for compatibility, while absent mail/calendar writes and credential-management grants
deny (an intentional tightening for legacy configs). Strict decoding rejects unknown
keys, unknown operations, invalid account names and non-booleans without fallback.

Every domain dispatcher performs the same centralized preflight, before entering a
handler or reading token contents, migrating legacy tokens, reading body files/stdin,
constructing a preview or making network requests. Discovery uses account metadata and
file stats only. Selected account and config are carried in context; clients and the
confirmation gate use that policy snapshot, not a different implicit selection.
`auth accounts` preflights every target before probing any, or just the explicitly
selected profile. Aliases share canonical permissions. Operation denials are structured
`PERMISSION_DENIED`, exit 6, naming account/operation with human-review guidance.

Legacy read-only switches remain upper bounds; credential export/import/login/removal
are additionally denied under any read-only or owned-events-only environment restriction
to avoid escaping it. The runner's separate UID, immutable config, provider-override
clearing, sudo environment reset and auth allowlist remain mandatory. Library consumers
holding credentials directly are outside the CLI's authorization boundary.

### Transport auth

Mail and Calendar both authenticate as plain OAuth2 Bearer tokens over HTTPS via
`oauth2.TokenSource` — no SASL needed now that mail goes through the Gmail REST API rather
than IMAP/SMTP (§4). Access tokens last an hour; `TokenSource` (§3 token store) refreshes
transparently per request.

---

## 4. Mail

**Library:** `google.golang.org/api/gmail/v1` (REST), not IMAP/SMTP.

Originally planned on `emersion/go-imap/v2` + `go-smtp` (see git history for that draft). Dropped
after implementation revealed the library has no Gmail extension support at all — no `X-GM-RAW`
search, no `X-GM-MSGID`/`X-GM-THRID`, no label objects — and its wire-protocol package
(`imapwire`) is unexported `internal`, so there's no way to layer the extension on top from
outside the module without vendoring a fork. The Gmail REST API gives all of this natively, which
is the same tradeoff already made for Calendar (§5): native support beats reimplementing
Gmail-specific behaviour on a generic protocol.

This does **not** require a new OAuth scope or re-consent: `https://mail.google.com/` (already in
`config.toml`, already granted) is Google's documented broadest Gmail API scope — the Thunderbird
client already makes REST calls under this client for Calendar today, so this is the same pattern,
not a new one.

### Gmail-specific behaviour to encode once, centrally

| Quirk | Handling |
|---|---|
| Labels are first-class objects, not folders | `users.labels.list` once, cache id ↔ name, apply/remove via `users.messages.modify` |
| Search | `users.messages.list` with `q=` accepts native Gmail query syntax directly — no extension needed |
| Deletion | `users.messages.trash` (moves to Trash label); permanent delete is a separate, far more dangerous call — don't wire it up without a very deliberate `--confirm` story |
| Identity | `id` and `threadId` from the API response are the stable ids — use these directly, no UID translation needed |
| Bodies | MIME parts arrive base64url-encoded in `payload.parts`; walk for `text/plain`, fall back to `text/html` converted to text; the raw html part is returned alongside on request |

### Commands

```
docket mail search  --query "from:emiel is:unread" [--limit 25] [--page-token <tok>] [--since 7d]
docket mail list    --label INBOX [--limit 25] [--page-token <tok>] [--unread]
docket mail read    --id <gm-msgid> [--max-bytes 20000|0] [--html]
docket mail thread  --id <gm-thrid> [--html [--max-bytes 20000|0]]
docket mail attachment --id <gm-msgid> --part <part-id> --out <path> [--max-bytes <bytes>]
docket mail send    --to ... --subject ... --body-file - [--confirm]
docket mail reply   --id <gm-msgid> --body-file - [--reply-all] [--confirm]
docket mail label   --id <gm-msgid> --add Foo --remove INBOX [--confirm]
docket mail label-create --name Receipts [--confirm]
```

### Output shape for agents

`search` and `list` return envelopes only — id, thread id, from, to, cc, subject, date, labels, snippet,
plus the threading headers (`message_id`, `in_reply_to`, `references`) needed to reconstruct reply
edges without inferring them from quoted bodies. Bodies are expensive and blow the context window;
make the agent ask for them. (The envelope package has an internal namesake; these are the
`mail.Envelope` fields — see `gmail/mail/types.go`.)

The threading/cc fields are always present in JSON output (the agent-facing form), but hidden from
the human-readable terminal table by default — pass `--verbose` on `search`/`list`/`read`/`thread`/
`send`/`reply`/`label` to show them (`--all` is a deprecated alias). Fields gated this way carry a
`verbose:"…"` struct tag read by the table renderer. Because JSON is unaffected, the flag is purely
a terminal concern; the old name, sitting beside `--limit`, invited callers to read it as "all
results", which it never meant.

`search` and `list` return **one page**. `--limit` is that page's size, defaulting to 25 and capped
at Gmail's own `maxResults` ceiling of 500; exceeding it is a usage error rather than a clamp,
because a clamped 500-of-3000 is indistinguishable from a complete result set. The envelope's
`page` object (see §6) carries `has_more` and Gmail's `next_page_token`, which the caller passes
back as `--page-token` to continue. `--limit` and `--page-token` compose: the limit applies to each
page of a walk.

`read` prefers `text/plain`, falls back to HTML converted to text, truncates at `--max-bytes`
with an explicit `"truncated": true` field so the agent knows it didn't see everything.
`--max-bytes 0` disables the cap: truncation cuts from the *end* of a body, which in a forwarded
trail holds the oldest quoted material, so a caller reading for history needs a way to ask for all
of it that is not a guessed-large number.
`--html` adds `body_html` — the `text/html` part byte for byte — and `html_status`, which is
`present` or `none`. It is an added field rather than a `--format text|html|both` selector
because the two bodies are not substitutes: a consumer rendering a timeline wants the markup
to display and the text to index, and a selector makes it choose. Additive also means an
existing caller's parse is untouched, where `--format` would have every caller reason about
which fields a mode populates.

Nothing about `body_html` is cleaned or sanitised. A consumer sanitises at render time
against its own threat model and can inspect its own sanitiser; it cannot inspect ours, and a
transform applied here is one it cannot undo. The specific loss that motivated the flag is
link targets: flattening `<a href="…">this review</a>` to text keeps the words and drops the
URL, unrecoverably for anything already stored.

`html_status` exists because "no html part" is a normal answer that must not look like a
broken flag. A bool would read false for both, so the field is a string that is absent when
html was not requested, `none` when the message has no html part (an empty part counts as
none — there is nothing to render either way, and Gmail does not distinguish them in the
response), and `present` when `body_html` holds the part.

Part selection: the first `text/plain` part becomes `body` and the first `text/html` part
becomes `body_html`, at any nesting depth. `multipart/alternative` yields both;
`multipart/mixed` wrapping an alternative yields the same pair; `multipart/related` yields
the html part and none of the `image/*` parts it references — inline images are listed under
`attachments` when they carry a filename, and a `cid:` URL in the markup resolves through
that entry's `content_id` to a part id `mail attachment` can fetch.

Character references are resolved where html becomes text, not afterwards. A caller cannot
do it: unescaping the `body` field would corrupt a `text/plain` part whose author wrote
`&amp;` meaning those five characters, and only the conversion knows which it is looking at.

`--max-bytes` caps each body independently and `html_truncated` is reported separately from
`truncated`, because an html part regularly exceeds a cap the same message's text sits under
and a shared flag would misreport one of them. The html cut is pulled back to after the last
complete tag and character reference: a body ending mid-tag is not merely short, a parser
recovering from it swallows everything after the cut into an attribute value.

`thread --html` fetches full format and returns every message's bodies, from the same single
API call. Envelope-only stays the default because a conversation's worth of bodies is the
largest response docket can produce.

Attachments are listed as metadata (filename, mime type, size, part id, and `content_id` for
the parts a `cid:` URL references) and fetched only via an explicit `mail attachment --part`.

`mail attachment` writes the bytes to `--out` and returns the path, size, mime type,
filename and sha256 in the envelope. On Naboo, `--out-dir <absolute-dir>` asks
the caller side of the guarded shim to write the file. The protected runner
fetches it with the same account policy and size limit and returns it as base64
in a JSON envelope. The local side checks the digest and size, writes the bytes
under the caller’s permissions, and returns only the usual metadata. A caller
path never controls a protected-UID write. The directory must exist; choose a fresh
filename to avoid replacing an existing file. See the
[attachment output boundary](permissions.md#attachment-output-boundary) for runner policy.

The attachment byte cap defaults to 10 MiB (`0` disables it). Exceeding the cap
returns `ATTACHMENT_TOO_LARGE`, never a truncated file.

One part per call. There is no batch attachments endpoint, so several parts in one call would
save a subprocess spawn and not a round trip, and a partial result has no honest value for a
single `ok` field.

### Replies, and who a reply-all reaches

`mail reply` answers the sender; `--reply-all` answers everyone the message was addressed to.
Both resolve the recipients from the message being answered, because that is the only place
the answer exists. The sender is the message's `Reply-To` when it has one and its `From`
otherwise — a list posting to its members asks for answers at the list address, and docket
answering the `From` instead would send the reply where the message asked it not to go. A
reply-all puts that sender in `To` and the rest of the audience — the original `To`, then its
`Cc`, in that order, each address once — in `Cc`.

The subtractive step is the part docket and not its caller has to own: **an address belonging to
the mailbox doing the replying is never a recipient.** That means `users.getProfile` plus
`users.settings.sendAs.list`, not a guess from the corpus or the caller: the mail a person
answers is usually addressed to a *send-as alias* rather than to the account's own name, which
is exactly the address a caller-supplied list would miss and CC them on their own
correspondence. Both reads live inside `https://mail.google.com/`, the grant docket already
runs on, so reply-all asks for no new consent.

Removing the mailbox from `To` can empty it, and two things follow. **Answering a message you
sent**: the first of the remaining recipients is promoted into `To`, because a message needs
one. **Answering a message whose whole audience is the mailbox** — a note to self, or two of the
reader's own addresses in one thread — leaves nothing to promote, so the sender comes back on to
the reply (added 2026-09-18): replying to yourself is what such a message is *for*, and the
sender is the only reader this package can name without inventing an address. Refusing was the
earlier answer and it was wrong: it told a reader who wanted to add a line to their own thread
that the box would not let them, which no other mail client does. The rest of the audience stays
off either way — the reply goes to the address that wrote, not to every alias the reader owns.

Recipients are re-serialised from parsed addresses rather than copied across as header text, so
a display name keeps its name and a header cannot smuggle a second one; a header that is
present but unparsable stops the reply rather than quietly reaching fewer people than the
original did. `dry-run` prints the whole plan, `To` and `Cc` included, which is what makes a
`--reply-all --confirm` reviewable — the addresses shown are the addresses used.

`--max-bytes` keeps its meaning, `0` included. Over the cap is a refusal rather than a
truncation — a half-written binary is corrupt in a way nothing downstream can detect — and it
is checked against the metadata size before the content call, so refusing is cheap.

### What a message docket sends is made of

A send is `mail.Body`: the plain text, and optionally the same words as HTML —
written as two parts of one `multipart/alternative` when the HTML is set, and as a single
`text/plain` part, byte for byte as it has always been, when it is empty. Plain first and HTML
second is the order the format requires (parts run from the plainest to the richest, and a
client takes the last one it can read), and each part is written exactly as it was handed in:
**docket does not convert one form into the other.** A caller that wants both builds both —
chainmail does, from the same words and the same quote, so the two parts of one reply cannot
disagree about what it says.

The boundary is the one place a multipart message can be broken by its own content, since a
boundary occurring inside a part ends it there. It is chosen against the text rather than
assumed absent from it. The framing's line breaks belong to the framing: each part is trimmed
of trailing line breaks before its delimiter, so a body that already ended in one does not
leave a blank line inside a part nobody wrote.

A fetch that comes back with nothing reports which nothing it was: `MESSAGE_NOT_FOUND`,
`PART_NOT_FOUND`, `ATTACHMENT_UNAVAILABLE`, or `OUTPUT_WRITE_FAILED`, with rate limits still
`RATE_LIMITED`/exit 5/retryable. A consumer walking months-old metadata hits all of these as
normal outcomes, and one code covering them would have it retry what is gone and abandon what
is merely throttled.

---

## 5. Calendar

**Use CalDAV, not the REST API — reversed from the original plan.** The REST API
(`google.golang.org/api/calendar/v3`) is disabled on Thunderbird's borrowed OAuth project
(`SERVICE_DISABLED`, confirmed live) — a Google Cloud project we don't own and can't enable
services on. Thunderbird's desktop client doesn't use the REST API for calendar sync either;
it uses CalDAV (`https://apidata.googleusercontent.com/caldav/v2/<calendar-id>/events`), a
separate legacy interface gated by its own "CalDAV API" toggle, which is enabled on that
project because that's what the client actually calls. Same client, same `auth/calendar`
scope, no new registration — confirmed working live.

The cost: CalDAV returns raw iCalendar data, so recurring events need client-side RRULE
expansion instead of the REST API's server-side `singleEvents=true`. Libraries:
`emersion/go-webdav/caldav` (protocol client), `emersion/go-ical` (ICS parsing — its
`Component.RecurrenceSet` conveniently already builds a `teambition/rrule-go` `rrule.Set`
including EXDATE/RDATE), `teambition/rrule-go` (occurrence expansion). Modified single
occurrences are handled via `RECURRENCE-ID` override matching, grouped by `UID`.

CalDAV also has **no `free-busy-query` support** (unlike REST). `freebusy` and `find-slot`
derive busy ranges themselves from expanded events: any non-cancelled event not marked
`TRANSP:TRANSPARENT` counts as busy.

**Known limitations of the client-side expansion** (acceptable for phase 2, revisit if they
bite):
- A modified occurrence is only matched against its override if the occurrence's *original*
  scheduled time falls within the query window — an instance moved from just outside the
  window to inside it (or vice versa) won't line up with its override.
- Event ids are a synthetic `<UID>::<occurrence-start-RFC3339>` composite, not a CalDAV href
  — recurring events share one href across every occurrence, so the href alone can't address
  a specific instance. `cal show` re-derives the occurrence by re-querying a window around
  the embedded timestamp.
- No cheap way to ask Google a calendar's configured timezone over CalDAV (the REST API had
  `Calendars.Get(id).TimeZone`), so `--tz` is **required** on every command that parses times,
  rather than defaulted — see Time handling below.

**A brand-new event created via `cal create` may not appear in `cal agenda`/`freebusy`/
`find-slot` for a long time (tens of minutes, observed live).** `cal show`/`cal update`/
`cal delete` all work on it immediately — this is specifically the legacy CalDAV time-range
`REPORT` query (what agenda/freebusy/find-slot run) lagging behind Google's primary calendar
store for genuinely new events, confirmed by three live tests: (1) the event shows correctly
in Google Calendar's own UI immediately; (2) an unfiltered CalDAV `REPORT` with no time-range
finds it immediately; (3) editing a field on an *existing, already-indexed* event via `cal
update` is reflected in a time-range query instantly — only brand-new event creation is
affected. An agent that creates an event and immediately re-queries `agenda` to confirm it
should instead trust `create`'s own return value (or poll `cal show` by the returned id, which
is unaffected) rather than expecting `agenda` to reflect it right away.

### Commands

```
docket cal list      # selected account's calendar IDs and display names; no timezone
docket cal agenda    [--days 7] [--calendar primary] --tz <zone>
docket cal show      --id <event-id> [--calendar primary] --tz <zone>
docket cal freebusy  --start ... --end ... [--calendar ...] --tz <zone>
docket cal find-slot --duration 45m --within 5d --hours 09:00-17:00 --tz Australia/Melbourne
docket cal create    --summary ... --start ... --duration ... [--attendees ...] [--rrule ...] [--confirm]
docket cal create    --summary ... --start YYYY-MM-DD --end YYYY-MM-DD --all-day [--attendees ...] [--confirm]
docket cal update    --id <event-id> [--start ...] [--confirm]
docket cal delete    --id <event-id> [--occurrence] [--confirm]
```

`cal delete` on a recurring event removes the whole series. With `--occurrence` it removes
only the occurrence the id names: the series gets an `EXDATE` for it and a cancelled
`RECURRENCE-ID` copy of it (Google strips a new `EXDATE` from events it created but keeps
the cancelled copy), and `SEQUENCE` rises (Google ignores the write otherwise). docket
re-reads the event afterwards and fails if the occurrence is still there. `cal update` still always changes the whole series.

`docket [--account <name>] cal list` returns discovered collections as an array of
`{id, name}` in the normal envelope (or ID/NAME terminal columns), including shared,
read-only, and virtual calendars exposed by CalDAV. Pass the exact `id` to
`--calendar`; display names are not identifiers. Listing does not check write
permissions or retrieve events. Empty discovery returns `[]`; no `--tz` or
`--confirm` is required. Existing all-calendar queries still exclude virtual calendars.

For an all-day create, `--start` and `--end` are strict `YYYY-MM-DD` dates, `--all-day` is
required, and `--end` is exclusive (a one-day event uses the following date as its end).
Timed creates continue to require `--duration` and do not accept `--end`.

`--rrule` takes a raw RFC 5545 recurrence rule value (e.g. `"FREQ=WEEKLY;BYDAY=MO,WE,FR"`,
`"FREQ=DAILY;COUNT=10"`) — native syntax passthrough via `teambition/rrule-go`'s
`StrToROption`, same approach as `mail search`'s `--query`, rather than a bespoke recurrence
DSL. Verified live: a created recurring event's RRULE round-trips correctly through
`cal show`'s expansion.

Every `cal` subcommand's `--calendar` flag defaults to the account's own primary calendar unless
`config.toml` sets a `default_calendar` key (any CalDAV calendar id, e.g. a
`@group.calendar.google.com` id discovered via calendar-home PROPFIND).
**Reads and writes split:** `agenda`/`show`/`freebusy`/`find-slot` default to `primary` ("what's
on" stays about the real schedule), while `create`/`update`/`delete` default to `default_calendar`
(docket-created events collect there). An explicit `--calendar` flag always wins.

`agenda`/`freebusy`/`find-slot` also accept the special value `--calendar all`: the calendar home
is enumerated via PROPFIND (`cal.ListCalendars`) and every calendar is queried, with results
merged (agenda sorts by start and tags each event with its source `calendar_name`; freebusy and
find-slot treat busy as the union across all calendars, so slots respect holidays/shared/work
calendars automatically). `Events` from a multi-calendar query carry `calendar_name` in addition
to the raw `calendar` id.

Known gap: `cal update --location ""` doesn't clear the location — an empty flag value is
indistinguishable from "not provided" in the current flag handling, so there's currently no
way to blank out a field once set. Low priority; revisit if it's actually needed.

`find-slot` is the highest-value command for an agent — it turns "when can I meet Christian
on Thursday" from three round-trips of reasoning over raw events into one call. Built on the
derived-busy-ranges logic above (no native freebusy endpoint to build it on, per above).

### Time handling

- All output RFC3339 with explicit offset (or date-only `YYYY-MM-DD` for all-day events).
  Never bare local times.
- Accept relative inputs (`tomorrow 2pm`, `+3d`) but echo the resolved absolute time in the
  response so the agent can verify the interpretation was right.
- `--tz` is **required**, not defaulted to the calendar's configured zone — CalDAV gives no
  cheap way to ask for it (see Known limitations above). Falling back to the server's local
  zone was rejected specifically because it causes silent off-by-hours bugs; requiring the
  flag is the honest alternative until a cheap lookup exists.

### Idempotency

Calendar API accepts a client-supplied event `id` on insert. Have `create` take an optional
`--idempotency-key`, hash it into a valid event id, and treat a 409 as success. Agents retry;
without this you get duplicate events.

### Soft writes: `DOCKET_CAL_OWN_EVENTS_ONLY`

Between fully read-only and full write access there's a useful middle ground for an agent
deployment: let it manage events it created itself, but never touch anything a human created
directly. Every event `cal create` makes gets a `[docket]` marker written into its
`DESCRIPTION`; `cal update`/`cal delete` check for that marker when
`DOCKET_CAL_OWN_EVENTS_ONLY` is set (any non-empty value) and refuse — exit code 6,
`NOT_OWNED` — if it's missing. `cal create` itself is never restricted by this (a freshly
created event is definitionally the agent's own).

A description marker rather than an id-format check (e.g. inspecting the synthetic uid's
`@docket` suffix) is deliberate: it's visible if Zach opens the event in Google Calendar's own
UI, so the ownership boundary isn't just an internal implementation detail — he can see at a
glance which events an agent made. The tradeoff: if someone manually clears an event's
description, docket stops recognizing it as its own; judged an acceptable edge case.

This combines with `DOCKET_CAL_READONLY` (checked first, and wins if both are set) to give a
deployment three tiers: fully open, own-events-only, fully closed.

---

## 6. Agent interface contract

### Envelope

```json
{
  "ok": true,
  "data": { },
  "warnings": ["..."],
  "error": null
}
```

```json
{
  "ok": false,
  "data": null,
  "error": { "code": "AUTH_EXPIRED", "message": "refresh token rejected", "retryable": true }
}
```

`search`/`list` add a `page` object beside `data`, so that a partial result is visible without
the caller having to infer it from a result count:

```json
{
  "ok": true,
  "data": [ ],
  "page": { "returned": 500, "limit": 500, "has_more": true, "next_page_token": "09vv…" },
  "error": null
}
```

It rides on the envelope rather than inside `data` deliberately: `search` returns a bare array,
`read` an object and `thread` an object with `messages`, and wrapping any of those to make room for
paging metadata would break every existing caller for no gain in what they can learn.

Two invariants are enforced in `out.writeJSON`, the single point where an envelope becomes bytes,
rather than at each call site — a call site can be forgotten, and this contract is what a client's
control flow rests on:

- `ok: false` implies a non-null `error` with a populated `code` and `message`, and a non-zero exit
  status. A client that reads `ok:false` with a null error has nothing to branch on: it cannot tell
  a rate limit it should wait out from an empty result set it should accept.
- `ok: true` implies `error: null`.

`retryable` is claimed only for causes known to be transient (rate limits, 5xx, network timeouts, a
token refresh worth reattempting). Usage errors, missing messages and unrecognised failures report
`false`. The field's whole purpose is to drive a client's back-off decision, so a blanket `true`
turns a malformed query into an unbounded retry loop against a quota.

`error.message` is written for the agent, per principle 7 — e.g. a bad `--label` value names
the labels that do exist; a missing `--confirm` echoes the exact command with `--confirm`
appended; an unknown `--id` states the expected id format (`X-GM-MSGID` hex string, not a
sequence number).

### Exit codes

| Code | Meaning |
|---|---|
| 0 | Success |
| 2 | Usage error — malformed invocation |
| 3 | Auth required / expired — needs human |
| 4 | Not found |
| 5 | Rate limited or transient — safe to retry with backoff |
| 6 | Refused: permission denied, missing `--confirm`, write or ownership restriction |
| 1 | Everything else |

Code 6 matters more than it looks. It lets the agent propose an action, get a structured
refusal describing exactly what would have happened, and surface that to you for approval —
rather than either acting unilaterally or having to reason about safety itself.

### Operator controls

Every mutating command checks these environment variables, in order, before even looking at
`--confirm`/`--dry-run` — a human can shut off writes without touching agent-facing flags or
redeploying anything, e.g. by editing a systemd unit's `Environment=`. Any non-empty value
counts as set.

| Variable | Effect |
|---|---|
| `DOCKET_READONLY` | Disables all mail and calendar writes. |
| `DOCKET_MAIL_READONLY` | Disables `mail send`/`reply`/`label`/`label-create` only. |
| `DOCKET_CAL_READONLY` | Disables `cal create`/`update`/`delete` only. |
| `read_only_accounts` in `~/.config/docket/config.toml` | Disables all writes for each listed account name, e.g. `read_only_accounts = ["archive"]`. |
| `DOCKET_CAL_OWN_EVENTS_ONLY` | `cal update`/`delete` refuse anything not created via `cal create` — see §5 "Soft writes". `cal create` is unaffected. |

A refusal from any of these is `WRITES_DISABLED` (or `NOT_OWNED` for the last one), exit code
6, same category as a missing `--confirm` — refused, not failed. Account restrictions apply to
all mail and calendar writes for the selected `--account`; environment restrictions remain global.
They are checked at the early permission preflight, before protected reads, not merely at
the later confirmation gate. Explicit operation grants cannot override them; see
[permissions.md](permissions.md) for credential-management upper bounds and Nix rollout.

### Self-description

`docket schema --format json-schema|mcp` walks the command registry and emits tool
definitions. Generate them from the same struct tags the flag parser uses, so they cannot go
stale. This also gives you a clean upgrade path if you later want to expose the binary over
MCP rather than shelling out — same registry, different transport.

---

## 7. Development

`nix develop` provides the Go toolchain; `make build` builds the CLI.

### Nix CI

The [CI workflow](.github/workflows/ci.yml) runs `Nix CI` on pull requests and
pushes to `master`. Require that check in branch protection to make it a merge gate.
To reproduce the Nix checks locally:

```sh
nix build .#default.goModules
nix build .#default.goModules --rebuild
nix develop --command make test vet
nix flake check
nix build .#default
```

The first command realizes the dependency output; the second rebuilds it to catch
an outdated `vendorHash` that a cached package build could miss. The local `gmail/`
replacement is excluded from the hash-checked vendor output and restored before
compilation. Dependency or module metadata changes can require a new hash; local
implementation-only changes do not.

### Original build order

| Phase | Scope | Done when |
|---|---|---|
| 0 | Config, provider, PKCE login, flock'd token store, `auth whoami` | Token survives a week and refreshes under concurrent invocation |
| 1 | `mail search`/`list`/`read` | Agent can answer "what did Emiel send me about X" |
| 2 | `cal agenda`/`freebusy`/`find-slot` | Agent can answer "when am I free Thursday" |
| 3 | Writes behind `--confirm`: `mail send`, `mail reply`, `cal create` | Dry-run output is reviewable |
| 4 | `schema`, SQLite envelope cache with CONDSTORE incremental sync | Search is offline and fast |

Phases 1 and 2 are where nearly all the value is. Resist starting on the cache.

---

## 8. Known risks

- **The borrowed client can vanish.** Mozilla's source comment says the hardcoded
  registration disappears once Thunderbird moves to dynamic client registration. No timeline,
  but it's the declared direction. Mitigated by provider-as-config: swapping to your own
  client is a config edit plus one re-login.
- **PKCE/redirect drift.** Thunderbird's flow parameters change more often than the
  credential. Pin from searchfox, and if login breaks after working fine, check those first.
- **Blast radius.** `https://mail.google.com/` plus `auth/calendar` on a network-reachable
  box is total control of both. Encrypt the token at rest, keep the file `0600` under a
  dedicated service user, and when you register your own client, narrow to
  `calendar.events` and IMAP-via-app-password.
- **Consent screen attribution.** Your Google security page will report this as Mozilla
  Thunderbird. If you ever audit connected apps, you'll need to remember that's you.
