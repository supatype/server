package connections

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const pastedKeyText, pastedKeyTwo, signingSecret = "rk_example_0001", "rk_example_0002", "whsec_example_01"

// RemovePasted clears the row when it still holds the key it was read with.
func (f *fakeStore) RemovePasted(_ context.Context, was *store.Connection) (bool, error) {
	if err := f.fail("remove-pasted"); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	row := f.rows[was.Integration+"|"+was.Tenant]
	if row == nil || row.KeySealed == nil || *row.KeySealed != *was.KeySealed {
		return false, nil
	}
	f.rows[was.Integration+"|"+was.Tenant] = &store.Connection{ID: row.ID, Integration: row.Integration, State: store.ConnectionRemoved}
	return true, nil
}

type fakeCatchUps struct {
	state *store.CatchUpState
	asked int
	err   error
}

func (f *fakeCatchUps) CatchUp(context.Context, string, string) (*store.CatchUpState, error) {
	return f.state, f.err
}
func (f *fakeCatchUps) CatchUpNow(context.Context, string, string) error { f.asked++; return f.err }

// pastedRig is the routes over an in-memory table and a setup hook that records what it was sent.
type pastedRig struct {
	t        *testing.T
	st       *fakeStore
	catchUps *fakeCatchUps
	sent     []setupRequest
	// answer is what the hook says to each request.
	answer    func(setupRequest) (string, error)
	address   string
	reachable bool
	mux       *http.ServeMux
	m         *Manager
}

func pastedSet() *spec.Set {
	env := spec.SecretRef{Env: []string{"ACME_EVENTS"}}
	return &spec.Set{Integrations: map[string]spec.Integration{
		"acme": {
			Name:       "acme",
			Events:     &spec.Events{Signature: spec.Signature{Secret: env}, Handlers: map[string]string{"paid": "f", "late": "f"}},
			Connection: &spec.Connection{Obtain: spec.ObtainPasted, Setup: "acme-setup", BaseURL: "https://api.example.test", Display: json.RawMessage(`{"title":"Acme"}`)},
		},
		"other": {Name: "other", Connection: &spec.Connection{Obtain: "token-exchange"}},
	}}
}

func newPastedRig(t *testing.T, c *Cipher, secrets mapSecrets) *pastedRig {
	g := &pastedRig{t: t, st: newFakeStore(), catchUps: &fakeCatchUps{}, address: "https://shop.example.com/events/v1/acme", reachable: true}
	g.answer = func(req setupRequest) (string, error) {
		return `{"eventSecret":"` + signingSecret + `","details":{"mode":"test","last4":"0001"},"state":{"address":"we_1"}}`, nil
	}
	g.m = NewManager(g.st, c, pastedSet, secrets)
	setup := func(_ context.Context, hook string, payload []byte) (json.RawMessage, error) {
		if hook != "acme-setup" {
			t.Errorf("hook = %q", hook)
		}
		var req setupRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			t.Fatal(err)
		}
		g.sent = append(g.sent, req)
		body, err := g.answer(req)
		return json.RawMessage(body), err
	}
	routes := &PastedRoutes{
		Keys: NewPastedKeys(g.m, setup), CatchUps: g.catchUps,
		ServiceKey: func() string { return serviceKey },
		EventsURL:  func(string) (string, bool) { return g.address, g.reachable },
		Actor:      func(r *http.Request) string { return r.Header.Get("X-Actor") },
	}
	g.mux = http.NewServeMux()
	g.mux.Handle("/integrations/v1/connections/{integration}", routes)
	g.mux.HandleFunc("POST /integrations/v1/connections/{integration}/catch-up", routes.CatchUp)
	g.mux.HandleFunc("PUT /integrations/v1/connections/{integration}/site-address", routes.SetSiteAddress)
	g.mux.HandleFunc("GET /integrations/v1/connections/{$}", routes.List)
	return g
}

