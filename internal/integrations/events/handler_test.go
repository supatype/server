package events

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

var _ Inserter = (*store.Store)(nil)

const sigHeader = "X-Event-Signature"

// testSecret is built at run time so it is not a literal credential.
var testSecret = strings.Repeat("k", 12)

type fakeStore struct {
	rows []store.NewEvent
	err  error
}

func (f *fakeStore) InsertEvent(_ context.Context, ev store.NewEvent) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	for _, r := range f.rows {
		if r.Integration == ev.Integration && r.EventID == ev.EventID {
			return false, nil
		}
	}
	f.rows = append(f.rows, ev)
	return true, nil
}

type fakeSecrets map[string]string

func (f fakeSecrets) Lookup(name string) (string, bool) {
	v, ok := f[name]
	return v, ok
}

type fakeConnected struct {
	has bool
	err error
}

func (f fakeConnected) Has(context.Context, string, string) (bool, error) { return f.has, f.err }

func definition() spec.Integration {
	return spec.Integration{
		Name:          "acme",
		TenantPattern: `[a-z0-9-]+\.example\.test`,
		Events: &spec.Events{
			Signature:   spec.Signature{Style: "hmac-base64", Header: sigHeader, Secret: spec.SecretRef{Env: []string{"ACME_SECRET"}}},
			ID:          spec.Locator{Header: "X-Event-Id"},
			Topic:       spec.Locator{Header: "X-Event-Topic"},
			Tenant:      &spec.Locator{Header: "X-Event-Tenant", Unsigned: true},
			KeepHeaders: []string{"X-Event-Api-Version"},
			MaxBytes:    1024,
		},
	}
}

type rig struct {
	t     *testing.T
	it    spec.Integration
	store *fakeStore
	known fakeConnected
	held  HeldSecret
}

func newRig(t *testing.T) *rig {
	return &rig{t: t, it: definition(), store: &fakeStore{}, known: fakeConnected{has: true}}
}

func (g *rig) serve(name string, body string, mutate func(*http.Request)) (int, map[string]any) {
	g.t.Helper()
	set := &spec.Set{Integrations: map[string]spec.Integration{g.it.Name: g.it}}
	secrets := fakeSecrets{"ACME_SECRET": testSecret}
	h := Handler(func() *spec.Set { return set }, func() Inserter { return g.store }, secrets, g.known, WithHeldSecret(g.held))
	mux := http.NewServeMux()
	mux.Handle("POST /events/v1/{integration}", h)
	req := httptest.NewRequest(http.MethodPost, "/events/v1/"+name, strings.NewReader(body))
	req.Header.Set(sigHeader, sign(testSecret, body))
	req.Header.Set("X-Event-Id", "evt-1")
	req.Header.Set("X-Event-Topic", "things/update")
	req.Header.Set("X-Event-Tenant", "account-one.example.test")
	req.Header.Set("X-Event-Api-Version", "2026-10")
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		g.t.Fatalf("answer is not a JSON object: %q", rec.Body.String())
	}
	return rec.Code, out
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

const goodBody = `{"id": 42, "title": "x"}`

func TestAGoodSignatureStoresThePendingRowWithItsParts(t *testing.T) {
	g := newRig(t)
	code, out := g.serve("acme", goodBody, nil)
	if code != 200 || out["received"] != true || out["duplicate"] != false {
		t.Fatalf("answer = %d %v", code, out)
	}
	if len(g.store.rows) != 1 {
		t.Fatalf("stored %d rows, want 1", len(g.store.rows))
	}
	row := g.store.rows[0]
	if row.EventID != "evt-1" || row.Topic != "things/update" || row.Tenant != "account-one.example.test" {
		t.Errorf("row = %+v", row)
	}
	if string(row.Body) != goodBody {
		t.Errorf("body was not stored as received: %q", row.Body)
	}
	if row.Headers["x-event-api-version"] != "2026-10" || row.Headers["x-event-id"] != "evt-1" {
		t.Errorf("headers = %v", row.Headers)
	}
	if _, kept := row.Headers[strings.ToLower(sigHeader)]; kept {
		t.Error("the signature header was stored")
	}
}

func TestABadOrMissingSignatureIs401AndStoresNothing(t *testing.T) {
	cases := map[string]func(*http.Request){
		"wrong":     func(r *http.Request) { r.Header.Set(sigHeader, sign("another-secret", goodBody)) },
		"missing":   func(r *http.Request) { r.Header.Del(sigHeader) },
		"not-b64":   func(r *http.Request) { r.Header.Set(sigHeader, "!!!") },
		"different": func(r *http.Request) { r.Header.Set(sigHeader, sign(testSecret, goodBody+" ")) },
	}
	for name, mutate := range cases {
		g := newRig(t)
		code, out := g.serve("acme", goodBody, mutate)
		if code != 401 || out["code"] != "invalid_signature" || len(g.store.rows) != 0 {
			t.Errorf("%s: %d %v, stored %d", name, code, out, len(g.store.rows))
		}
	}
}

