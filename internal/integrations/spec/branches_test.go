package spec

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateRefusesASignInOrConnectionThatCannotWork(t *testing.T) {
	cases := map[string]func(*Integration){
		"signIn.issuer is empty":            func(it *Integration) { it.SignIn.Issuer = "" },
		"signIn.subject names no path":      func(it *Integration) { it.SignIn.Subject = nil },
		"signIn lifetimes must be":          func(it *Integration) { it.SignIn.SessionLifetimeSeconds = 0 },
		"signIn lifetimes must be positive": func(it *Integration) { it.SignIn.LeewaySeconds = -1 },
		"signIn.audience":                   func(it *Integration) { it.SignIn.Audience = Value{Secret: &SecretRef{}} },
		`unknown alg "none"`:                func(it *Integration) { it.SignIn.Verify.Alg = "none" },
		"RS256 needs a jwksUrl":             func(it *Integration) { it.SignIn.Verify = Verify{Alg: "RS256"} },
		"events.signature.header is empty":  func(it *Integration) { it.Events.Signature.Header = "" },
		"unsigned needs a header locator":   func(it *Integration) { it.Events.Tenant = &Locator{Body: "account", Unsigned: true} },
		"connection.baseUrl is empty":       func(it *Integration) { it.Connection.BaseURL = "" },
		"obtain static needs a key":         func(it *Integration) { it.Connection.Obtain = "static" },
		"connection.key": func(it *Integration) {
			it.Connection.Obtain = "static"
			it.Connection.Key = &SecretRef{Env: []string{"lower"}}
		},
		`unknown style "polling"`: func(it *Integration) { it.Connection.Budget = &Budget{Style: "polling"} },
	}
	for want, mutate := range cases {
		it := mustIntegration(t, sampleIntegration)
		mutate(&it)
		if err := it.Validate("acme"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestAKeyVerifiedByAPublishedKeySetValidates(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	it.SignIn.Verify = Verify{Alg: "ES256", JWKSURL: "https://keys.example.test/jwks"}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("a key set verifier was refused: %v", err)
	}
	it.Connection.Obtain = "static"
	it.Connection.Key = &SecretRef{Env: []string{"ACME_KEY"}}
	it.Connection.Budget = &Budget{Style: "headers"}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("a static key was refused: %v", err)
	}
}

func TestASourceMissingItsKeyPartsIsRefused(t *testing.T) {
	ok := Source{Model: "M", Integration: "a", ID: "id", Columns: SourceColumns{ID: "c"}, Map: map[string]string{"x": "y"}}
	noID := ok
	noID.ID = ""
	noColumn := ok
	noColumn.Columns.ID = ""
	noIntegration := ok
	noIntegration.Integration = ""
	for name, s := range map[string]Source{"no id path": noID, "no id column": noColumn, "no integration": noIntegration} {
		if err := s.Validate("t"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := ok.Validate(""); err == nil || !strings.Contains(err.Error(), "no table") {
		t.Errorf("a source with no table: %v", err)
	}
}

func TestTheBodyCapFallsBackToTheDefaultWhenUnset(t *testing.T) {
	var none *Events
	if got := none.EffectiveMaxBytes(); got != DefaultMaxBytes {
		t.Errorf("no events block: %d", got)
	}
	if got := (&Events{}).EffectiveMaxBytes(); got != DefaultMaxBytes {
		t.Errorf("unset: %d", got)
	}
	if got := (&Events{MaxBytes: 1024}).EffectiveMaxBytes(); got != 1024 {
		t.Errorf("set: %d", got)
	}
}

func TestASecretNamesOneOrTwoVariables(t *testing.T) {
	for _, ref := range []SecretRef{{}, {Env: []string{"A", "B", "C"}}} {
		if err := ref.Check(); err == nil || !strings.Contains(err.Error(), "1 or 2 variables") {
			t.Errorf("%v: %v", ref.Env, err)
		}
	}
	if err := (SecretRef{Env: []string{"A", "B"}}).Check(); err != nil {
		t.Errorf("a rotation pair was refused: %v", err)
	}
}

func TestAValueResolvesToItsLiteralOrItsSecret(t *testing.T) {
	if got, err := (Value{Literal: "plain"}).Resolve(fakeSecrets{}); err != nil || got != "plain" {
		t.Errorf("literal: %q, %v", got, err)
	}
	secret := Value{Secret: &SecretRef{Env: []string{"CUR", "PREV"}}}
	if got, err := secret.Resolve(fakeSecrets{"CUR": "new", "PREV": "old"}); err != nil || got != "new" {
		t.Errorf("secret: %q, %v", got, err)
	}
	if _, err := secret.Resolve(fakeSecrets{}); !errors.Is(err, ErrSecretMissing) {
		t.Errorf("unset secret: %v", err)
	}
}

func TestAValueRefusesBytesThatAreNotOneOfItsShapes(t *testing.T) {
	for name, raw := range map[string]string{"empty": "  ", "unterminated string": `"abc`, "bad escape": `"\q"`} {
		var v Value
		if err := v.UnmarshalJSON([]byte(raw)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestTheHostFilterReadsBareHostsAndRefusesNonsense(t *testing.T) {
	doc := map[string]any{
		"url":   "https://account.example.test/admin?x=1",
		"bare":  " account.example.test ",
		"blank": "   ",
		"bad":   "//%zz",
		"none":  "https:///path",
	}
	if got, ok := Get(doc, "url|host"); !ok || got != "account.example.test" {
		t.Errorf("url: %v, %v", got, ok)
	}
	if got, ok := Get(doc, "bare|host"); !ok || got != "account.example.test" {
		t.Errorf("bare host: %v, %v", got, ok)
	}
	for _, path := range []string{"blank|host", "bad|host", "none|host"} {
		if got, ok := Get(doc, path); ok {
			t.Errorf("Get(%q) = %v, want no value", path, got)
		}
	}
}

func TestPlaceholdersListEachNameOnceInOrder(t *testing.T) {
	got, err := Placeholders("https://{tenant}/a/{id}/{tenant}?c={cursor}")
	if err != nil || strings.Join(got, ",") != "tenant,id,cursor" {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := Placeholders("{nope}"); err == nil {
		t.Error("an unknown name was accepted")
	}
}

func TestAnErrorNamesItsKindItsNameAndItsCause(t *testing.T) {
	cause := errors.New("broken")
	err := &Error{Kind: "source", Name: "orders", Err: cause}
	if err.Error() != "source orders: broken" || !errors.Is(err, cause) {
		t.Errorf("error = %q", err)
	}
}

func TestANilSetFindsNothing(t *testing.T) {
	var set *Set
	if got := set.SourcesFor("acme"); got == nil || len(got) != 0 {
		t.Errorf("sources = %v", got)
	}
	if _, ok := set.Integration("acme"); ok {
		t.Error("a nil set held an integration")
	}
}

func TestCloningAnEmptyMapGivesNothing(t *testing.T) {
	if CloneIntegrations(nil) != nil || CloneSources(map[string]Source{}) != nil || CloneErasures(nil) != nil {
		t.Error("an empty map did not clone to nil")
	}
	if cloneValues(nil) != nil || cloneForm(nil) != nil || cloneRef(nil) != nil || cloneChildren(nil) != nil {
		t.Error("a nil part did not clone to nil")
	}
}

func fullListing() *Listing {
	return &Listing{
		Request: RequestSpec{
			Path: "/items", Body: json.RawMessage(`{"a":1}`),
			Variables: map[string]json.RawMessage{"first": json.RawMessage(`10`)},
		},
		Items: "data.items", Page: PageSpec{Style: PageIDCursor, Param: "after"},
		Shape: &ShapeSpec{Map: map[string]string{"a": "b"}},
	}
}

func fullIntegration() Integration {
	form := &Form{Form: map[string]Value{"k": {Secret: &SecretRef{Env: []string{"K"}}}}}
	return Integration{
		Name: "acme", TenantPattern: "[a-z]+",
		SignIn: &SignIn{
			Verify: Verify{Alg: "HS256", Secret: &SecretRef{Env: []string{"S"}}}, Audience: Value{Secret: &SecretRef{Env: []string{"A"}}},
			Subject: []string{"sub"}, Claims: map[string]string{"a": "b"},
		},
		Events: &Events{
			Signature: Signature{Secret: SecretRef{Env: []string{"E"}}}, Tenant: &Locator{Header: "T", Unsigned: true},
			KeepHeaders: []string{"X"}, Handlers: map[string]string{"orders/created": "fn"},
		},
		Connection: &Connection{
			Exchange: form, Swap: form,
			Renew:  &Renew{Form: map[string]Value{"r": {Literal: "x"}}, FinalStatus: []int{400}},
			Key:    &SecretRef{Env: []string{"K"}},
			Budget: &Budget{Style: "body"},
			Session: &Session{
				Request: RequestSpec{Variables: map[string]json.RawMessage{"v": json.RawMessage(`1`)}},
				Claims:  map[string]string{"app_metadata.x": "y"},
			},
		},
		Erasure: map[string]ErasureRule{"t": {EraseTenant: true}},
	}
}

func TestCloningEveryPartOfAnIntegrationSharesNothing(t *testing.T) {
	it := fullIntegration()
	cp := CloneIntegrations(map[string]Integration{"acme": it})["acme"]
	cp.Events.Signature.Secret.Env[0] = "changed"
	cp.Events.KeepHeaders[0] = "changed"
	cp.Events.Handlers["orders/created"] = "changed"
	cp.Connection.Swap.Form["k"].Secret.Env[0] = "changed"
	cp.Connection.Renew.Form["r"] = Value{Literal: "changed"}
	cp.Connection.Renew.FinalStatus[0] = 0
	cp.Connection.Key.Env[0] = "changed"
	cp.Connection.Budget.Style = "changed"
	cp.Connection.Session.Request.Variables["v"][0] = '9'
	cp.SignIn.Audience.Secret.Env[0] = "changed"
	if it.Events.Signature.Secret.Env[0] != "E" || it.Events.KeepHeaders[0] != "X" || it.Events.Handlers["orders/created"] != "fn" ||
		it.Connection.Swap.Form["k"].Secret.Env[0] != "K" || it.Connection.Renew.Form["r"].Literal != "x" ||
		it.Connection.Renew.FinalStatus[0] != 400 || it.Connection.Key.Env[0] != "K" || it.Connection.Budget.Style != "body" ||
		string(it.Connection.Session.Request.Variables["v"]) != "1" || it.SignIn.Audience.Secret.Env[0] != "A" {
		t.Errorf("a change to the clone reached the original: %+v", it)
	}
}

func TestCloningEverySourceAndErasureSharesNothing(t *testing.T) {
	src := Source{
		Model: "M", Integration: "a", ID: "id", Columns: SourceColumns{ID: "c"}, Map: map[string]string{"x": "y"},
		FirstCopy: fullListing(),
		Changes: &Changes{
			Style: ChangesUpdatedSince, Cursor: "u", Items: "i", Page: PageSpec{Style: PageLinkHeader},
			Request: RequestSpec{Variables: map[string]json.RawMessage{"v": json.RawMessage(`1`)}},
			Shape:   &ShapeSpec{Map: map[string]string{"a": "b"}},
		},
	}
	cp := CloneSources(map[string]Source{"orders": src})["orders"]
	cp.FirstCopy.Request.Body[2] = 'X'
	cp.FirstCopy.Request.Variables["first"][0] = '9'
	cp.FirstCopy.Shape.Map["a"] = "changed"
	cp.Changes.Request.Variables["v"][0] = '9'
	cp.Changes.Shape.Map["a"] = "changed"
	if string(src.FirstCopy.Request.Body) != `{"a":1}` || string(src.FirstCopy.Request.Variables["first"]) != "10" ||
		src.FirstCopy.Shape.Map["a"] != "b" || string(src.Changes.Request.Variables["v"]) != "1" || src.Changes.Shape.Map["a"] != "b" {
		t.Errorf("a change to the clone reached the original: %+v", src)
	}

	erasure := map[string]Erasure{"orders": {Personal: []string{"name"}}}
	ecp := CloneErasures(erasure)
	ecp["orders"].Personal[0] = "changed"
	if erasure["orders"].Personal[0] != "name" {
		t.Error("a change to the erasure clone reached the original")
	}
}