func (g *pastedRig) call(method, path, body string) (int, map[string]any, string) {
	g.t.Helper()
	req := httptest.NewRequest(method, "/integrations/v1/connections/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+serviceKey)
	req.Header.Set("X-Actor", "user-7")
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		g.t.Fatalf("%s %s answered %q", method, path, rec.Body.String())
	}
	return rec.Code, out, rec.Body.String()
}

func (g *pastedRig) connect(key string) (int, map[string]any, string) {
	g.t.Helper()
	return g.call(http.MethodPut, "acme", `{"key":"`+key+`"}`)
}

func TestConnectingAKeyStoresItSealedAndShowsEverythingButTheKey(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.catchUps.state = &store.CatchUpState{Status: store.SyncDue, NextAt: time.Unix(0, 0), LastError: strp("it was busy")}
	code, body, raw := g.connect("  " + pastedKeyText + "\\n")
	if code != http.StatusOK || body["connected"] != true || body["connectedBy"] != "user-7" || body["eventSecret"] != "connection" {
		t.Fatalf("answer = %d %s", code, raw)
	}
	if details, _ := body["details"].(map[string]any); details["last4"] != "0001" {
		t.Errorf("details = %v", body["details"])
	}
	if run, _ := body["catchUp"].(map[string]any); run["lastError"] != "it was busy" {
		t.Errorf("catchUp = %v", body["catchUp"])
	}
	want := setupRequest{Action: "connect", Integration: "acme", Key: pastedKeyText, EventsURL: g.address}
	if len(g.sent) != 1 || g.sent[0].Action != want.Action || g.sent[0].Key != want.Key || g.sent[0].EventsURL != want.EventsURL {
		t.Errorf("hook was sent %+v", g.sent)
	}
	if !slices.Equal(g.sent[0].Events, []string{"late", "paid"}) {
		t.Errorf("events = %v", g.sent[0].Events)
	}
	row := g.st.rows["acme|"]
	if strings.Contains(*row.KeySealed, pastedKeyText) || strings.Contains(*row.EventSecretSealed, signingSecret) {
		t.Error("a secret was stored plain")
	}
	if key, err := g.m.Current(context.Background(), "acme", ""); err != nil || key.Value != pastedKeyText {
		t.Errorf("the key read back for a function = %q, %v", key.Value, err)
	}
	_, _, again := g.call(http.MethodGet, "acme", "")
	for _, text := range []string{raw, again} {
		if strings.Contains(text, pastedKeyText) || strings.Contains(text, signingSecret) {
			t.Errorf("a secret was shown: %s", text)
		}
	}
}

func TestEverySecretOfARowIsBoundToItsRowAndItsPurpose(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	row := g.st.rows["acme|"]
	if _, err := g.m.cipher.Open("another-row", PurposeKey, *row.KeySealed); err == nil {
		t.Error("the key opened on another row")
	}
	row.EventSecretSealed = row.KeySealed
	if _, _, err := g.m.EventSecret(context.Background(), "acme"); err == nil {
		t.Error("the key opened as the event secret")
	}
}

func TestTheEventSecretComesFromTheConnectionOrNotAtAll(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	ctx := context.Background()
	if _, ok, err := g.m.EventSecret(ctx, "acme"); ok || err != nil {
		t.Errorf("before connecting: %v %v", ok, err)
	}
	g.connect(pastedKeyText)
	if got, ok, err := g.m.EventSecret(ctx, "acme"); got != signingSecret || !ok || err != nil {
		t.Errorf("connected: %q %v %v", got, ok, err)
	}
	if _, ok, err := g.m.EventSecret(ctx, "other"); ok || err != nil {
		t.Errorf("an integration with no pasted key: %v %v", ok, err)
	}
	g.call(http.MethodDelete, "acme", "")
	if _, ok, err := g.m.EventSecret(ctx, "acme"); ok || err != nil {
		t.Errorf("disconnected: %v %v", ok, err)
	}
}