func TestARepeatDeliveryIdIsStoredOnceAndAnswers200(t *testing.T) {
	g := newRig(t)
	g.serve("acme", goodBody, nil)
	code, out := g.serve("acme", goodBody, nil)
	if code != 200 || out["received"] != true || out["duplicate"] != true {
		t.Fatalf("repeat answer = %d %v", code, out)
	}
	if len(g.store.rows) != 1 {
		t.Errorf("stored %d rows, want 1", len(g.store.rows))
	}
}

func TestAnUnknownIntegrationAnswers404(t *testing.T) {
	g := newRig(t)
	if code, out := g.serve("other", goodBody, nil); code != 404 || out["code"] != "unknown_integration" {
		t.Errorf("answer = %d %v", code, out)
	}
	g.it.Events = nil
	if code, out := g.serve("acme", goodBody, nil); code != 404 || out["code"] != "unknown_integration" {
		t.Errorf("no events part: %d %v", code, out)
	}
}

func TestAnOversizedBodyIsRefusedWith413(t *testing.T) {
	g := newRig(t)
	big := `{"pad": "` + strings.Repeat("a", 2000) + `"}`
	if code, out := g.serve("acme", big, nil); code != 413 || out["code"] != "too_large" || len(g.store.rows) != 0 {
		t.Errorf("answer = %d %v, stored %d", code, out, len(g.store.rows))
	}
}

