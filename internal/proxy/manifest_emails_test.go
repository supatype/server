package proxy

import (
	"encoding/json"
	"testing"
)

const emailsManifest = `{
  "schema": "public",
  "emails": {
    "bookings": {
      "bookingConfirmed": {
        "model": "Booking",
        "events": ["update"],
        "when": {"status": "confirmed", "guests": 9007199254740993, "paid": true},
        "to": {"column": "email"},
        "details": {"name": "full_name"},
        "perAddressPerDay": 3
      },
      "newBooking": {
        "model": "Booking",
        "events": ["create"],
        "to": {"env": "OWNER_EMAIL"},
        "details": {}
      }
    }
  }
}`

func TestEmailsLoadFromTheManifest(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(emailsManifest))
	if err != nil {
		t.Fatalf("the emails manifest must parse: %v", err)
	}
	table, entry, ok := m.EmailNamed("bookingConfirmed")
	if !ok || table != "bookings" || entry.Model != "Booking" || entry.To.Column != "email" || entry.To.Env != "" || entry.Details["name"] != "full_name" || entry.PerAddressPerDay != 3 {
		t.Fatalf("bookingConfirmed = %q %+v %v", table, entry, ok)
	}
	if string(entry.When["status"].Eq) != `"confirmed"` || string(entry.When["guests"].Eq) != "9007199254740993" || string(entry.When["paid"].Eq) != "true" {
		t.Errorf("when = %+v", entry.When)
	}
	if _, owner, _ := m.EmailNamed("newBooking"); owner.To.Env != "OWNER_EMAIL" || owner.To.Column != "" || owner.When != nil {
		t.Errorf("newBooking = %+v", owner)
	}
	out, err := json.Marshal(entry)
	want := `{"model":"Booking","events":["update"],"when":{"guests":9007199254740993,"paid":true,"status":"confirmed"},"to":{"column":"email"},"details":{"name":"full_name"},"perAddressPerDay":3}`
	if err != nil || string(out) != want {
		t.Errorf("marshal = %s, %v", out, err)
	}
	old, err := ParseRouteManifestJSON([]byte(`{"schema":"public"}`))
	if err != nil || old.Emails != nil {
		t.Errorf("a manifest without emails = %+v, %v", old, err)
	}
}

func TestABadEmailDeclarationIsRefused(t *testing.T) {
	for _, entry := range []string{
		`{"to":{}}`,
		`{"to":{"column":""}}`,
		`{"to":{"column":"a","env":"B"}}`,
		`{"to":{"address":"a@example.com"}}`,
		`{"to":"a@example.com"}`,
		`{"when":{"a":null}}`,
		`{"when":{"a":[1]}}`,
		`{"when":{"a":{}}}`,
		`{"when":{"a":{"in":[]}}}`,
		`{"when":{"a":{"gte":1}}}`,
		`{"when":{"a":{"gt":[1]}}}`,
		`{"when":{"a":{"in":[{}]}}}`,
		`{"when":{"a":{"empty":"yes"}}}`,
	} {
		raw := `{"emails":{"t":{"n":` + entry + `}}}`
		if _, err := ParseRouteManifestJSON([]byte(raw)); err == nil {
			t.Errorf("%s was accepted", entry)
		}
	}
}

func TestTheChecksOfAConditionAreKeptAsWritten(t *testing.T) {
	const when = `{"a":{"neq":"x","gt":9007199254740993,"lt":"12.50","in":[1,"b",true],"empty":false}}`
	var email ModelEmail
	if err := json.Unmarshal([]byte(`{"to":{"env":"X"},"when":`+when+`}`), &email); err != nil {
		t.Fatal(err)
	}
	copied := cloneEmail(email)
	copied.When["a"].Gt[0], copied.When["a"].In[1][1] = 'X', 'X'
	if out, err := json.Marshal(email.When); err != nil || string(out) != when {
		t.Errorf("when = %s, %v", out, err)
	}
}

func TestCloneAndMergeCopyTheEmails(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(emailsManifest))
	if err != nil {
		t.Fatal(err)
	}
	cp := CloneRouteManifest(m)
	entry := cp.Emails["bookings"]["bookingConfirmed"]
	entry.Events[0], entry.Details["name"], entry.When["status"].Eq[1] = "create", "other", 'X'
	original := m.Emails["bookings"]["bookingConfirmed"]
	if original.Events[0] != "update" || original.Details["name"] != "full_name" || string(original.When["status"].Eq) != `"confirmed"` {
		t.Errorf("the clone shares data: %+v", original)
	}
	MergeRouteManifest(m, &RouteManifest{Emails: Emails{"orders": {"orderPlaced": {Model: "Order"}}}})
	if _, kept := m.Emails["bookings"]; kept || m.Emails["orders"]["orderPlaced"].Model != "Order" {
		t.Errorf("emails were not replaced wholesale: %+v", m.Emails)
	}
	MergeRouteManifest(m, &RouteManifest{})
	if len(m.Emails) != 1 {
		t.Errorf("an overlay without emails changed them: %+v", m.Emails)
	}
	MergeRouteManifest(m, &RouteManifest{Emails: Emails{}})
	if len(m.Emails) != 0 {
		t.Errorf("an empty map did not clear the emails: %+v", m.Emails)
	}
}

func TestEmailLookupsAnswerWhenAbsent(t *testing.T) {
	var none *RouteManifest
	if _, _, ok := none.EmailNamed("x"); ok {
		t.Error("a nil manifest must not report an email")
	}
	m := &RouteManifest{Emails: Emails{"b": {"z": {}}, "a": {"y": {}}}}
	if _, _, ok := m.EmailNamed("missing"); ok {
		t.Error("found a name that is not declared")
	}
	if names := m.Emails.Names(); len(names) != 2 || names[0] != "y" || names[1] != "z" {
		t.Errorf("names = %v", names)
	}
}