func TestOnlyTheServiceRoleReachesAPastedConnection(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	for _, tc := range [][2]string{{"GET", "acme"}, {"PUT", "acme"}, {"DELETE", "acme"}, {"POST", "acme/catch-up"}, {"PUT", "acme/site-address"}, {"GET", ""}} {
		req := httptest.NewRequest(tc[0], "/integrations/v1/connections/"+tc[1], strings.NewReader(`{"key":"k"}`))
		rec := httptest.NewRecorder()
		g.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the key = %d", tc[0], tc[1], rec.Code)
		}
	}
	if len(g.sent) != 0 || len(g.st.rows) != 0 {
		t.Error("a refused caller changed something")
	}
}

func TestReplacingAKeyUndoesTheOldOneOnlyAfterTheNewOneIsKept(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	g.answer = func(req setupRequest) (string, error) {
		if req.Action == "disconnect" {
			if key, _ := g.m.Current(context.Background(), "acme", ""); key.Value != pastedKeyTwo {
				t.Errorf("the old key was undone while %q was in use", key.Value)
			}
		}
		return `{"state":{"address":"we_2"}}`, nil
	}
	code, body, _ := g.connect(pastedKeyTwo)
	if code != http.StatusOK || body["leftover"] != nil {
		t.Fatalf("answer = %d %v", code, body)
	}
	last := g.sent[len(g.sent)-1]
	if len(g.sent) != 3 || last.Action != "disconnect" || last.Key != pastedKeyText || string(last.State) != `{"address":"we_1"}` {
		t.Errorf("sent = %+v", g.sent)
	}
	if body["eventSecret"] != "none" {
		t.Errorf("the old event secret outlived its key: %v", body["eventSecret"])
	}
}

func TestARefusedReplacementLeavesTheOldKeyWorking(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	g.answer = func(req setupRequest) (string, error) {
		return "", &SetupRefusal{Message: "The key " + req.Key + " cannot read orders."}
	}
	code, body, raw := g.connect(pastedKeyTwo)
	if code != http.StatusUnprocessableEntity || body["message"] != "The key *** cannot read orders." {
		t.Errorf("answer = %d %s", code, raw)
	}
	if key, err := g.m.Current(context.Background(), "acme", ""); err != nil || key.Value != pastedKeyText {
		t.Errorf("key in use = %q, %v", key.Value, err)
	}
}

func TestAKeyThatCannotBeStoredHasItsSetupUndone(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.st.failNth("put", 1)
	code, _, _ := g.connect(pastedKeyText)
	if code != http.StatusInternalServerError {
		t.Errorf("answer = %d", code)
	}
	if len(g.sent) != 2 || g.sent[1].Action != "disconnect" || g.sent[1].Key != pastedKeyText || string(g.sent[1].State) != `{"address":"we_1"}` {
		t.Errorf("sent = %+v", g.sent)
	}
}

func TestNothingIsSentAnywhereWhileEncryptionIsOff(t *testing.T) {
	off := mustCipher(t, "", "", nil)
	g := newPastedRig(t, off, nil)
	code, body, _ := g.connect(pastedKeyText)
	if code != http.StatusConflict || body["code"] != "encryption_off" || len(g.sent) != 0 {
		t.Errorf("answer = %d %v, sent %d", code, body, len(g.sent))
	}
	if _, status, _ := g.call(http.MethodGet, "acme", ""); status["encryptionOn"] != false {
		t.Errorf("status = %v", status)
	}
}

