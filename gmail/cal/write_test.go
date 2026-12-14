package cal

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

const weekdaySeries = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:test\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:work@google.com\r\n" +
	"DTSTAMP:20240701T000000Z\r\n" +
	"SUMMARY:Work\r\n" +
	"DTSTART;TZID=Australia/Melbourne:20240723T090000\r\n" +
	"DTEND;TZID=Australia/Melbourne:20240723T170000\r\n" +
	"RRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:work@google.com\r\n" +
	"DTSTAMP:20240701T000000Z\r\n" +
	"SUMMARY:Work (late start)\r\n" +
	"RECURRENCE-ID;TZID=Australia/Melbourne:20261222T090000\r\n" +
	"DTSTART;TZID=Australia/Melbourne:20261222T110000\r\n" +
	"DTEND;TZID=Australia/Melbourne:20261222T170000\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func occurrenceDays(t *testing.T, cal *ical.Calendar, loc *time.Location) []string {
	t.Helper()
	from := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)
	events, err := expandEvents(cal.Events(), from, from.AddDate(0, 0, 3), loc, "primary")
	if err != nil {
		t.Fatal(err)
	}
	var days []string
	for _, e := range events {
		days = append(days, e.Start)
	}
	return days
}

// TestExcludeOccurrenceRemovesOnlyThatDay deletes one day of a weekday
// series, and the day of a modified occurrence, and checks the series
// still yields every other day.
func TestExcludeOccurrenceRemovesOnlyThatDay(t *testing.T) {
	loc, err := time.LoadLocation("Australia/Melbourne")
	if err != nil {
		t.Fatal(err)
	}
	cal, err := ical.NewDecoder(strings.NewReader(weekdaySeries)).Decode()
	if err != nil {
		t.Fatal(err)
	}

	before := occurrenceDays(t, cal, loc)
	want := []string{"2026-12-21T09:00:00+11:00", "2026-12-22T11:00:00+11:00", "2026-12-23T09:00:00+11:00"}
	if strings.Join(before, ",") != strings.Join(want, ",") {
		t.Fatalf("before: got %v, want %v", before, want)
	}

	for _, day := range []string{"2026-12-21T09:00:00+11:00", "2026-12-22T09:00:00+11:00"} {
		occ, _ := time.Parse(time.RFC3339, day)
		if err := excludeOccurrence(cal, "work@google.com", occ, loc); err != nil {
			t.Fatalf("excluding %s: %v", day, err)
		}
	}

	after := occurrenceDays(t, cal, loc)
	if strings.Join(after, ",") != "2026-12-23T09:00:00+11:00" {
		t.Fatalf("after: got %v, want only 23 Dec", after)
	}
	for _, e := range cal.Events()[1:] {
		if status, _ := e.Status(); status != ical.EventCancelled {
			t.Fatalf("every override left should be a cancelled copy; got status %q", status)
		}
	}
	for _, exdate := range cal.Events()[0].Props[ical.PropExceptionDates] {
		if tzid := exdate.Params.Get(ical.PropTimezoneID); tzid != "Australia/Melbourne" || !strings.HasSuffix(exdate.Value, "T090000") {
			t.Fatalf("EXDATE should match DTSTART's TZID and local time; got TZID=%q value=%q", tzid, exdate.Value)
		}
	}
	if seq, _ := cal.Events()[0].Props.Get(ical.PropSequence).Int(); seq != 2 {
		t.Fatalf("SEQUENCE should rise once per excluded occurrence, so Google applies the write; got %d", seq)
	}
}

// TestExcludeOccurrenceSurvivesGoogleStrippingTheExdate keeps the day
// deleted when the server drops the new EXDATE, as Google does for events
// it created, because the cancelled override remains.
func TestExcludeOccurrenceSurvivesGoogleStrippingTheExdate(t *testing.T) {
	loc, _ := time.LoadLocation("Australia/Melbourne")
	cal, err := ical.NewDecoder(strings.NewReader(weekdaySeries)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	occ := time.Date(2026, 12, 21, 9, 0, 0, 0, loc)
	if err := excludeOccurrence(cal, "work@google.com", occ, loc); err != nil {
		t.Fatal(err)
	}
	cal.Events()[0].Props.Del(ical.PropExceptionDates)

	days := occurrenceDays(t, cal, loc)
	if strings.Join(days, ",") != "2026-12-22T11:00:00+11:00,2026-12-23T09:00:00+11:00" {
		t.Fatalf("got %v, want 21 Dec gone and 22-23 Dec kept", days)
	}
	if gone, err := occurrenceGone(cal, "work@google.com", occ, loc); err != nil || !gone {
		t.Fatalf("occurrenceGone = %v, %v; want true", gone, err)
	}
}

// TestExcludeOccurrenceRefusesATimeOffTheSeries refuses an id whose time
// isn't one of the series' occurrences, rather than writing a no-op EXDATE.
func TestExcludeOccurrenceRefusesATimeOffTheSeries(t *testing.T) {
	loc, _ := time.LoadLocation("Australia/Melbourne")
	cal, err := ical.NewDecoder(strings.NewReader(weekdaySeries)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	saturday := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)
	if err := excludeOccurrence(cal, "work@google.com", saturday, loc); err == nil {
		t.Fatal("expected an error for a Saturday, which the weekday series never has")
	}
}
