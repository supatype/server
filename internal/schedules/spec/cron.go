package spec

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron is a parsed five-field expression: minute, hour, day of month, month, day of week. It is the
// dialect packages/schema-extract/src/cron-expression.ts checks at push, and the two must agree.
//
// A field is `*`, a number, a range a-b, or a comma list of those; `*` or a range may take a step
// (`*/n`, `a-b/n`). Numbers only: no names, macros, seconds, `?`, `L`, `W` or `#`. Sunday is 0 or 7.
// Times are UTC. When the day of month and the day of week are both restricted, a day matches if
// either does (the standard behaviour); when one is `*`, only the other counts.
type Cron struct {
	minutes, hours, days, months, weekdays uint64
	// anyDay and anyWeekday are true when that field was written as `*` or `*/n`.
	anyDay, anyWeekday bool
}

type cronField struct {
	name     string
	min, max int
}

var cronFields = [5]cronField{
	{"minute", 0, 59},
	{"hour", 0, 23},
	{"day of month", 1, 31},
	{"month", 1, 12},
	{"day of week", 0, 7},
}

// horizon is how far ahead Next looks before it decides an expression never matches. Eight years
// covers 29 February across a skipped leap year at a century.
const horizon = 8 * 366 * 24 * time.Hour

// ParseCron reads an expression. The error says which field is wrong.
func ParseCron(expr string) (*Cron, error) {
	parts := strings.Fields(expr)
	if len(parts) != len(cronFields) {
		return nil, fmt.Errorf("has %d fields; it takes five (minute hour day-of-month month day-of-week)", len(parts))
	}
	var sets [5]uint64
	for i, text := range parts {
		set, err := parseField(text, cronFields[i])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cronFields[i].name, err)
		}
		sets[i] = set
	}
	// Seven is Sunday as well as zero.
	if sets[4]&(1<<7) != 0 {
		sets[4] = sets[4]&^(1<<7) | 1
	}
	return &Cron{
		minutes: sets[0], hours: sets[1], days: sets[2], months: sets[3], weekdays: sets[4],
		anyDay: strings.HasPrefix(parts[2], "*"), anyWeekday: strings.HasPrefix(parts[4], "*"),
	}, nil
}

func parseField(text string, f cronField) (uint64, error) {
	var set uint64
	for _, part := range strings.Split(text, ",") {
		bits, err := parsePart(part, f)
		if err != nil {
			return 0, err
		}
		set |= bits
	}
	return set, nil
}

// parsePart reads one piece of a comma list into its set of values.
func parsePart(part string, f cronField) (uint64, error) {
	body, stepText, hasStep := strings.Cut(part, "/")
	step := 1
	if hasStep {
		n, ok := wholeNumber(stepText)
		if !ok || n < 1 {
			return 0, fmt.Errorf("%q has a step that is not a whole number of at least 1", part)
		}
		step = n
	}
	low, high, err := parseBounds(body, part, hasStep, f)
	if err != nil {
		return 0, err
	}
	var set uint64
	for v := low; v <= high; v += step {
		set |= 1 << v
	}
	return set, nil
}

// parseBounds reads `*`, a number or a range into its lowest and highest value.
func parseBounds(body, part string, hasStep bool, f cronField) (int, int, error) {
	if body == "*" {
		return f.min, f.max, nil
	}
	ends := strings.Split(body, "-")
	nums := make([]int, 0, 2)
	for _, end := range ends {
		n, ok := wholeNumber(end)
		if !ok || len(ends) > 2 {
			return 0, 0, fmt.Errorf("%q is not a number, a range or *", part)
		}
		nums = append(nums, n)
	}
	if len(nums) == 1 && hasStep {
		return 0, 0, fmt.Errorf("%q has a step on a single number; use a range or *", part)
	}
	low, high := nums[0], nums[len(nums)-1]
	switch {
	case low < f.min || high > f.max:
		return 0, 0, fmt.Errorf("%q is outside %d to %d", part, f.min, f.max)
	case low > high:
		return 0, 0, fmt.Errorf("%q is a range that runs backwards", part)
	}
	return low, high, nil
}

// wholeNumber reads one to four digits, and nothing else: no sign, no space, no letters.
func wholeNumber(s string) (int, bool) {
	if len(s) == 0 || len(s) > 4 {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// Next is the first minute strictly after t that the expression matches, in UTC, or the zero time when
// none comes within the horizon. It steps a day, an hour or a minute at a time, whichever the first
// field that does not match allows.
func (c *Cron) Next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(horizon)
	for t.Before(limit) {
		switch {
		case !c.has(c.months, int(t.Month())) || !c.dayMatches(t):
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		case !c.has(c.hours, t.Hour()):
			t = t.Truncate(time.Hour).Add(time.Hour)
		case !c.has(c.minutes, t.Minute()):
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

func (c *Cron) has(set uint64, v int) bool { return set&(1<<v) != 0 }

// dayMatches applies the day of month and day of week rule.
func (c *Cron) dayMatches(t time.Time) bool {
	dom := c.has(c.days, t.Day())
	dow := c.has(c.weekdays, int(t.Weekday()))
	if c.anyDay || c.anyWeekday {
		return dom && dow
	}
	return dom || dow
}