func TestAnAnswerThatWouldStoreASecretPlainIsRefusedAndUndone(t *testing.T) {
	for name, answer := range map[string]string{
		"key in details":    `{"details":{"k":"` + pastedKeyText + `"},"state":{"address":"we_1"}}`,
		"secret in state":   `{"eventSecret":"` + signingSecret + `","state":{"s":"` + signingSecret + `"}}`,
		"details not a map": `{"details":"yes"}`,
	} {
		g := newPastedRig(t, onCipher(t), nil)
		g.answer = func(setupRequest) (string, error) { return answer, nil }
		if code, _, raw := g.connect(pastedKeyText); code != http.StatusInternalServerError || strings.Contains(raw, pastedKeyText) {
			t.Errorf("%s: answer = %d %s", name, code, raw)
		}
		if len(g.sent) != 2 || g.sent[1].Action != "disconnect" || len(g.st.rows) != 0 {
			t.Errorf("%s: sent %+v, rows %d", name, g.sent, len(g.st.rows))
		}
	}
	g := newPastedRig(t, onCipher(t), nil)
	g.answer = func(setupRequest) (string, error) { return `nonsense`, nil }
	if code, _, _ := g.connect(pastedKeyText); code != http.StatusInternalServerError || len(g.st.rows) != 0 {
		t.Errorf("unreadable answer = %d", code)
	}
}

func TestDisconnectingDeletesTheKeyEvenWhenTheServiceWillNotHelp(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	g.answer = func(setupRequest) (string, error) { return "", ErrSetupUnavailable }
	code, body, _ := g.call(http.MethodDelete, "acme", "")
	if code != http.StatusOK || body["connected"] != false || body["leftover"] != true {
		t.Errorf("answer = %d %v", code, body)
	}
	if last := g.sent[len(g.sent)-1]; last.Action != "disconnect" || last.Key != pastedKeyText {
		t.Errorf("sent = %+v", last)
	}
	if code, body, _ = g.call(http.MethodDelete, "acme", ""); code != http.StatusConflict || body["code"] != "no_connection" {
		t.Errorf("a second disconnect = %d %v", code, body)
	}
}

func TestAKeyReplacedWhileItWasBeingDisconnectedStays(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	was := *g.st.rows["acme|"]
	g.connect(pastedKeyTwo)
	if removed, err := g.st.RemovePasted(context.Background(), &was); removed || err != nil {
		t.Errorf("removed = %v, %v", removed, err)
	}
}

func TestAStoreThatFailsIsNeverReportedAsDone(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	g.st.failNth("remove-pasted", 1)
	if code, _, _ := g.call(http.MethodDelete, "acme", ""); code != http.StatusInternalServerError {
		t.Errorf("disconnect = %d", code)
	}
	g.catchUps.err = errors.New("disk")
	for _, tc := range [][2]string{{"GET", "acme"}, {"POST", "acme/catch-up"}} {
		if code, _, raw := g.call(tc[0], tc[1], ""); code != http.StatusInternalServerError || strings.Contains(raw, "disk") {
			t.Errorf("%s %s = %d %s", tc[0], tc[1], code, raw)
		}
	}
	g.st.failNth("get", 1)
	if code, _, _ := g.call(http.MethodGet, "acme", ""); code != http.StatusInternalServerError {
		t.Errorf("status = %d", code)
	}
	g.st.failNth("get", 2)
	g.st.inj.counts["get"] = 1
	if code, _, _ := g.call(http.MethodDelete, "acme", ""); code != http.StatusInternalServerError {
		t.Errorf("disconnect with an unreadable row = %d", code)
	}
}

func TestAnOldKeyThatCannotBeOpenedIsReportedAsLeftOver(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	g.connect(pastedKeyText)
	broken, err := g.m.cipher.Seal("another-row", PurposeKey, []byte(pastedKeyText))
	if err != nil {
		t.Fatal(err)
	}
	g.st.rows["acme|"].KeySealed = &broken
	if code, body, _ := g.connect(pastedKeyTwo); code != http.StatusOK || body["leftover"] != true {
		t.Errorf("answer = %d %v", code, body)
	}
}

