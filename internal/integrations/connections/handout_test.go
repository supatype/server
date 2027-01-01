package connections

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const serviceKey = "service-role-key-for-handout-tests-0123456789"

func handoutSet() *spec.Set {
	return &spec.Set{Integrations: map[string]spec.Integration{
		"acme": {
			Name:          "acme",
			TenantPattern: `[a-z]+\.example\.test`,
			Connection: &spec.Connection{
				Obtain:  "token-exchange",
				BaseURL: "https://{tenant}/api/v1",
				Apply:   spec.Apply{Header: "X-Acme-Token", Format: "{key}"},
			},
		},
		"plainfmt": {
			Name:       "plainfmt",
			Connection: &spec.Connection{Obtain: "token-exchange", BaseURL: "https://api.example.test"},
		},
		"fixed": {
			Name: "fixed",
			Connection: &spec.Connection{
				Obtain: "static", Key: &spec.SecretRef{Env: []string{"FIXED_KEY"}},
				BaseURL: "https://static.example.test", Apply: spec.Apply{Header: "Authorization", Format: "Bearer {key}"},
			},
		},
		"badbase": {
			Name:       "badbase",
			Connection: &spec.Connection{Obtain: "token-exchange", BaseURL: "https://{nope}.example.test"},
		},
		"nokey": {Name: "nokey"},
	}}
}

type handoutRig struct {
	t       *testing.T
	st      *fakeStore
	manager *Manager
	handler http.Handler
	logs    *logtest.Hook
}

func newHandoutRig(t *testing.T, secrets spec.Secrets, opts ...HandoutOption) *handoutRig {
	t.Helper()
	st := newFakeStore()
	m := NewManager(st, onCipher(t), handoutSet, secrets)
	h := HandoutHandler(m, func() string { return serviceKey }, opts...)
	logger, hook := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	h.(*handout).log = logrus.NewEntry(logger)
	return &handoutRig{t: t, st: st, manager: m, handler: h, logs: hook}
}

