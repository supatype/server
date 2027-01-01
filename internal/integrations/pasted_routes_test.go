package integrations

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/proxy"
)

// setupHooks answers a setup hook: it gives each key its own signing secret.
type setupHooks struct{ err error }

func (h setupHooks) Call(_ context.Context, function string, payload []byte) (eventsync.HookAnswer, error) {
	if h.err != nil {
		return eventsync.HookAnswer{}, h.err
	}
	var req struct {
		Action, Key, EventsURL string
		NonProduction          bool
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return eventsync.HookAnswer{}, err
	}
	if function == "acme-catch-up" {
		return eventsync.HookAnswer{Rows: []byte(`{"cursor":"end","done":true}`)}, nil
	}
	if req.NonProduction {
		return eventsync.HookAnswer{}, &eventsync.HookRefusal{Message: "not on a preview"}
	}
	return eventsync.HookAnswer{Rows: []byte(`{"eventSecret":"signs-` + req.Key + `","details":{"sentTo":"` + req.EventsURL + `"}}`)}, nil
}

func pastedManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{Integrations: map[string]spec.Integration{"acme": {
		Name: "acme",
		Events: &spec.Events{
			Signature: spec.Signature{Style: "hmac-base64", Header: "X-Sig", Secret: spec.SecretRef{Env: []string{"ACME_EVENTS"}}},
			ID:        spec.Locator{Body: "id"}, Topic: spec.Locator{Body: "type"},
		},
		Connection: &spec.Connection{
			Obtain: spec.ObtainPasted, Setup: "acme-setup", BaseURL: "https://api.example.test",
			CatchUp: &spec.CatchUp{Handler: "acme-catch-up", EverySeconds: 86400},
		},
	}}}
}