func TestWhatIsPastedHasToLookLikeAKey(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	for body, want := range map[string]string{
		`{`:                               "invalid_request",
		`{"key":"a","extra":1}`:           "invalid_request",
		`{}`:                              "bad_key",
		`{"key":"two words"}`:             "bad_key",
		`{"key":"k\u00e9y"}`:              "bad_key",
		`{"key":"a","eventSecret":"b c"}`: "bad_key",
		`{"key":"` + strings.Repeat("k", maxPastedKey+1) + `"}`: "bad_key",
	} {
		if code, answer, _ := g.call(http.MethodPut, "acme", body); code != http.StatusBadRequest || answer["code"] != want {
			t.Errorf("%.40s = %d %v", body, code, answer)
		}
	}
	if len(g.sent) != 0 {
		t.Error("a malformed key reached the hook")
	}
}

func TestOnlyAnIntegrationThatTakesAKeyHasTheseRoutes(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	for _, name := range []string{"other", "nope"} {
		if code, body, _ := g.call(http.MethodGet, name, ""); code != http.StatusNotFound || body["code"] != "integration_not_found" {
			t.Errorf("%s = %d %v", name, code, body)
		}
	}
}

func TestALaptopsAddressIsNeverGivenToTheService(t *testing.T) {
	g := newPastedRig(t, onCipher(t), mapSecrets{"ACME_EVENTS": "from-settings"})
	g.address, g.reachable = "http://localhost:54321/events/v1/acme", false
	g.answer = func(req setupRequest) (string, error) {
		out, _ := json.Marshal(setupAnswer{EventSecret: req.EventSecret})
		return string(out), nil
	}
	if _, body, _ := g.call(http.MethodGet, "acme", ""); body["eventSecret"] != "setting" || body["eventsReachable"] != false {
		t.Errorf("before = %v", body)
	}
	_, body, _ := g.call(http.MethodPut, "acme", `{"key":"`+pastedKeyText+`","eventSecret":"`+signingSecret+`"}`)
	if g.sent[0].EventsURL != "" || g.sent[0].EventSecret != signingSecret || body["eventSecret"] != "connection" {
		t.Errorf("sent %+v, answer %v", g.sent[0], body)
	}
}

func TestASilentRefusalAndAnUnansweredSetupAreSaidPlainly(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	for name, tc := range map[string]struct {
		err     error
		status  int
		message string
	}{
		"silent":     {&SetupRefusal{}, http.StatusUnprocessableEntity, "This key was not accepted."},
		"long":       {&SetupRefusal{Message: strings.Repeat("x", 2000)}, http.StatusUnprocessableEntity, strings.Repeat("x", maxShownMessage)},
		"unanswered": {ErrSetupUnavailable, http.StatusServiceUnavailable, "The project's functions did not answer, so the key was not saved. Try again."},
	} {
		g.answer = func(setupRequest) (string, error) { return "", tc.err }
		if code, body, _ := g.connect(pastedKeyText); code != tc.status || body["message"] != tc.message {
			t.Errorf("%s = %d %v", name, code, body)
		}
	}
}

func TestTheListNamesOnlyWhatTakesAPastedKey(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	code, body, raw := g.call(http.MethodGet, "", "")
	list, _ := body["connections"].([]any)
	if code != http.StatusOK || len(list) != 1 || !strings.Contains(raw, `"display":{"title":"Acme"}`) {
		t.Errorf("answer = %d %s", code, raw)
	}
	g.st.failNth("get", 1)
	if code, _, _ := g.call(http.MethodGet, "", ""); code != http.StatusInternalServerError {
		t.Errorf("with an unreadable row = %d", code)
	}
}

func TestCheckNowBringsTheCatchUpForward(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	if code, _, _ := g.call(http.MethodPost, "acme/catch-up", ""); code != http.StatusOK || g.catchUps.asked != 1 {
		t.Errorf("answer = %d, asked %d", code, g.catchUps.asked)
	}
}

func strp(s string) *string { return &s }