func (r *handoutRig) save(integration, tenant string, exp *time.Time) {
	r.t.Helper()
	_, err := r.manager.Save(context.Background(), SaveRequest{
		Integration: integration, Tenant: tenant, KeyKind: "token-exchange", Key: plainKey, KeyExpiresAt: exp,
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

type handoutReply struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// post calls the route. bearer is the Authorization value, empty for none; body "" sends no body.
func (r *handoutRig) post(integration, bearer, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/integrations/v1/connections/"+integration+"/key", strings.NewReader(body))
	req.SetPathValue("integration", integration)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

func (r *handoutRig) ok(integration, body string) *httptest.ResponseRecorder {
	return r.post(integration, serviceKey, body)
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) handoutReply {
	t.Helper()
	var out handoutReply
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not the {code,message} shape: %q", rec.Body.String())
	}
	return out
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	got := errCode(t, rec)
	if rec.Code != status || got.Code != code || got.Message == "" {
		t.Errorf("answer = %d %+v, want %d %s", rec.Code, got, status, code)
	}
	if strings.Contains(rec.Body.String(), plainKey) {
		t.Errorf("an error body carries the key: %s", rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("error answer is cacheable: %q", rec.Header().Get("Cache-Control"))
	}
}

func TestHandoutRefusesAnyoneButTheServiceRole(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "account.example.test", nil)
	for name, bearer := range map[string]string{"none": "", "wrong": "not-the-key"} {
		rec := rig.post("acme", bearer, `{"tenant":"account.example.test"}`)
		wantError(t, rec, http.StatusUnauthorized, "service_role_required")
		if t.Failed() {
			t.Fatalf("caller %q got through", name)
		}
	}
}

func TestHandoutRefusesWhenNoServiceKeyIsConfigured(t *testing.T) {
	m := NewManager(newFakeStore(), onCipher(t), handoutSet, mapSecrets{})
	h := HandoutHandler(m, func() string { return "" })
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	req.SetPathValue("integration", "acme")
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("an unset service key admitted a caller: %d", rec.Code)
	}
}

func TestHandoutReturnsTheKeyForATenant(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	rig.save("acme", "account.example.test", &exp)
	rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var got struct {
		Key       string  `json:"key"`
		ExpiresAt *string `json:"expiresAt"`
		BaseURL   string  `json:"baseUrl"`
		Header    struct{ Name, Value string }
		Budget    *struct{} `json:"budget"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Key != plainKey || got.Header.Name != "X-Acme-Token" || got.Header.Value != plainKey {
		t.Errorf("key or header wrong: %+v", got)
	}
	if got.BaseURL != "https://account.example.test/api/v1" {
		t.Errorf("baseUrl = %q", got.BaseURL)
	}
	if got.ExpiresAt == nil || *got.ExpiresAt != exp.Format(time.RFC3339) {
		t.Errorf("expiresAt = %v, want %s", got.ExpiresAt, exp.Format(time.RFC3339))
	}
	if got.Budget != nil {
		t.Errorf("budget = %v, want null with no pacing reading", got.Budget)
	}
}

func TestHandoutUsesTheDefaultHeaderAndNullExpiry(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("plainfmt", "", nil)
	rec := rig.ok("plainfmt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if string(raw["expiresAt"]) != "null" || string(raw["budget"]) != "null" {
		t.Errorf("expiresAt = %s, budget = %s, want null both", raw["expiresAt"], raw["budget"])
	}
	if !strings.Contains(string(raw["header"]), `"Authorization"`) || !strings.Contains(string(raw["header"]), "Bearer "+plainKey) {
		t.Errorf("header = %s, want the default Authorization Bearer form", raw["header"])
	}
}

func TestHandoutHandsOutAStaticKeyForAnyTenant(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{"FIXED_KEY": "static_example_value"})
	rec := rig.ok("fixed", `{"tenant":"whatever"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "static_example_value") {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandoutCarriesTheBudgetReading(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	var asked [2]string
	rig := newHandoutRig(t, mapSecrets{}, WithBudget(func(integration, tenant string) (BudgetReading, bool) {
		asked = [2]string{integration, tenant}
		return BudgetReading{Remaining: 980, UpdatedAt: at}, true
	}))
	rig.save("acme", "account.example.test", nil)
	rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
	var got struct {
		Budget struct {
			Remaining float64 `json:"remaining"`
			UpdatedAt string  `json:"updatedAt"`
		} `json:"budget"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Budget.Remaining != 980 || got.Budget.UpdatedAt != "2026-12-12T09:00:00Z" {
		t.Errorf("budget = %+v", got.Budget)
	}
	if asked != [2]string{"acme", "account.example.test"} {
		t.Errorf("budget asked for %v", asked)
	}
}

func TestHandoutBudgetIsNullWhenThereIsNoReading(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{}, WithBudget(func(string, string) (BudgetReading, bool) { return BudgetReading{}, false }))
	rig.save("acme", "account.example.test", nil)
	rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
	if !strings.Contains(rec.Body.String(), `"budget":null`) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestHandoutUnknownConnectionsAre404(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "account.example.test", nil)
	cases := map[string][2]string{
		"unknown integration":    {"ghost", `{"tenant":"account.example.test"}`},
		"integration w/o block":  {"nokey", `{}`},
		"known, other tenant":    {"acme", `{"tenant":"other.example.test"}`},
		"stored kind, no tenant": {"plainfmt", `{}`},
	}
	for name, c := range cases {
		rec := rig.ok(c[0], c[1])
		if rec.Code != http.StatusNotFound || errCode(t, rec).Code != "no_connection" {
			t.Errorf("%s: %d %s, want 404 no_connection", name, rec.Code, rec.Body.String())
		}
	}
}

func TestHandoutRefusesATenantOutsideThePattern(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	for _, tenant := range []string{"evil.test", "account.example.test.evil.test", "x/../y"} {
		rec := rig.ok("acme", `{"tenant":"`+tenant+`"}`)
		wantError(t, rec, http.StatusBadRequest, "bad_tenant")
	}
}

func TestHandoutRejectsABodyThatIsNotJSON(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	wantError(t, rig.ok("acme", `not json`), http.StatusBadRequest, "invalid_request")
	big := `{"tenant":"` + strings.Repeat("a", maxHandoutBody) + `"}`
	wantError(t, rig.ok("acme", big), http.StatusBadRequest, "invalid_request")
}

func TestHandoutStateErrors(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "account.example.test", nil)
	row := rig.st.rows["acme|account.example.test"]

	row.State = store.ConnectionNeedsReauth
	wantError(t, rig.ok("acme", `{"tenant":"account.example.test"}`), http.StatusConflict, "needs_reauth")

	row.State = store.ConnectionRemoved
	wantError(t, rig.ok("acme", `{"tenant":"account.example.test"}`), http.StatusGone, "removed")
}

func TestHandoutAnswers503WhenTheWrappingKeyIsGone(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	other := map[string]string{"k2": testKey(2)}
	writer := NewManager(rig.st, mustCipher(t, "k2", other["k2"], other), handoutSet, mapSecrets{})
	if _, err := writer.Save(context.Background(), SaveRequest{Integration: "acme", Tenant: "account.example.test", KeyKind: "token-exchange", Key: plainKey}); err != nil {
		t.Fatal(err)
	}
	rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
	wantError(t, rec, http.StatusServiceUnavailable, "encryption_key_missing")
	if strings.Contains(rec.Body.String(), testKey(2)) || strings.Contains(rec.Body.String(), "k2") {
		t.Errorf("the answer names key material: %s", rec.Body.String())
	}
}

func TestHandoutAnswers503WhenAStaticSecretIsUnset(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	wantError(t, rig.ok("fixed", `{}`), http.StatusServiceUnavailable, "secret_missing")
}

func TestHandoutAnswers500WhenTheBaseURLCannotBeBuilt(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("badbase", "", nil)
	wantError(t, rig.ok("badbase", `{}`), http.StatusInternalServerError, "internal_error")
}

func TestHandoutAnswers500ForAnUnexpectedStoreError(t *testing.T) {
	boom := &errStore{err: errors.New("connection refused to " + plainKey)}
	m := NewManager(boom, onCipher(t), handoutSet, mapSecrets{})
	h := HandoutHandler(m, func() string { return serviceKey })
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"tenant":"account.example.test"}`))
	req.SetPathValue("integration", "acme")
	req.Header.Set("Authorization", "Bearer "+serviceKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantError(t, rec, http.StatusInternalServerError, "internal_error")
}

type errStore struct{ err error }

func (e *errStore) GetConnection(context.Context, string, string) (*store.Connection, error) {
	return nil, e.err
}
func (e *errStore) HasConnection(context.Context, string, string) (bool, error) { return false, e.err }
func (e *errStore) PutConnection(context.Context, store.PutConnection) (*store.Connection, error) {
	return nil, e.err
}
func (e *errStore) DueConnections(context.Context, store.DueQuery) ([]store.ConnectionRef, error) {
	return nil, e.err
}
func (e *errStore) LockConnection(context.Context, string, string, bool) (store.ConnectionLock, error) {
	return nil, e.err
}
func (e *errStore) MergeSessionValues(context.Context, string, string, map[string]any) error {
	return e.err
}
func (*errStore) RemovePasted(context.Context, *store.Connection) (bool, error) { return false, nil }
func (*errStore) SetSiteAddress(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func (e *errStore) ActiveTenantsHolding(context.Context, string, string, string) ([]string, error) {
	return nil, e.err
}

func TestHandoutRenewsAKeyAboutToExpire(t *testing.T) {
	var renewed int
	var rig *handoutRig
	rig = newHandoutRig(t, mapSecrets{}, WithRenewer(func(ctx context.Context, integration, tenant string) error {
		renewed++
		later := time.Now().Add(time.Hour)
		_, err := rig.manager.Save(ctx, SaveRequest{
			Integration: integration, Tenant: tenant, KeyKind: "token-exchange", Key: "renewed_example_value", KeyExpiresAt: &later,
		})
		return err
	}))
	soon := time.Now().Add(30 * time.Second)
	rig.save("acme", "account.example.test", &soon)
	rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "renewed_example_value") || renewed != 1 {
		t.Fatalf("renewed = %d, answer = %d %s", renewed, rec.Code, rec.Body.String())
	}
}

func TestHandoutDoesNotRenewAKeyWithTimeLeft(t *testing.T) {
	renewed := false
	rig := newHandoutRig(t, mapSecrets{}, WithRenewer(func(context.Context, string, string) error { renewed = true; return nil }))
	later := time.Now().Add(10 * time.Minute)
	rig.save("acme", "account.example.test", &later)
	if rec := rig.ok("acme", `{"tenant":"account.example.test"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if renewed {
		t.Error("renewed a key with ten minutes left")
	}
}

func TestHandoutReturnsAStoredKeyWhenNoRenewerIsWired(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	soon := time.Now().Add(5 * time.Second)
	rig.save("acme", "account.example.test", &soon)
	if rec := rig.ok("acme", `{"tenant":"account.example.test"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandoutRenewalFailures(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		code   string
	}{
		"outage":       {errors.New("upstream said " + plainKey), http.StatusServiceUnavailable, "renewal_failed"},
		"needs reauth": {ErrNeedsReauth, http.StatusConflict, "needs_reauth"},
	}
	for name, c := range cases {
		rig := newHandoutRig(t, mapSecrets{}, WithRenewer(func(context.Context, string, string) error { return c.err }))
		soon := time.Now().Add(time.Second)
		rig.save("acme", "account.example.test", &soon)
		rec := rig.ok("acme", `{"tenant":"account.example.test"}`)
		if rec.Code != c.status || errCode(t, rec).Code != c.code {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body.String(), c.status, c.code)
		}
		if strings.Contains(rec.Body.String(), plainKey) {
			t.Errorf("%s: the answer carries the cause's text: %s", name, rec.Body.String())
		}
	}
}

func TestHandoutLogsCarryIntegrationTenantAndStatusButNeverTheKey(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "account.example.test", nil)
	rig.ok("acme", `{"tenant":"account.example.test"}`)
	rig.ok("ghost", `{"tenant":"x"}`)
	rig.m500()
	entries := rig.logs.AllEntries()
	if len(entries) < 3 {
		t.Fatalf("got %d log entries, want one per request", len(entries))
	}
	for _, e := range entries {
		line := e.Message
		for k, v := range e.Data {
			line += " " + k + "=" + toText(v)
		}
		if strings.Contains(line, plainKey) || strings.Contains(line, serviceKey) {
			t.Errorf("a log line carries a key: %s", line)
		}
		for _, field := range []string{"integration", "tenant", "status"} {
			if _, ok := e.Data[field]; !ok {
				t.Errorf("log entry %q lacks field %s", e.Message, field)
			}
		}
	}
	if entries[0].Data["status"] != http.StatusOK {
		t.Errorf("first entry status = %v", entries[0].Data["status"])
	}
}

// m500 makes one request that ends in a 500 so the error log path runs.
func (r *handoutRig) m500() {
	r.save("badbase", "", nil)
	r.ok("badbase", `{}`)
}

func toText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
