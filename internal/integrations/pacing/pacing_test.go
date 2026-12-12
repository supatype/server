package pacing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
)

const keyValue = "pacing_example_key_value"

var t0 = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestWaitIsZeroWithNoReadingOrEnoughLeft(t *testing.T) {
	b := NewBudgets(func() time.Time { return t0 })
	if d := b.Wait("acme", "a", 1); d != 0 {
		t.Errorf("no reading: wait = %v", d)
	}
	b.Record("acme", "a", Reading{Remaining: 5, UpdatedAt: t0})
	if d := b.Wait("acme", "a", 5); d != 0 {
		t.Errorf("remaining equals cost: wait = %v", d)
	}
}

func TestWaitRunsToTheResetAndEndsThere(t *testing.T) {
	c := &clock{t: t0}
	b := NewBudgets(c.now)
	b.Record("acme", "a", Reading{Remaining: 0, ResetAt: t0.Add(10 * time.Second), UpdatedAt: t0})
	if d := b.Wait("acme", "a", 1); d != 10*time.Second {
		t.Errorf("wait = %v, want 10s", d)
	}
	c.add(4 * time.Second)
	if d := b.Wait("acme", "a", 1); d != 6*time.Second {
		t.Errorf("wait after 4s = %v, want 6s", d)
	}
	c.add(7 * time.Second)
	if d := b.Wait("acme", "a", 1); d != 0 {
		t.Errorf("wait after the reset = %v, want 0", d)
	}
}

func TestWaitWithNoResetUsesTheDefaultAndExpires(t *testing.T) {
	c := &clock{t: t0}
	b := NewBudgets(c.now)
	b.Record("acme", "a", Reading{Remaining: 0, UpdatedAt: t0})
	if d := b.Wait("acme", "a", 1); d != DefaultWait {
		t.Errorf("wait = %v, want %v", d, DefaultWait)
	}
	c.add(2 * DefaultWait)
	if d := b.Wait("acme", "a", 1); d != 0 {
		t.Errorf("a stale empty reading still blocks: %v", d)
	}
}

func TestWaitIsCapped(t *testing.T) {
	b := NewBudgets(func() time.Time { return t0 })
	b.Record("acme", "a", Reading{Remaining: 0, ResetAt: t0.Add(3 * time.Hour), UpdatedAt: t0})
	if d := b.Wait("acme", "a", 1); d != MaxWait {
		t.Errorf("wait = %v, want the cap %v", d, MaxWait)
	}
}

func TestBudgetsAreKeptPerTenantAndIntegration(t *testing.T) {
	b := NewBudgets(func() time.Time { return t0 })
	b.Record("acme", "a", Reading{Remaining: 0, UpdatedAt: t0})
	if d := b.Wait("acme", "b", 1); d != 0 {
		t.Errorf("tenant b waits for tenant a: %v", d)
	}
	if d := b.Wait("other", "a", 1); d != 0 {
		t.Errorf("another integration waits: %v", d)
	}
	if NewBudgets(nil).now == nil {
		t.Error("nil clock was not defaulted")
	}
}

func TestFromHeaders(t *testing.T) {
	bud := spec.Budget{Style: "headers", Remaining: "X-Left", Reset: "X-Reset"}
	h := http.Header{}
	h.Set("X-Left", " 12.5 ")
	h.Set("X-Reset", "30")
	r, ok := FromHeaders(bud, h, t0)
	if !ok || r.Remaining != 12.5 || !r.ResetAt.Equal(t0.Add(30*time.Second)) || !r.UpdatedAt.Equal(t0) {
		t.Fatalf("reading = %+v, %v", r, ok)
	}
	h.Set("X-Reset", "1900000000")
	if r, _ := FromHeaders(bud, h, t0); !r.ResetAt.Equal(time.Unix(1_900_000_000, 0)) {
		t.Errorf("unix reset = %v", r.ResetAt)
	}
	h.Set("X-Reset", "Sat, 12 Dec 2026 09:00:20 GMT")
	if r, _ := FromHeaders(bud, h, t0); !r.ResetAt.Equal(t0.Add(20 * time.Second)) {
		t.Errorf("date reset = %v", r.ResetAt)
	}
	for _, bad := range []string{"", "soon", "-5"} {
		h.Set("X-Reset", bad)
		if r, ok := FromHeaders(bud, h, t0); !ok || !r.ResetAt.IsZero() {
			t.Errorf("reset %q: %+v %v, want a reading with no reset", bad, r, ok)
		}
	}
}

