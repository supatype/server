package spec

import (
	"strings"
	"testing"
)

// withSession is the sample integration with a session lookup added to its connection.
func withSession(t *testing.T) Integration {
	t.Helper()
	it := mustIntegration(t, sampleIntegration)
	it.Connection.Session = &Session{
		Request: RequestSpec{Method: "GET", Path: "/accounts/{tenant}/owner"},
		Claims:  map[string]string{"app_metadata.account_id": "account.id"},
	}
	return it
}

func TestASessionLookupValidates(t *testing.T) {
	it := withSession(t)
	if err := it.Validate("acme"); err != nil {
		t.Fatalf("a session lookup with an app_metadata claim should validate: %v", err)
	}
	it.Connection.Session.Request.Method = ""
	if err := it.Validate("acme"); err != nil {
		t.Fatalf("a missing method means GET and should validate: %v", err)
	}
}

func TestASessionLookupIsRefusedWhenItIsWrong(t *testing.T) {
	cases := map[string]func(*Session){
		`must be app_metadata.<name>`:    func(s *Session) { s.Claims = map[string]string{"user_metadata.account_id": "account.id"} },
		`"app_metadata." must be`:        func(s *Session) { s.Claims = map[string]string{"app_metadata.": "account.id"} },
		`"app_metadata.x" has no path`:   func(s *Session) { s.Claims = map[string]string{"app_metadata.x": ""} },
		`names no claims`:                func(s *Session) { s.Claims = nil },
		`request.path is empty`:          func(s *Session) { s.Request.Path = "" },
		`is not GET or POST`:             func(s *Session) { s.Request.Method = "DELETE" },
		`unknown placeholder {account}`:  func(s *Session) { s.Request.Path = "/a/{account}" },
		`uses {tenant} but the integrat`: nil,
	}
	for want, mutate := range cases {
		it := withSession(t)
		if mutate == nil {
			it.TenantPattern = ""
			it.Connection.KeyURL, it.Connection.BaseURL = "https://one.example.test/token", "https://one.example.test/api"
			it.Connection.Exchange = nil
			it.Events, it.SignIn = nil, nil
		} else {
			mutate(it.Connection.Session)
		}
		err := it.Validate("acme")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestCloneOfASessionSharesNothing(t *testing.T) {
	it := withSession(t)
	it.Connection.Session.Request.Body = []byte(`{"q":1}`)
	cp := it.Clone()
	cp.Connection.Session.Claims["app_metadata.account_id"] = "changed"
	cp.Connection.Session.Request.Body[2] = 'X'
	if it.Connection.Session.Claims["app_metadata.account_id"] != "account.id" ||
		string(it.Connection.Session.Request.Body) != `{"q":1}` {
		t.Errorf("a change to the clone reached the original: %+v", it.Connection.Session)
	}
}