func testCipher(t *testing.T) *connections.Cipher {
	t.Helper()
	key := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	c, err := connections.NewCipher("k1", key, map[string]string{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pastedService(t *testing.T, dsn string) *Service {
	t.Helper()
	m := pastedManifest()
	s := newTestService(t, Deps{
		DSN: dsn, Cipher: testCipher(t), Manifest: func() *proxy.RouteManifest { return m }, LongHooks: setupHooks{},
		PublicURL: "https://shop.example.com/", Actor: func(*http.Request) string { return "user-7" },
	})
	if !s.prepare(context.Background()) {
		_, reason := s.State()
		t.Fatal(reason)
	}
	t.Cleanup(func() { s.store.Close() })
	return s
}

func send(s *Service, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, value := range header {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

var asService = map[string]string{"Authorization": "Bearer " + testKey}

const connectionPath = "/integrations/v1/connections/acme"

// event sends a delivery signed with secret and returns the status it got.
func event(s *Service, id, secret string) int {
	body := `{"id":"` + id + `","type":"thing.made"}`
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return send(s, http.MethodPost, "/events/v1/acme", body, map[string]string{"X-Sig": base64.StdEncoding.EncodeToString(mac.Sum(nil))}).Code
}

// everything is the text of every row of the integrations schema's tables that could hold a secret.
func everything(t *testing.T, dsn string) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var all string
	if err := conn.QueryRow(ctx, `select coalesce((select string_agg(c::text, ' ') from integrations.connections c), '')
		|| coalesce((select string_agg(s::text, ' ') from integrations.sync_state s), '')`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	return all
}

func TestAPastedKeyWorksFromConnectingToDisconnectingOnARealDatabase(t *testing.T) {
	dsn := scratchDSN(t, true)
	s := pastedService(t, dsn)
	if rec := send(s, http.MethodPut, connectionPath, `{"key":"first"}`, asService); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"sentTo":"https://shop.example.com/events/v1/acme"`) {
		t.Fatalf("connect = %d %s", rec.Code, rec.Body)
	}
	if dump := everything(t, dsn); strings.Contains(dump, "first") || !strings.Contains(dump, "user-7") {
		t.Errorf("dump = %s", dump)
	}
	if got := [...]int{event(s, "1", "signs-first"), event(s, "2", "forged")}; got != [...]int{200, 401} {
		t.Errorf("events = %v", got)
	}

	s.syncTick(context.Background())
	var status struct {
		CatchUp struct{ CompletedAt *time.Time }
	}
	rec := send(s, http.MethodGet, connectionPath, "", asService)
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || status.CatchUp.CompletedAt == nil {
		t.Errorf("after the first catch-up = %s, %v", rec.Body, err)
	}

	if rec := send(s, http.MethodPut, connectionPath, `{"key":"second"}`, asService); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "completedAt") {
		t.Errorf("replace = %d %s", rec.Code, rec.Body)
	}
	if got := [...]int{event(s, "3", "signs-second"), event(s, "4", "signs-first"), event(s, "5", "forged")}; got != [...]int{200, 401, 401} {
		t.Errorf("events after replacing = %v", got)
	}
	if rec := send(s, http.MethodPost, connectionPath+"/key", "{}", asService); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"key":"second"`) {
		t.Errorf("hand-out = %d %s", rec.Code, rec.Body)
	}
	if rec := send(s, http.MethodGet, "/integrations/v1/connections", "", asService); !strings.Contains(rec.Body.String(), `{"connections":[{"integration":"acme","connected":true`) {
		t.Errorf("list = %d %s", rec.Code, rec.Body)
	}
	if rec := send(s, http.MethodPost, connectionPath+"/catch-up", "", asService); rec.Code != http.StatusOK {
		t.Errorf("check now = %d %s", rec.Code, rec.Body)
	}

	if rec := send(s, http.MethodDelete, connectionPath, "", asService); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"connected":false`) {
		t.Errorf("disconnect = %d %s", rec.Code, rec.Body)
	}
	if rec := send(s, http.MethodPost, connectionPath+"/key", "{}", asService); rec.Code != http.StatusGone {
		t.Errorf("hand-out after disconnecting = %d %s", rec.Code, rec.Body)
	}
	if code := event(s, "6", "signs-second"); code != http.StatusServiceUnavailable {
		t.Errorf("an event after disconnecting = %d", code)
	}
}

func TestPastedRoutesAnswer503UntilEverythingIsThere(t *testing.T) {
	s := newTestService(t, Deps{Manifest: pastedManifest})
	for _, state := range []Availability{Unavailable, Ready} {
		s.setState(state, "")
		if code, body, _ := call(t, s, http.MethodGet, connectionPath, true); code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" {
			t.Errorf("state %d = %d %+v", state, code, body)
		}
	}
	if s.deps.Actor(nil) != "" {
		t.Error("a service with no actor setting names one")
	}
	if secret, ok, err := s.heldEventSecret(context.Background(), "acme"); secret != "" || ok || err != nil {
		t.Errorf("held secret before ready = %q %v %v", secret, ok, err)
	}
}

func TestASetupHookSaysNoOrDoesNotAnswer(t *testing.T) {
	s := newTestService(t, Deps{})
	ctx := context.Background()
	if _, err := s.callSetup(ctx, "h", nil); !errors.Is(err, connections.ErrSetupUnavailable) {
		t.Errorf("no runner: %v", err)
	}
	s.deps.LongHooks = setupHooks{err: fmt.Errorf("wrapped: %w", &eventsync.HookRefusal{Status: 422, Message: "no"})}
	var no *connections.SetupRefusal
	if _, err := s.callSetup(ctx, "h", nil); !errors.As(err, &no) || no.Message != "no" {
		t.Errorf("refusal: %v", err)
	}
	s.deps.LongHooks = setupHooks{err: errors.New("timeout")}
	if _, err := s.callSetup(ctx, "h", nil); !errors.Is(err, connections.ErrSetupUnavailable) {
		t.Errorf("no answer: %v", err)
	}
}

func TestOnlyAPublicHTTPSAddressCanReceiveEvents(t *testing.T) {
	for base, want := range map[string]bool{
		"https://shop.example.com": true, "https://shop.example.com/": true, "https://8.8.8.8": true,
		"http://shop.example.com": false, "https://localhost:54321": false, "https://kong": false, "": false,
		"https://app.localhost": false, "https://Mac.local.": false, "https://10.0.0.4": false, "https://127.0.0.1": false,
		"https://[::1]": false, "https://[fd00::1]": false, "https://192.168.1.2": false, "https://100.64.0.1:x": false,
		"https://100.64.0.1": false, "https://203.0.113.9": false,
	} {
		s := newTestService(t, Deps{PublicURL: base})
		address, got := s.eventsURL("acme")
		if got != want || !strings.HasSuffix(address, "/events/v1/acme") || strings.Contains(address, "//events") {
			t.Errorf("%q = %q, %v", base, address, got)
		}
	}
}

// A setup hook hears that it runs on a staging or preview deployment, so it can turn a live key away.
func TestASetupHookIsToldOfANonProductionDeployment(t *testing.T) {
	s := pastedService(t, scratchDSN(t, true))
	s.deps.NonProduction = true
	rec := send(s, http.MethodPut, connectionPath, `{"key":"first"}`, asService)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "not on a preview") {
		t.Errorf("connect = %d %s", rec.Code, rec.Body)
	}
}