func TestFromHeadersRefusesWhatItCannotRead(t *testing.T) {
	h := http.Header{}
	h.Set("X-Left", "many")
	cases := map[string]spec.Budget{
		"wrong style":     {Style: "body", Remaining: "X-Left"},
		"no header named": {Style: "headers"},
		"not a number":    {Style: "headers", Remaining: "X-Left"},
		"header absent":   {Style: "headers", Remaining: "X-Gone"},
	}
	for name, bud := range cases {
		if _, ok := FromHeaders(bud, h, t0); ok {
			t.Errorf("%s: read a reading", name)
		}
	}
	h.Set("X-Left", "NaN")
	if _, ok := FromHeaders(spec.Budget{Style: "headers", Remaining: "X-Left"}, h, t0); ok {
		t.Error("NaN accepted")
	}
}

func TestFromBody(t *testing.T) {
	var body any
	_ = json.Unmarshal([]byte(`{"cost":{"left":980,"text":"41","bad":true,"list":[7]}}`), &body)
	bud := spec.Budget{Style: "body", Path: "cost.left"}
	if r, ok := FromBody(bud, body, t0); !ok || r.Remaining != 980 || !r.ResetAt.IsZero() {
		t.Fatalf("reading = %+v %v", r, ok)
	}
	if r, ok := FromBody(spec.Budget{Style: "body", Path: "cost.text"}, body, t0); !ok || r.Remaining != 41 {
		t.Errorf("string number: %+v %v", r, ok)
	}
	if r, ok := FromBody(spec.Budget{Style: "body", Path: "cost.list.0"}, body, t0); !ok || r.Remaining != 7 {
		t.Errorf("array index: %+v %v", r, ok)
	}
	for name, b := range map[string]spec.Budget{
		"wrong style":   {Style: "headers", Path: "cost.left"},
		"no path":       {Style: "body"},
		"leads nowhere": {Style: "body", Path: "cost.none"},
		"bool":          {Style: "body", Path: "cost.bad"},
	} {
		if _, ok := FromBody(b, body, t0); ok {
			t.Errorf("%s: read a reading", name)
		}
	}
	if _, ok := FromBody(spec.Budget{Style: "body", Path: "cost.text"}, map[string]any{"cost": map[string]any{"text": "lots"}}, t0); ok {
		t.Error("a non-numeric string was read")
	}
}

// fakeKeys hands out one key and records what it was asked.
type fakeKeys struct {
	key   connections.Key
	err   error
	asked [][2]string
}

func (f *fakeKeys) Current(_ context.Context, integration, tenant string) (connections.Key, error) {
	f.asked = append(f.asked, [2]string{integration, tenant})
	return f.key, f.err
}

func setFor(base string, bud *spec.Budget, apply spec.Apply) func() *spec.Set {
	return func() *spec.Set {
		return &spec.Set{Integrations: map[string]spec.Integration{
			"acme": {Name: "acme", Connection: &spec.Connection{Obtain: "token-exchange", BaseURL: base, Apply: apply, Budget: bud}},
			"bare": {Name: "bare"},
		}}
	}
}

func get(path string) spec.RequestSpec { return spec.RequestSpec{Method: "GET", Path: path} }

