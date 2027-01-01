package emailoutbox

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/gofrs/uuid"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

type row = map[string]json.RawMessage

// events names the schema's word for each kind of change that can send an email.
var events = map[string]string{"insert": "create", "update": "update"}

// seedsFor is the emails a batch of committed changes asks for.
func seedsFor(emails proxy.Emails, txns []changelog.WebhookTxn) []seed {
	var out []seed
	for _, txn := range txns {
		for i, change := range txn.Changes {
			after := current(change)
			declared := emails[change.Table]
			for _, name := range slices.Sorted(maps.Keys(declared)) {
				if !fires(declared[name], change, after) {
					continue
				}
				s := newSeed(declared[name], change, after)
				s.name = name
				// Numbered within the transaction: a large one comes in several parts.
				s.eventID = fmt.Sprintf("%s:%s.%s:%d:%s", txn.CommitLSN, change.Schema, change.Table, txn.First+i, name)
				out = append(out, s)
			}
		}
	}
	return out
}

func newSeed(decl proxy.ModelEmail, change changelog.WebhookChange, after row) seed {
	s := seed{
		id: uuid.Must(uuid.NewV4()).String(), model: decl.Model, table: change.Table,
		event: events[change.Op], record: row{}, details: map[string]string{},
	}
	for _, column := range change.Key {
		if value, ok := after[column]; ok {
			s.record[column] = value
		}
	}
	for tag, column := range decl.Details {
		if text, ok := asText(after[column]); ok {
			s.details[tag] = text
		}
	}
	if decl.To.Column != "" {
		to, _ := asText(after[decl.To.Column])
		to = strings.TrimSpace(to)
		s.recipient = &to
	}
	return s
}

// current is the record after the change. Postgres leaves a large value that did not change out of an
// update, and the record before it still has it.
func current(change changelog.WebhookChange) row {
	out := maps.Clone(change.Old)
	if out == nil {
		out = row{}
	}
	maps.Copy(out, change.Row)
	return out
}

// fires says whether a change sends the email. An update sends a conditional email only when the
// record starts to match, so a later edit does not send it again.
func fires(decl proxy.ModelEmail, change changelog.WebhookChange, after row) bool {
	event, ok := events[change.Op]
	if !ok || !slices.Contains(decl.Events, event) || !matches(decl.When, after) {
		return false
	}
	return change.Op == "insert" || len(decl.When) == 0 || !matches(decl.When, change.Old)
}

func matches(when map[string]proxy.EmailCondition, record row) bool {
	for column, want := range when {
		// A record that does not say what the column holds matches nothing, not even "is empty".
		if have, known := record[column]; !known || !holds(want, have) {
			return false
		}
	}
	return true
}

// holds says whether a column's value passes every check of a condition. One with no value is not
// equal to anything, and neither more nor less than anything.
func holds(want proxy.EmailCondition, have json.RawMessage) bool {
	equals := func(v proxy.EmailValue) bool { return same(have, json.RawMessage(v)) }
	text, _ := asText(have)
	switch {
	case want.Eq != nil && !equals(want.Eq),
		want.Neq != nil && equals(want.Neq),
		want.Gt != nil && !ordered(have, want.Gt, 1),
		want.Lt != nil && !ordered(have, want.Lt, -1),
		len(want.In) > 0 && !slices.ContainsFunc(want.In, equals),
		want.Empty != nil && *want.Empty != (text == ""):
		return false
	}
	return true
}

// ordered says whether a stored number is on one side of a declared one: 1 for more, -1 for less. It is
// false when either is not a number.
func ordered(have json.RawMessage, want proxy.EmailValue, side int) bool {
	a, _ := asText(have)
	b, _ := asText(json.RawMessage(want))
	order, ok := compareNumbers(a, b)
	return ok && order == side
}

// same compares a stored value with a declared one. A number is compared as a number, whichever side
// wrote it as a string, because a decimal keeps its trailing zeros in the change log.
func same(have, want json.RawMessage) bool {
	a, okA := asText(have)
	b, okB := asText(want)
	if !okA || !okB {
		return false
	}
	if a == b {
		return true
	}
	if !isNumber(have) && !isNumber(want) {
		return false
	}
	order, ok := compareNumbers(a, b)
	return ok && order == 0
}

func isNumber(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9')
}

var plainNumber = regexp.MustCompile(`^-?[0-9]{1,400}(\.[0-9]{1,400})?$`)

// compareNumbers is cmp.Compare for two written numbers. ok is false when either is not one.
func compareNumbers(a, b string) (order int, ok bool) {
	if plainNumber.MatchString(a) && plainNumber.MatchString(b) {
		x, okX := new(big.Rat).SetString(a)
		y, okY := new(big.Rat).SetString(b)
		if !okX || !okY {
			return 0, false
		}
		return x.Cmp(y), true
	}
	// An exponent: only a floating point column writes one.
	x, errX := strconv.ParseFloat(a, 64)
	y, errY := strconv.ParseFloat(b, 64)
	if errX != nil || errY != nil || math.IsNaN(x) || math.IsNaN(y) {
		return 0, false
	}
	return cmp.Compare(x, y), true
}

// asText is a column's value as an email shows it, and false for a null or missing one. A number is
// kept as written, so that 12.50 stays 12.50 and a long id keeps every digit.
func asText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	if raw[0] != '"' {
		return string(raw), true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	return text, true
}
