package spec

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const sampleIntegration = `{
  "name": "acme",
  "tenantPattern": "^[a-z0-9-]+\\.example\\.com$",
  "signIn": {
    "verify": {"alg": "HS256", "secret": {"env": ["ACME_SECRET", "ACME_SECRET_OLD"]}},
    "issuer": "https://*.example.com/admin",
    "audience": {"env": ["ACME_CLIENT_ID"]},
    "tenant": "dest|host",
    "subject": ["sub"],
    "claims": {"app_metadata.role": "role"},
    "leewaySeconds": 30,
    "sessionLifetimeSeconds": 86400
  },
  "events": {
    "signature": {"style": "hmac-base64", "header": "X-Sig", "secret": {"env": ["ACME_SECRET"]}},
    "id": {"header": "X-Id"},
    "topic": {"header": "X-Topic"},
    "tenant": {"header": "X-Tenant", "unsigned": true},
    "keepHeaders": [],
    "maxBytes": 5242880
  },
  "connection": {
    "obtain": "token-exchange",
    "keyUrl": "https://{tenant}/oauth/token",
    "exchange": {"form": {"client_id": "abc", "client_secret": {"env": ["ACME_SECRET"]}, "token": "{subjectToken}"}},
    "response": {"key": "access_token", "expiresIn": "expires_in", "renewal": "", "renewalExpiresIn": "", "scopes": "scope"},
    "baseUrl": "https://{tenant}/api",
    "apply": {"header": "Authorization", "format": "Bearer {key}"}
  },
  "erasure": {
    "people/erase": {"eraseSubject": "customer.id", "tenant": {"body": "account.id"}},
    "install/removed": {"removeConnection": true, "tenant": {"body": "account.id"}}
  }
}`

func mustIntegration(t *testing.T, raw string) Integration {
	t.Helper()
	var it Integration
	if err := json.Unmarshal([]byte(raw), &it); err != nil {
		t.Fatalf("integration failed to parse: %v", err)
	}
	return it
}

func TestAnIntegrationParsesFromCompiledJSON(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	if it.Name != "acme" || it.SignIn == nil || it.Events == nil || it.Connection == nil {
		t.Fatalf("parsed = %+v", it)
	}
	if got := it.SignIn.Verify.Secret.Env; len(got) != 2 || got[1] != "ACME_SECRET_OLD" {
		t.Errorf("verify secret = %v", got)
	}
	if it.SignIn.Audience.Secret == nil || it.SignIn.Audience.Secret.Env[0] != "ACME_CLIENT_ID" {
		t.Errorf("audience = %+v", it.SignIn.Audience)
	}
	form := it.Connection.Exchange.Form
	if form["client_id"].Literal != "abc" || form["client_secret"].Secret == nil {
		t.Errorf("exchange form = %+v", form)
	}
	if !it.Events.Tenant.Unsigned || it.Events.Tenant.Header != "X-Tenant" {
		t.Errorf("tenant locator = %+v", it.Events.Tenant)
	}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("a valid integration was refused: %v", err)
	}
}

func TestAValueRoundTripsAndRefusesOtherShapes(t *testing.T) {
	for _, raw := range []string{`"plain"`, `{"env":["NAME"]}`} {
		var v Value
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		out, err := json.Marshal(v)
		if err != nil || string(out) != raw {
			t.Errorf("%s round-tripped to %s, %v", raw, out, err)
		}
	}
	for _, raw := range []string{`7`, `{"env":[]}`, `{"other":1}`, `["x"]`} {
		var v Value
		if err := json.Unmarshal([]byte(raw), &v); err == nil {
			t.Errorf("%s was accepted as a value", raw)
		}
	}
}