func TestABodyThatIsNotJSONAnswers415(t *testing.T) {
	g := newRig(t)
	if code, out := g.serve("acme", "not json", nil); code != 415 || out["code"] != "not_json" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestMissingPartsAreNamedAndNothingIsStored(t *testing.T) {
	cases := map[string]string{
		"X-Event-Id":     "missing_event_id",
		"X-Event-Topic":  "missing_topic",
		"X-Event-Tenant": "missing_tenant",
	}
	for header, want := range cases {
		g := newRig(t)
		code, out := g.serve("acme", goodBody, func(r *http.Request) { r.Header.Del(header) })
		if code != 400 || out["code"] != want || len(g.store.rows) != 0 {
			t.Errorf("%s: %d %v", header, code, out)
		}
	}
}

func TestATenantOutsideThePatternIsRefused(t *testing.T) {
	g := newRig(t)
	code, out := g.serve("acme", goodBody, func(r *http.Request) { r.Header.Set("X-Event-Tenant", "evil.test/x.example.test") })
	if code != 400 || out["code"] != "bad_tenant" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestAnIdAndTopicCanComeFromTheBody(t *testing.T) {
	g := newRig(t)
	g.it.Events.ID = spec.Locator{Body: "id"}
	g.it.Events.Topic = spec.Locator{Body: "kind"}
	code, _ := g.serve("acme", `{"id": 12345678901234567890, "kind": "t/c"}`, nil)
	if code != 200 || g.store.rows[0].EventID != "12345678901234567890" || g.store.rows[0].Topic != "t/c" {
		t.Errorf("answer %d rows %+v", code, g.store.rows)
	}
}

func unsigned(g *rig) {
	g.it.Events.Tenant = &spec.Locator{Header: "X-Event-Tenant", Unsigned: true}
}

func TestATenantHeaderIsNeverReadWhenTheDefinitionNamesNone(t *testing.T) {
	// A caller cannot pick a tenant: with no tenant locator, a sent tenant header is ignored.
	g := newRig(t)
	g.it.Events.Tenant = nil
	g.known = fakeConnected{has: true}
	code, _ := g.serve("acme", goodBody, nil)
	if code != 200 || len(g.store.rows) != 1 || g.store.rows[0].Tenant != "" {
		t.Errorf("answer %d rows %+v", code, g.store.rows)
	}
}

func TestTheConnectionIsNotAskedForATenantFromTheSignedBody(t *testing.T) {
	g := newRig(t)
	g.it.Events.Tenant = &spec.Locator{Body: "account"}
	g.known = fakeConnected{err: errors.New("must not be called")}
	code, _ := g.serve("acme", `{"account": "account-one.example.test"}`, nil)
	if code != 200 || len(g.store.rows) != 1 || g.store.rows[0].Tenant != "account-one.example.test" {
		t.Errorf("answer %d rows %+v", code, g.store.rows)
	}
}

func TestAHeaderTenantAlwaysNeedsAConnectionEvenWithoutTheFlag(t *testing.T) {
	// Validation refuses such a definition at load; the handler must not rely on that.
	g := newRig(t)
	g.it.Events.Tenant = &spec.Locator{Header: "X-Event-Tenant"}
	g.known = fakeConnected{has: false}
	if code, out := g.serve("acme", goodBody, nil); code != 400 || out["code"] != "unknown_tenant" || len(g.store.rows) != 0 {
		t.Errorf("answer = %d %v", code, out)
	}
	g.known = fakeConnected{has: true}
	if code, _ := g.serve("acme", goodBody, nil); code != 200 {
		t.Errorf("with a connection: %d", code)
	}
}

func TestAnUnsignedTenantWithNoConnectionIsRefused(t *testing.T) {
	g := newRig(t)
	unsigned(g)
	g.known = fakeConnected{has: false}
	if code, out := g.serve("acme", goodBody, nil); code != 400 || out["code"] != "unknown_tenant" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestAnUnsignedTenantIsAcceptedWithTheFlagAndAConnection(t *testing.T) {
	g := newRig(t)
	unsigned(g)
	g.known = fakeConnected{has: true}
	if code, out := g.serve("acme", goodBody, nil); code != 200 || out["duplicate"] != false || len(g.store.rows) != 1 {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestTheStubConnectionStoreRefusesEveryUnsignedTenant(t *testing.T) {
	g := newRig(t)
	unsigned(g)
	h := Handler(func() *spec.Set { return &spec.Set{Integrations: map[string]spec.Integration{"acme": g.it}} },
		func() Inserter { return g.store }, fakeSecrets{"ACME_SECRET": testSecret}, nil)
	mux := http.NewServeMux()
	mux.Handle("POST /events/v1/{integration}", h)
	req := httptest.NewRequest(http.MethodPost, "/events/v1/acme", strings.NewReader(goodBody))
	req.Header.Set(sigHeader, sign(testSecret, goodBody))
	req.Header.Set("X-Event-Id", "e")
	req.Header.Set("X-Event-Topic", "t")
	req.Header.Set("X-Event-Tenant", "account-one.example.test")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Errorf("answer = %d, want 400 unknown_tenant", rec.Code)
	}
}

func TestAConnectionCheckFailureAnswers503SoThePlatformRetries(t *testing.T) {
	g := newRig(t)
	unsigned(g)
	g.known = fakeConnected{err: errors.New("db down")}
	if code, out := g.serve("acme", goodBody, nil); code != 503 || out["code"] != "integrations_unavailable" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestAStoreFailureAnswers503SoThePlatformRetries(t *testing.T) {
	g := newRig(t)
	g.store.err = errors.New("db down")
	if code, out := g.serve("acme", goodBody, nil); code != 503 || out["code"] != "integrations_unavailable" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestAMissingSecretAnswers503(t *testing.T) {
	g := newRig(t)
	set := &spec.Set{Integrations: map[string]spec.Integration{"acme": g.it}}
	h := Handler(func() *spec.Set { return set }, func() Inserter { return g.store }, fakeSecrets{}, nil)
	mux := http.NewServeMux()
	mux.Handle("POST /events/v1/{integration}", h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/events/v1/acme", strings.NewReader(goodBody)))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "secret_missing") {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}

func TestThePreviousSecretStillVerifiesDuringARotation(t *testing.T) {
	g := newRig(t)
	g.it.Events.Signature.Secret = spec.SecretRef{Env: []string{"NEW_SECRET", "ACME_SECRET"}}
	set := &spec.Set{Integrations: map[string]spec.Integration{"acme": g.it}}
	h := Handler(func() *spec.Set { return set }, func() Inserter { return g.store },
		fakeSecrets{"NEW_SECRET": "fresh", "ACME_SECRET": testSecret}, fakeConnected{has: true})
	mux := http.NewServeMux()
	mux.Handle("POST /events/v1/{integration}", h)
	req := httptest.NewRequest(http.MethodPost, "/events/v1/acme", strings.NewReader(goodBody))
	req.Header.Set(sigHeader, sign(testSecret, goodBody))
	req.Header.Set("X-Event-Id", "e")
	req.Header.Set("X-Event-Topic", "t")
	req.Header.Set("X-Event-Tenant", "account-one.example.test")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAnUnknownStyleAnswers404(t *testing.T) {
	g := newRig(t)
	g.it.Events.Signature.Style = "rot13"
	if code, out := g.serve("acme", goodBody, nil); code != 404 || out["code"] != "unknown_integration" {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestASecretHeldWithTheConnectionIsTheOnlyOneThatOpensTheDoor(t *testing.T) {
	const held = "held-with-the-connection"
	signedWith := func(secret string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(sigHeader, sign(secret, goodBody)) }
	}
	for name, tc := range map[string]struct {
		held   HeldSecret
		secret string
		want   int
	}{
		"held":                    {func(context.Context, string) (string, bool, error) { return held, true, nil }, held, 200},
		"held, setting left over": {func(context.Context, string) (string, bool, error) { return held, true, nil }, testSecret, 401},
		"none held, setting used": {func(context.Context, string) (string, bool, error) { return "", false, nil }, testSecret, 200},
		"held but cannot be read": {func(context.Context, string) (string, bool, error) { return "", false, errors.New("locked") }, testSecret, 503},
		"none held, forged":       {func(context.Context, string) (string, bool, error) { return "", false, nil }, held, 401},
	} {
		g := newRig(t)
		g.held = tc.held
		if code, out := g.serve("acme", goodBody, signedWith(tc.secret)); code != tc.want || len(g.store.rows) != map[bool]int{true: 1}[tc.want == 200] {
			t.Errorf("%s = %d %v, stored %d", name, code, out, len(g.store.rows))
		}
	}
}