func TestDoSendsTheKeyAndReadsTheAnswer(t *testing.T) {
	var gotAuth, gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotMethod = r.Header.Get("X-Acme-Token"), r.URL.Path, r.Method
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	keys := &fakeKeys{key: connections.Key{Value: keyValue}}
	c := NewClient(keys, setFor(srv.URL+"/{tenant}/", nil, spec.Apply{Header: "X-Acme-Token", Format: "{key}"}), srv.Client())
	res, err := c.Do(context.Background(), "acme", "account1", get("/items/{id}"), map[string]string{"id": "9"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 || string(res.Body) != `{"ok":true}` || res.Waited != 0 {
		t.Errorf("response = %+v", res)
	}
	if gotAuth != keyValue || gotPath != "/account1/items/9" || gotMethod != "GET" {
		t.Errorf("sent auth=%q path=%q method=%q", gotAuth, gotPath, gotMethod)
	}
	if len(keys.asked) != 1 || keys.asked[0] != [2]string{"acme", "account1"} {
		t.Errorf("key asked for %v", keys.asked)
	}
}

func TestDoUsesTheDefaultAuthorizationHeader(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer srv.Close()
	c := NewClient(&fakeKeys{key: connections.Key{Value: keyValue}}, setFor(srv.URL, nil, spec.Apply{}), nil)
	c.hc = srv.Client()
	if _, err := c.Do(context.Background(), "acme", "", get("x"), nil); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer "+keyValue {
		t.Errorf("Authorization = %q", got)
	}
}

func TestDoSendsAGraphQLBody(t *testing.T) {
	var body struct {
		Query     string                     `json:"query"`
		Variables map[string]json.RawMessage `json:"variables"`
	}
	var ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctype = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
	}))
	defer srv.Close()
	c := NewClient(&fakeKeys{}, setFor(srv.URL, nil, spec.Apply{}), srv.Client())
	req := spec.RequestSpec{Method: "post", Path: "/graphql", GraphQL: "{ items { id } }", Variables: map[string]json.RawMessage{"first": json.RawMessage("10")}}
	if _, err := c.Do(context.Background(), "acme", "", req, nil); err != nil {
		t.Fatal(err)
	}
	if body.Query != "{ items { id } }" || string(body.Variables["first"]) != "10" || ctype != "application/json" {
		t.Errorf("body = %+v, content type %q", body, ctype)
	}
}

func TestDoRefusesWhatItCannotBuild(t *testing.T) {
	c := NewClient(&fakeKeys{}, setFor("https://{tenant}.example.test", nil, spec.Apply{}), nil)
	cases := map[string]spec.RequestSpec{
		"unknown placeholder": get("/{nope}"),
		"missing variable":    get("/{id}"),
		"bad method":          {Method: "DELETE", Path: "/x"},
		"bad variables":       {Method: "POST", Path: "/x", GraphQL: "q", Variables: map[string]json.RawMessage{"a": json.RawMessage("{")}},
	}
	for name, req := range cases {
		if _, err := c.Do(context.Background(), "acme", "account1", req, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	bad := NewClient(&fakeKeys{}, setFor("https://x.example.test", nil, spec.Apply{Header: "H", Format: "{nope}"}), nil)
	if _, err := bad.Do(context.Background(), "acme", "", get("/x"), nil); err == nil {
		t.Error("a bad apply format was sent")
	}
	badBase := NewClient(&fakeKeys{}, setFor("://bad", nil, spec.Apply{}), nil)
	if _, err := badBase.Do(context.Background(), "acme", "", get("/x"), nil); err == nil {
		t.Error("an unparseable address was sent")
	}
}

func TestDoErrorsForAnIntegrationWithNoConnection(t *testing.T) {
	c := NewClient(&fakeKeys{}, setFor("https://x.example.test", nil, spec.Apply{}), nil)
	for _, name := range []string{"bare", "ghost"} {
		if _, err := c.Do(context.Background(), name, "", get("/x"), nil); !errors.Is(err, connections.ErrNotConfigured) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestDoPassesTheKeyErrorThrough(t *testing.T) {
	c := NewClient(&fakeKeys{err: connections.ErrNeedsReauth}, setFor("https://x.example.test", nil, spec.Apply{}), nil)
	if _, err := c.Do(context.Background(), "acme", "t", get("/x"), nil); !errors.Is(err, connections.ErrNeedsReauth) {
		t.Errorf("err = %v", err)
	}
}

func TestATransportErrorNamesNeitherTheKeyNorTheAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.URL
	srv.Close()
	c := NewClient(&fakeKeys{key: connections.Key{Value: keyValue}}, setFor(addr+"/{tenant}", nil, spec.Apply{}), nil)
	_, err := c.Do(context.Background(), "acme", "secret-account-name", get("/x"), nil)
	if err == nil {
		t.Fatal("no error from a closed server")
	}
	if strings.Contains(err.Error(), keyValue) || strings.Contains(err.Error(), "secret-account-name") {
		t.Errorf("error leaks: %v", err)
	}
}

func TestAnAnswerBodyThatFailsToReadIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short"))
	}))
	defer srv.Close()
	c := NewClient(&fakeKeys{}, setFor(srv.URL, nil, spec.Apply{}), srv.Client())
	if _, err := c.Do(context.Background(), "acme", "", get("/x"), nil); err == nil {
		t.Error("a truncated body was accepted")
	}
}

