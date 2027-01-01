package emailoutbox

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

func record(t *testing.T, raw string) row {
	t.Helper()
	if raw == "" {
		return nil
	}
	var out row
	require.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

func confirmed(when string, on ...string) proxy.ModelEmail {
	email := proxy.ModelEmail{
		Model: "Booking", Events: on, To: proxy.EmailTo{Column: "email"},
		Details: map[string]string{"name": "name", "total": "total"},
	}
	if when != "" {
		if err := json.Unmarshal([]byte(when), &email.When); err != nil {
			panic(err)
		}
	}
	return email
}

func TestAnEmailFiresWhenItsConditionStartsToHold(t *testing.T) {
	const when = `{"status":"confirmed","guests":2}`
	cases := []struct {
		name, op, old, now, when string
		on                       []string
		want                     bool
	}{
		{"created and matching", "insert", "", `{"status":"confirmed","guests":2}`, when, []string{"create"}, true},
		{"created and not matching", "insert", "", `{"status":"new","guests":2}`, when, []string{"create"}, false},
		{"only part matches", "insert", "", `{"status":"confirmed","guests":3}`, when, []string{"create"}, false},
		{"a create nobody asked about", "insert", "", `{"status":"confirmed","guests":2}`, when, []string{"update"}, false},
		{"starts to match", "update", `{"status":"new","guests":2}`, `{"status":"confirmed","guests":2}`, when, []string{"update"}, true},
		{"matched already", "update", `{"status":"confirmed","guests":2}`, `{"status":"confirmed","guests":2}`, when, []string{"update"}, false},
		{"stops matching", "update", `{"status":"confirmed","guests":2}`, `{"status":"new","guests":2}`, when, []string{"update"}, false},
		{"any update", "update", `{"status":"new"}`, `{"status":"new"}`, "", []string{"update"}, true},
		{"a delete", "delete", `{"status":"confirmed","guests":2}`, "", when, []string{"create", "update"}, false},
		{"a null never matches", "insert", "", `{"status":null,"guests":2}`, when, []string{"create"}, false},
		{"goes over a number", "update", `{"guests":10}`, `{"guests":11}`, `{"guests":{"gt":10}}`, []string{"update"}, true},
		{"was over it already", "update", `{"guests":11}`, `{"guests":12}`, `{"guests":{"gt":10}}`, []string{"update"}, false},
		{"gets filled in", "update", `{"paidAt":null}`, `{"paidAt":"2027-01-01"}`, `{"paidAt":{"empty":false}}`, []string{"update"}, true},
		{"stays empty", "update", `{"paidAt":null}`, `{"paidAt":null}`, `{"paidAt":{"empty":true}}`, []string{"update"}, false},
		{"an unchanged large value is read from before", "update", `{"status":"new","guests":2,"name":"x"}`, `{"status":"confirmed","guests":2}`,
			`{"status":"confirmed","name":"x"}`, []string{"update"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			change := changelog.WebhookChange{Table: "bookings", Op: c.op, Row: record(t, c.now), Old: record(t, c.old)}
			assert.Equal(t, c.want, fires(confirmed(c.when, c.on...), change, current(change)))
		})
	}
}

func TestEachCheckOfACondition(t *testing.T) {
	cases := []struct {
		have, when string
		want       bool
	}{
		{`"new"`, `{"neq":"cancelled"}`, true}, {`"cancelled"`, `{"neq":"cancelled"}`, false},
		{`null`, `{"neq":"cancelled"}`, true}, {`2`, `{"neq":2.0}`, false},
		{`11`, `{"gt":10}`, true}, {`10`, `{"gt":10}`, false}, {`9`, `{"gt":10}`, false}, {`100.01`, `{"gt":"100"}`, true},
		{`9007199254740993`, `{"gt":"9007199254740992"}`, true}, {`1e+20`, `{"gt":5}`, true},
		{`null`, `{"gt":-1}`, false}, {`"many"`, `{"gt":1}`, false}, {`"many"`, `{"lt":1}`, false}, {`"NaN"`, `{"gt":1}`, false}, {`"NaN"`, `{"lt":1}`, false},
		{`9`, `{"lt":10}`, true}, {`10.0`, `{"lt":10}`, false}, {`null`, `{"lt":10}`, false},
		{`7`, `{"gt":5,"lt":10}`, true}, {`12`, `{"gt":5,"lt":10}`, false}, {`7`, `{"gt":5,"neq":7}`, false},
		{`"b"`, `{"in":["a","b"]}`, true}, {`"c"`, `{"in":["a","b"]}`, false}, {`null`, `{"in":["a"]}`, false}, {`2.0`, `{"in":[1,2]}`, true},
		{`null`, `{"empty":true}`, true}, {`""`, `{"empty":true}`, true}, {`"x"`, `{"empty":true}`, false}, {`0`, `{"empty":true}`, false},
		{`null`, `{"empty":false}`, false}, {`""`, `{"empty":false}`, false}, {`"2027-01-01"`, `{"empty":false}`, true}, {`false`, `{"empty":false}`, true},
	}
	for _, c := range cases {
		email := confirmed(`{"a":`+c.when+`}`, "create")
		assert.Equal(t, c.want, matches(email.When, record(t, `{"a":`+c.have+`}`)), "%s %s", c.have, c.when)
		assert.False(t, matches(email.When, row{}), "a column nobody knows matches nothing: %s", c.when)
	}
}

func TestValuesAreComparedByWhatTheyMean(t *testing.T) {
	cases := []struct {
		have, want string
		same       bool
	}{
		{`"a"`, `"a"`, true}, {`"a"`, `"A"`, false}, {`true`, `true`, true}, {`true`, `false`, false},
		{`12.50`, `12.5`, true}, {`12.50`, `"12.5"`, true}, {`"12.50"`, `12.5`, true}, {`12.50`, `12.51`, false},
		{`"12.50"`, `"12.5"`, false}, {`"1"`, `"01"`, false},
		{`9007199254740993`, `"9007199254740993"`, true}, {`9007199254740993`, `"9007199254740992"`, false},
		{`1e-07`, `1e-7`, true}, {`1e-07`, `"x"`, false}, {`-3`, `-3.0`, true}, {`1`, `true`, false},
		{`null`, `"null"`, false}, {``, `""`, false}, {`"broken`, `"broken"`, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.same, same(json.RawMessage(c.have), json.RawMessage(c.want)), "%s and %s", c.have, c.want)
	}
}

func TestAQueuedEmailHoldsOnlyWhatItsDesignMayUse(t *testing.T) {
	txns := []changelog.WebhookTxn{{CommitLSN: "0/10", Changes: []changelog.WebhookChange{
		{Schema: "public", Table: "bookings", Op: "insert", Key: []string{"id"},
			Row: record(t, `{"id":7,"email":" ada@mail.test ","name":"Ada","total":12.50,"secret":"s3cret"}`)},
		{Schema: "public", Table: "other", Op: "insert", Row: record(t, `{"id":1}`)},
		{Schema: "public", Table: "bookings", Op: "insert", Key: []string{"id"}, Row: record(t, `{"id":8,"email":null,"name":null}`)},
	}}}
	owner := confirmed("", "create")
	owner.To = proxy.EmailTo{Env: "OWNER_EMAIL"}
	seeds := seedsFor(proxy.Emails{"bookings": {"thanks": confirmed("", "create"), "newBooking": owner}}, txns)
	require.Len(t, seeds, 4)

	assert.Equal(t, "newBooking", seeds[0].name)
	assert.Nil(t, seeds[0].recipient, "a fixed address is read when the email is sent")
	assert.Equal(t, "ada@mail.test", *seeds[1].recipient)
	assert.Equal(t, map[string]string{"name": "Ada", "total": "12.50"}, seeds[1].details)
	assert.Equal(t, row{"id": json.RawMessage("7")}, seeds[1].record)
	assert.Equal(t, "create", seeds[1].event)
	assert.Equal(t, "", *seeds[3].recipient)
	assert.Empty(t, seeds[3].details)

	ids := map[string]bool{}
	for _, s := range seeds {
		ids[s.eventID] = true
	}
	assert.Len(t, ids, 4, "each email of a transaction has an id of its own")
}
