package spec

import (
	"strings"
	"testing"
	"time"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// What the parser accepts is what packages/schema-extract/src/cron-expression.ts lets a push send:
// each of these has its twin in that package's tests.
func TestParseCronAcceptsTheFiveFieldDialect(t *testing.T) {
	for _, expr := range []string{
		"* * * * *",
		"0 3 * * *",
		"*/15 * * * *",
		"0 9-17 * * 1-5",
		"0,30 * * * *",
		"0 0 1 1 *",
		"0 0 * * 7",
		"10-50/10 * * * *",
		"  0   3  *  *  * ",
	} {
		if _, err := ParseCron(expr); err != nil {
			t.Errorf("ParseCron(%q) = %v, want it accepted", expr, err)
		}
	}
}

func TestParseCronRefusesWhatTheDialectLeavesOut(t *testing.T) {
	for _, c := range []struct{ expr, why string }{
		{"", "0 fields"},
		{"* * * *", "4 fields"},
		{"0 0 3 * * *", "6 fields"},
		{"@daily", "1 fields"},
		{"60 * * * *", "minute: "},
		{"* 24 * * *", "hour: "},
		{"* * 0 * *", "day of month: "},
		{"* * 32 * *", "day of month: "},
		{"* * * 13 *", "month: "},
		{"* * * * 8", "day of week: "},
		{"* * * jan *", "month: "},
		{"* * * * mon", "day of week: "},
		{"5-1 * * * *", "runs backwards"},
		{"*/0 * * * *", "step"},
		{"*/x * * * *", "step"},
		{"5/10 * * * *", "step on a single number"},
		{"1,,2 * * * *", "minute: "},
		{"? * * * *", "minute: "},
		{"1-2-3 * * * *", "minute: "},
		{"*/5/5 * * * *", "step"},
		{"-1 * * * *", "minute: "},
		{"12345 * * * *", "minute: "},
	} {
		_, err := ParseCron(c.expr)
		if err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("ParseCron(%q) = %v, want an error containing %q", c.expr, err, c.why)
		}
	}
}

func TestCronNextIsTheFirstMatchingMinuteAfterTheMoment(t *testing.T) {
	// 12 December 2026 is a Saturday.
	for _, c := range []struct{ expr, after, want string }{
		{"* * * * *", "2026-12-12T10:00:30Z", "2026-12-12T10:01:00Z"},
		{"* * * * *", "2026-12-12T10:00:00Z", "2026-12-12T10:01:00Z"},
		{"0 3 * * *", "2026-12-12T10:00:00Z", "2026-12-13T03:00:00Z"},
		{"0 3 * * *", "2026-12-12T02:59:59Z", "2026-12-12T03:00:00Z"},
		{"0 3 * * *", "2026-12-12T03:00:00Z", "2026-12-13T03:00:00Z"},
		{"*/15 * * * *", "2026-12-12T10:07:00Z", "2026-12-12T10:15:00Z"},
		{"*/15 * * * *", "2026-12-12T10:45:00Z", "2026-12-12T11:00:00Z"},
		{"0,30 * * * *", "2026-12-12T23:30:00Z", "2026-12-13T00:00:00Z"},
		{"0 9-17 * * 1-5", "2026-12-12T10:00:00Z", "2026-12-14T09:00:00Z"},
		{"0 0 1 1 *", "2026-12-12T10:00:00Z", "2027-01-01T00:00:00Z"},
		{"30 6 * 6 *", "2026-12-12T10:00:00Z", "2027-06-01T06:30:00Z"},
		{"0 0 29 2 *", "2026-12-12T10:00:00Z", "2028-02-29T00:00:00Z"},
		{"0 0 15 * *", "2026-12-12T10:00:00Z", "2026-12-15T00:00:00Z"},
		{"0 0 * * 1", "2026-12-12T10:00:00Z", "2026-12-14T00:00:00Z"},
		{"0 0 * * 7", "2026-12-12T10:00:00Z", "2026-12-13T00:00:00Z"},
		{"0 0 * * 0", "2026-12-12T10:00:00Z", "2026-12-13T00:00:00Z"},
		// A moment in another zone is read as the UTC moment it is: 12:00 at +02:00 is 10:00 UTC.
		{"0 11 * * *", "2026-12-12T12:00:00+02:00", "2026-12-12T11:00:00Z"},
	} {
		cron, err := ParseCron(c.expr)
		if err != nil {
			t.Fatalf("ParseCron(%q): %v", c.expr, err)
		}
		got := cron.Next(at(t, c.after))
		if !got.Equal(at(t, c.want)) || got.Location() != time.UTC {
			t.Errorf("%q after %s: got %s, want %s", c.expr, c.after, got, c.want)
		}
	}
}

// When the day of month and the day of week are both restricted a day matches if either does; when
// one is `*`, only the other counts.
func TestCronNextTakesEitherDayWhenBothAreRestricted(t *testing.T) {
	cron, err := ParseCron("0 0 13 * 5")
	if err != nil {
		t.Fatal(err)
	}
	first := cron.Next(at(t, "2026-12-12T10:00:00Z"))
	if want := at(t, "2026-12-13T00:00:00Z"); !first.Equal(want) {
		t.Fatalf("the 13th (a Sunday) matches by day of month: got %s, want %s", first, want)
	}
	second := cron.Next(first)
	if want := at(t, "2026-12-18T00:00:00Z"); !second.Equal(want) {
		t.Errorf("the next Friday matches by day of week: got %s, want %s", second, want)
	}
}

func TestCronNextIsZeroForADayThatDoesNotExist(t *testing.T) {
	cron, err := ParseCron("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if got := cron.Next(at(t, "2026-12-12T10:00:00Z")); !got.IsZero() {
		t.Errorf("the 30th of February came due at %s", got)
	}
}