func TestDoLearnsAHeaderBudgetAndTheNextCallWaits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Left", "0")
		w.Header().Set("X-Reset", "1")
	}))
	defer srv.Close()
	bud := &spec.Budget{Style: "headers", Remaining: "X-Left", Reset: "X-Reset"}
	c := NewClient(&fakeKeys{}, setFor(srv.URL, bud, spec.Apply{}), srv.Client())
	if _, err := c.Do(context.Background(), "acme", "a", get("/x"), nil); err != nil {
		t.Fatal(err)
	}
	if r, ok := c.Budgets().Reading("acme", "a"); !ok || r.Remaining != 0 {
		t.Fatalf("reading = %+v %v", r, ok)
	}
	res, err := c.Do(context.Background(), "acme", "a", get("/x"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Waited <= 0 || res.Waited > time.Second {
		t.Errorf("second call waited %v, want up to the 1s reset", res.Waited)
	}
	if res2, _ := c.Do(context.Background(), "acme", "other", get("/x"), nil); res2 == nil || res2.Waited != 0 {
		t.Errorf("another tenant waited: %+v", res2)
	}
}

func TestDoLearnsABodyBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"cost":{"left":40}}`))
	}))
	defer srv.Close()
	bud := &spec.Budget{Style: "body", Path: "cost.left"}
	c := NewClient(&fakeKeys{}, setFor(srv.URL, bud, spec.Apply{}), srv.Client())
	if _, err := c.Do(context.Background(), "acme", "a", get("/x"), nil); err != nil {
		t.Fatal(err)
	}
	if r, ok := c.Budgets().Reading("acme", "a"); !ok || r.Remaining != 40 {
		t.Errorf("reading = %+v %v", r, ok)
	}
}

func TestABodyThatIsNotJSONLeavesTheBudgetAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	defer srv.Close()
	c := NewClient(&fakeKeys{}, setFor(srv.URL, &spec.Budget{Style: "body", Path: "a"}, spec.Apply{}), srv.Client())
	if _, err := c.Do(context.Background(), "acme", "a", get("/x"), nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Budgets().Reading("acme", "a"); ok {
		t.Error("a reading was recorded from a body that is not JSON")
	}
}

func TestBackOffIsNotAvailableAndIsSaidOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	c := NewClient(&fakeKeys{}, setFor(srv.URL, &spec.Budget{Style: "back-off"}, spec.Apply{}), srv.Client())
	logger, hook := logtest.NewNullLogger()
	c.log = logrus.NewEntry(logger)
	for range 3 {
		if _, err := c.Do(context.Background(), "acme", "a", get("/x"), nil); err != nil {
			t.Fatal(err)
		}
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Message != "integration acme: back-off is not available in this server" {
		t.Errorf("log = %v", entries)
	}
	if _, ok := c.Budgets().Reading("acme", "a"); ok {
		t.Error("back-off recorded a reading")
	}
}

func TestDoStopsWaitingWhenTheContextEnds(t *testing.T) {
	c := NewClient(&fakeKeys{}, setFor("https://x.example.test", nil, spec.Apply{}), nil)
	c.Budgets().Record("acme", "a", Reading{Remaining: 0, ResetAt: time.Now().Add(time.Minute), UpdatedAt: time.Now()})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Do(ctx, "acme", "a", get("/x"), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the call kept waiting after the context ended")
	}
}