func TestValidateNamesWhatIsWrong(t *testing.T) {
	cases := map[string]func(*Integration){
		`name "Bad Name" does not match`: func(it *Integration) { it.Name = "Bad Name" },
		"no tenantPattern":               func(it *Integration) { it.TenantPattern = "" },
		"unknown placeholder":            func(it *Integration) { it.Connection.BaseURL = "https://{account}/api" },
		"HS256 needs a secret":           func(it *Integration) { it.SignIn.Verify.Secret = nil },
		"unknown style":                  func(it *Integration) { it.Events.Signature.Style = "rot13" },
		"exactly one of header":          func(it *Integration) { it.Events.ID = Locator{Header: "a", Body: "b"} },
		"outside 0..":                    func(it *Integration) { it.Events.MaxBytes = MaxBytesCeiling + 1 },
		"not allowed":                    func(it *Integration) { it.Events.Signature.Secret = SecretRef{Env: []string{"lower"}} },
		"sets 2 operations":              func(it *Integration) { it.Erasure["x"] = ErasureRule{EraseTenant: true, RemoveConnection: true} },
		"unknown obtain":                 func(it *Integration) { it.Connection.Obtain = "magic" },
		"tenantPattern:":                 func(it *Integration) { it.TenantPattern = "(" },
		`integration "acme": events.tenant is read from header`: func(it *Integration) {
			it.Events.Tenant = &Locator{Header: "X-Tenant"}
		},
	}
	for want, mutate := range cases {
		it := mustIntegration(t, sampleIntegration)
		mutate(&it)
		err := it.Validate("acme")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestATenantFromTheBodyOrAFlaggedHeaderValidates(t *testing.T) {
	for name, loc := range map[string]*Locator{
		"body path":      {Body: "account.domain"},
		"flagged header": {Header: "X-Tenant", Unsigned: true},
		"none":           nil,
	} {
		it := mustIntegration(t, sampleIntegration)
		it.Events.Tenant = loc
		if err := it.Validate("acme"); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}
}

func TestAnUnbuiltStyleStillValidates(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	it.Events.Signature.Style = "timestamp-hmac-hex"
	it.Connection.Budget = &Budget{Style: "back-off"}
	if err := it.Validate("acme"); err != nil {
		t.Errorf("a style named in the types but not built was refused: %v", err)
	}
}

func TestFromManifestLeavesOutOnlyWhatIsBroken(t *testing.T) {
	good := mustIntegration(t, sampleIntegration)
	bad := good
	bad.Name = "bad"
	bad.Events = &Events{Signature: Signature{Style: "nope"}}
	src := Source{Model: "Customer", Integration: "acme", ID: "id", Columns: SourceColumns{ID: "ext_id"}, Map: map[string]string{"name": "name"}}
	orphan := src
	orphan.Integration = "bad"
	missing := src
	missing.Integration = "ghost"

	set, errs := FromManifest(
		map[string]Integration{"acme": good, "bad": bad},
		map[string]Source{"customers": src, "orphans": orphan, "ghosts": missing},
		map[string]Erasure{"customers": {Personal: []string{"name"}}},
	)
	if _, ok := set.Integration("acme"); !ok {
		t.Error("the valid integration was left out")
	}
	if _, ok := set.Integration("bad"); ok {
		t.Error("the broken integration was kept")
	}
	if len(set.Sources) != 1 || set.SourcesFor("acme")["customers"].Model != "Customer" {
		t.Errorf("sources = %+v", set.Sources)
	}
	if len(errs) != 3 {
		t.Fatalf("got %d errors, want 3: %v", len(errs), errs)
	}
	var e *Error
	if !errors.As(errs[0], &e) || e.Kind != "integration" || e.Name != "bad" {
		t.Errorf("first error = %v", errs[0])
	}
	if len(set.Erasure["customers"].Personal) != 1 {
		t.Errorf("erasure = %+v", set.Erasure)
	}
}

func TestSourceValidateRefusesAnIncompleteSource(t *testing.T) {
	ok := Source{Model: "M", Integration: "a", ID: "id", Columns: SourceColumns{ID: "c"}, Map: map[string]string{"x": "y"}}
	if err := ok.Validate("t"); err != nil {
		t.Fatalf("complete source refused: %v", err)
	}
	two := ok
	two.Version = &Version{Path: "a", Header: "b"}
	noMap := ok
	noMap.Map = nil
	for name, s := range map[string]Source{"two version places": two, "no map": noMap, "no model": {}} {
		if err := s.Validate("t"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestCloneSharesNothingWithTheOriginal(t *testing.T) {
	it := mustIntegration(t, sampleIntegration)
	cp := it.Clone()
	cp.SignIn.Verify.Secret.Env[0] = "CHANGED"
	cp.SignIn.Subject[0] = "changed"
	cp.SignIn.Claims["app_metadata.role"] = "changed"
	cp.Events.Tenant.Header = "changed"
	cp.Connection.Exchange.Form["client_id"] = Value{Literal: "changed"}
	cp.Connection.Exchange.Form["client_secret"].Secret.Env[0] = "CHANGED"
	cp.Erasure["people/erase"] = ErasureRule{EraseTenant: true}
	if it.SignIn.Verify.Secret.Env[0] != "ACME_SECRET" || it.SignIn.Subject[0] != "sub" ||
		it.SignIn.Claims["app_metadata.role"] != "role" || it.Events.Tenant.Header != "X-Tenant" ||
		it.Connection.Exchange.Form["client_id"].Literal != "abc" ||
		it.Connection.Exchange.Form["client_secret"].Secret.Env[0] != "ACME_SECRET" ||
		it.Erasure["people/erase"].EraseSubject != "customer.id" {
		t.Errorf("a change to the clone reached the original: %+v", it)
	}
}

func TestCloneOfASourceSharesNothing(t *testing.T) {
	src := Source{
		Model: "M", Integration: "a", ID: "id", Columns: SourceColumns{ID: "c"},
		Save: []string{"s"}, Remove: []string{"r"}, Map: map[string]string{"x": "y"},
		Version:  &Version{Path: "v"},
		Children: []Child{{Table: "kids", Map: map[string]string{"a": "b"}}},
		Refetch:  &Refetch{Request: RequestSpec{Variables: map[string]json.RawMessage{"k": json.RawMessage(`"v"`)}}, Shape: &ShapeSpec{Map: map[string]string{"a": "b"}}},
	}
	cp := src.Clone()
	cp.Save[0], cp.Remove[0], cp.Map["x"] = "z", "z", "z"
	cp.Version.Path = "z"
	cp.Children[0].Map["a"] = "z"
	cp.Refetch.Request.Variables["k"][1] = 'z'
	cp.Refetch.Shape.Map["a"] = "z"
	if src.Save[0] != "s" || src.Remove[0] != "r" || src.Map["x"] != "y" || src.Version.Path != "v" ||
		src.Children[0].Map["a"] != "b" || string(src.Refetch.Request.Variables["k"]) != `"v"` ||
		src.Refetch.Shape.Map["a"] != "b" {
		t.Errorf("a change to the clone reached the original: %+v", src)
	}
}

type fakeSecrets map[string]string

func (f fakeSecrets) Lookup(name string) (string, bool) {
	v, ok := f[name]
	return v, ok && v != ""
}

func TestSecretValuesCurrentFirstAndMissingCurrentFails(t *testing.T) {
	ref := SecretRef{Env: []string{"CUR", "PREV"}}
	got, err := ref.Values(fakeSecrets{"CUR": "new", "PREV": "old"})
	if err != nil || len(got) != 2 || got[0] != "new" || got[1] != "old" {
		t.Errorf("both = %v, %v", got, err)
	}
	got, err = ref.Values(fakeSecrets{"CUR": "new"})
	if err != nil || len(got) != 1 {
		t.Errorf("previous unset = %v, %v", got, err)
	}
	if _, err = ref.Values(fakeSecrets{"PREV": "old"}); !errors.Is(err, ErrSecretMissing) {
		t.Errorf("current unset = %v, want ErrSecretMissing", err)
	}
	if _, err = (SecretRef{Env: []string{"bad name"}}).Values(fakeSecrets{}); !errors.Is(err, ErrBadSecretName) {
		t.Errorf("bad name = %v, want ErrBadSecretName", err)
	}
}

func TestEnvSecretsReadsOnlyThePrefixedVariable(t *testing.T) {
	t.Setenv("SUPATYPE_INTEGRATION_ACME_KEY", "from-prefixed")
	t.Setenv("ACME_KEY", "from-bare")
	t.Setenv("SUPATYPE_JWT_SECRET", "must-not-be-reachable")
	got, err := (SecretRef{Env: []string{"ACME_KEY"}}).Values(EnvSecrets())
	if err != nil || got[0] != "from-prefixed" {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := (SecretRef{Env: []string{"JWT_SECRET"}}).Values(EnvSecrets()); !errors.Is(err, ErrSecretMissing) {
		t.Errorf("a name outside the prefix was readable: %v", err)
	}
}

func TestExpandFillsKnownPlaceholdersOnly(t *testing.T) {
	got, err := Expand("https://{tenant}/items/{id}?c={cursor}", map[string]string{"tenant": "a.example.com", "id": "7", "cursor": "x"})
	if err != nil || got != "https://a.example.com/items/7?c=x" {
		t.Errorf("got %q, %v", got, err)
	}
	got, err = Expand("k={key}&r={renewalKey}", map[string]string{"key": "access", "renewalKey": "renewal"})
	if err != nil || got != "k=access&r=renewal" {
		t.Errorf("key and renewalKey must be separate placeholders: got %q, %v", got, err)
	}
	if _, err = Expand("{renewalKey}", map[string]string{"key": "access"}); err == nil {
		t.Error("renewalKey was filled from key")
	}
	if _, err = Expand("{account}", map[string]string{"account": "x"}); err == nil {
		t.Error("an unknown placeholder was expanded")
	}
	if _, err = Expand("{tenant}", nil); err == nil {
		t.Error("a placeholder with no value was expanded")
	}
	if got, err = Expand(`{"a":1}`, nil); err != nil || got != `{"a":1}` {
		t.Errorf("braces that are not placeholders changed: %q, %v", got, err)
	}
}

func TestGetReadsPathsIndexesAndFilters(t *testing.T) {
	var doc any
	raw := `{"dest":"https://Account.Example.com/admin","items":[{"id":"a"},{"id":"b"}],"n":4}`
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	cases := map[string]any{
		"items.1.id":       "b",
		"dest|host":        "Account.Example.com",
		"dest|lower":       "https://account.example.com/admin",
		"n":                float64(4),
		"items.0":          map[string]any{"id": "a"},
		"items.0.id|lower": "a",
	}
	for path, want := range cases {
		got, ok := Get(doc, path)
		if !ok || !equalJSON(got, want) {
			t.Errorf("Get(%q) = %v, %v; want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"missing", "items.9", "items.x", "n|host", "dest|nope", "items.0.id.more"} {
		if got, ok := Get(doc, path); ok {
			t.Errorf("Get(%q) = %v, want no value", path, got)
		}
	}
	if got, ok := Get(doc, ""); !ok || got == nil {
		t.Error("an empty path should return the document")
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestTheCSVFilterSplitsCommaSeparatedStrings(t *testing.T) {
	doc := map[string]any{
		"tags":  "sale, new ,, featured ",
		"empty": "  ",
		"none":  nil,
	}
	if got, ok := Get(doc, "tags|csv"); !ok || !equalJSON(got, []any{"sale", "new", "featured"}) {
		t.Errorf("tags|csv = %v, %v", got, ok)
	}
	if got, ok := Get(doc, "empty|csv"); !ok || !equalJSON(got, []any{}) {
		t.Errorf("empty|csv = %v, %v", got, ok)
	}
	for _, path := range []string{"none|csv", "missing|csv"} {
		if got, ok := Get(doc, path); ok {
			t.Errorf("Get(%q) = %v, want no value", path, got)
		}
	}
}

func TestTheTailFilterReadsThePartAfterTheLastSlash(t *testing.T) {
	doc := map[string]any{
		"gid":    "gid://acme/Account/1234",
		"plain":  "1234",
		"slash":  "gid://acme/Account/",
		"empty":  "",
		"number": float64(4),
	}
	cases := map[string]any{
		"gid|tail":   "1234",
		"plain|tail": "1234",
	}
	for path, want := range cases {
		if got, ok := Get(doc, path); !ok || got != want {
			t.Errorf("Get(%q) = %v, %v; want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"slash|tail", "empty|tail", "number|tail", "missing|tail"} {
		if got, ok := Get(doc, path); ok {
			t.Errorf("Get(%q) = %v, want no value (an empty tail names nothing)", path, got)
		}
	}
}
