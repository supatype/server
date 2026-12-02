package modelhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// runnerRig is a Runner over a hook server that answers by event, counting what it was asked.
type runnerRig struct {
	runner *Runner
	mu     sync.Mutex
	calls  map[string]int
	bodies map[string][]byte
}

func (g *runnerRig) count(event string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[event]
}

// newRunnerRig serves answer for every hook call. validators maps a column to its validator.
func newRunnerRig(t *testing.T, hooks map[string]TableHooksView, validators map[string]TableValidatorsView, after *AfterRows, answer http.HandlerFunc) *runnerRig {
	t.Helper()
	g := &runnerRig{calls: map[string]int{}, bodies: map[string][]byte{}}
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		event := r.Header.Get("X-Supatype-Hook")
		g.mu.Lock()
		g.calls[event]++
		g.bodies[event] = raw
		g.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		answer(w, r)
	}))
	t.Cleanup(fn.Close)
	g.runner = NewRunner(Options{
		Dispatcher: NewDispatcher(nil, ""),
		Hooks:      func(*http.Request) map[string]TableHooksView { return hooks },
		Validators: func(*http.Request) map[string]TableValidatorsView { return validators },
		ResolveURL: func(*http.Request, string) (string, error) { return fn.URL, nil },
		Claims:     func(*http.Request) *Claims { return &Claims{Sub: "user-1", Role: "authenticated"} },
		RequestID:  func(*http.Request) string { return "req-1" },
		AfterRows:  after,
	})
	return g
}

func postsReq() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/posts", nil)
}

func manyRows(n int) []byte {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"title":"t%d"}`, i+1, i+1)
	}
	return []byte("[" + strings.Join(rows, ",") + "]")
}

func TestRunnerTargetForReadsTheHookAndValidatorMaps(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), map[string]TableValidatorsView{
		"posts": {"title": {Function: "v"}},
	}, nil, func(http.ResponseWriter, *http.Request) {})
	target := g.runner.TargetFor(postsReq(), "posts", OpInsert)
	if target.Before == nil || target.BeforeEvent != EventBeforeChange || len(target.ValidatorFields) != 1 {
		t.Fatalf("target = %+v, want the before hook and one validator", target)
	}
	if other := g.runner.TargetFor(postsReq(), "comments", OpInsert); other.HasWork() {
		t.Fatalf("a table with no hooks has work: %+v", other)
	}
}

// T16, first half: a validator refusing record 37 ends the call before any before hook runs.
func TestRunnerValidatorRefusalOnRecord37CallsNoBeforeHook(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), map[string]TableValidatorsView{
		"posts": {"title": {Function: "v"}},
	}, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Supatype-Hook") == EventBeforeValidate {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"t37"`) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"no 37"}`))
			}
		}
	})
	req := postsReq()
	target := g.runner.TargetFor(req, "posts", OpInsert)
	body, refusal := g.runner.Before(req, target, manyRows(40), "", 0)
	if refusal == nil || body != nil {
		t.Fatalf("body=%q refusal=%v, want a refusal and no body", body, refusal)
	}
	if refusal.Status != http.StatusUnprocessableEntity || refusal.Field != "title" {
		t.Fatalf("refusal = %+v, want 422 on title", refusal)
	}
	if !strings.Contains(string(refusal.Body), "no 37") {
		t.Fatalf("refusal body = %s", refusal.Body)
	}
	if n := g.count(EventBeforeChange); n != 0 {
		t.Fatalf("before hook ran %d times after a validator refusal, want 0", n)
	}
	if n := g.count(EventBeforeValidate); n != 37 {
		t.Fatalf("validator ran %d times, want it to stop at record 37", n)
	}
}

// T16, second half: a before hook's refusal comes back verbatim.
func TestRunnerBeforeHookRefusalIsTheHooksOwnAnswer(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"why":"dup"}`))
	})
	req := postsReq()
	_, refusal := g.runner.Before(req, g.runner.TargetFor(req, "posts", OpInsert), manyRows(3), "", 0)
	if refusal == nil || refusal.Status != http.StatusConflict || string(refusal.Body) != `{"why":"dup"}` || refusal.Field != "" {
		t.Fatalf("refusal = %+v, want the hook's 409 and body verbatim", refusal)
	}
}

// T25: a write at the depth limit is refused before anything is called.
func TestRunnerRefusesAtTheHookDepthLimit(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(http.ResponseWriter, *http.Request) {})
	req := postsReq()
	target := g.runner.TargetFor(req, "posts", OpInsert)
	_, refusal := g.runner.Before(req, target, manyRows(1), "", MaxHookDepth)
	if refusal == nil || refusal.Status != http.StatusLoopDetected {
		t.Fatalf("refusal = %+v, want 508", refusal)
	}
	if n := g.count(EventBeforeChange); n != 0 {
		t.Fatalf("a hook ran %d times at the depth limit", n)
	}
	if _, refusal := g.runner.Before(req, target, manyRows(1), "", MaxHookDepth-1); refusal != nil {
		t.Fatalf("one below the limit was refused: %+v", refusal)
	}
}

// T10, hooks half: the Runner hands back what the hook returned untouched, a changed row count and a
// hostile column name included, so the caller that owns the SQL can refuse it. The name is not
// interpreted here.
func TestRunnerReturnsAHooksReplacementVerbatimForTheCallerToCheck(t *testing.T) {
	replacement := `[{"id":1,"x\"; drop table t; --":1}]`
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"rows":` + replacement + `}`))
	})
	req := postsReq()
	body, refusal := g.runner.Before(req, g.runner.TargetFor(req, "posts", OpInsert), manyRows(3), "", 0)
	if refusal != nil || string(body) != replacement {
		t.Fatalf("body=%s refusal=%v, want the replacement verbatim", body, refusal)
	}
}

// A proceeding hook leaves the body as it came.
func TestRunnerKeepsTheBodyWhenTheHookProceeds(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	req := postsReq()
	in := manyRows(2)
	body, refusal := g.runner.Before(req, g.runner.TargetFor(req, "posts", OpInsert), in, "", 0)
	if refusal != nil || string(body) != string(in) {
		t.Fatalf("body=%s refusal=%v", body, refusal)
	}
}

// The refusal for an unreachable hook is the very bytes the middleware writes.
func TestRunnerRefusalBytesEqualWhatTheMiddlewareWrites(t *testing.T) {
	answer := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	s := newStack(t, beforeHooks("check"), answer, nil)
	res := do(t, s, http.MethodPost, "/posts", `[{"id":1}]`)
	wire, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()

	g := newRunnerRig(t, beforeHooks("check"), nil, nil, answer)
	req := postsReq()
	_, refusal := g.runner.Before(req, g.runner.TargetFor(req, "posts", OpInsert), []byte(`[{"id":1}]`), "", 0)
	if refusal == nil || refusal.Status != res.StatusCode || string(refusal.Body) != string(wire) {
		t.Fatalf("refusal = %+v, middleware answered %d %q", refusal, res.StatusCode, wire)
	}
}

// T23, hooks half: slow hooks called four at a time under a spent deadline return promptly, each
// refused as unavailable, and the Runner holds no shared mutable state (run with -race).
func TestRunnerBeforeIsConcurrencySafeAndHonoursTheCallersDeadline(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1900 * time.Millisecond):
		case <-r.Context().Done():
		}
	})
	begin := time.Now()
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var refused atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ctx, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer stop()
			req := postsReq().WithContext(ctx)
			target := g.runner.TargetFor(req, "posts", OpUpdate)
			_, refusal := g.runner.Before(req, target, []byte(`{"title":"x"}`), "id=eq.1", 0)
			if refusal != nil && refusal.Status == http.StatusServiceUnavailable {
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := refused.Load(); got != 50 {
		t.Fatalf("%d of 50 refused as unavailable, want all", got)
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("took %v, a slow hook must not outlive the caller's deadline", elapsed)
	}
}

// The filter handed to Before is the one the hook is shown, not the request's.
func TestRunnerBeforePassesTheGivenFilterToTheHook(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(http.ResponseWriter, *http.Request) {})
	req := httptest.NewRequest(http.MethodPatch, "/posts?id=eq.9", nil)
	_, refusal := g.runner.Before(req, g.runner.TargetFor(req, "posts", OpUpdate), []byte(`{"title":"x"}`), "id=eq.1", 0)
	if refusal != nil {
		t.Fatal(refusal)
	}
	var sent payload
	g.mu.Lock()
	_ = json.Unmarshal(g.bodies[EventBeforeChange], &sent)
	g.mu.Unlock()
	if sent.Filter != "id=eq.1" {
		t.Fatalf("hook saw filter %q, want id=eq.1", sent.Filter)
	}
}

func TestRunnerAfterReadsTheWrittenRowsBackAndStripsThem(t *testing.T) {
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":7,"title":"stored","secret":"hidden"}]`))
	}))
	t.Cleanup(rest.Close)
	after := &AfterRows{
		Shapes: func(*http.Request) ShapeFunc {
			return func(string) (TableShape, bool) {
				return TableShape{PrimaryKey: []string{"id"}, RestrictedColumns: []string{"secret"}}, true
			}
		},
		Reader: NewRowReader(func(*http.Request) string { return rest.URL }, nil, "", nil),
		Marks:  NewRequestPathMarks("mark-secret"),
	}
	hooks := map[string]TableHooksView{"posts": {EventAfterChange: {Function: "after"}}}
	g := newRunnerRig(t, hooks, nil, after, func(http.ResponseWriter, *http.Request) {})
	req := postsReq()

	if _, shaped, here := after.FiresHere(req, "posts"); !shaped || !here {
		t.Fatalf("shaped=%v here=%v, want a shaped table that fires here", shaped, here)
	}
	if _, ok := after.Marks.Verify(after.Mark("posts")); !ok {
		t.Fatal("Mark did not mint a verifiable mark")
	}
	var nilRows *AfterRows
	if nilRows.Mark("posts") != "" {
		t.Fatal("a nil AfterRows must mint no mark")
	}

	target := g.runner.TargetFor(req, "posts", OpUpdate)
	g.runner.After(req, target, nil, "id=eq.7", []map[string]string{{"id": "7"}}, 0)

	g.mu.Lock()
	raw := g.bodies[EventAfterChange]
	g.mu.Unlock()
	var sent afterBody
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("after hook payload %q: %v", raw, err)
	}
	if sent.Filter == nil || *sent.Filter != "id=eq.7" || sent.User == nil || sent.User.Sub != "user-1" {
		t.Fatalf("payload = %s", raw)
	}
	if !strings.Contains(string(sent.Rows), `"stored"`) || strings.Contains(string(sent.Rows), "hidden") {
		t.Fatalf("rows = %s, want the stored row without the restricted column", sent.Rows)
	}
}

func TestRunnerAfterIsANoOpWithoutAnAfterHook(t *testing.T) {
	g := newRunnerRig(t, beforeHooks("check"), nil, nil, func(http.ResponseWriter, *http.Request) {})
	req := postsReq()
	g.runner.After(req, g.runner.TargetFor(req, "posts", OpInsert), nil, "", nil, 0)
	if n := g.count(EventAfterChange); n != 0 {
		t.Fatalf("after hook called %d times", n)
	}
}

// With no keys given, After derives them from the filter where the write pins the row.
func TestRunnerAfterDerivesKeysFromTheFilterWhenNoneAreGiven(t *testing.T) {
	var asked atomic.Value
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.URL.RawQuery)
		_, _ = w.Write([]byte(`[{"id":7,"title":"stored"}]`))
	}))
	t.Cleanup(rest.Close)
	after := &AfterRows{
		Shapes: func(*http.Request) ShapeFunc {
			return func(string) (TableShape, bool) { return TableShape{PrimaryKey: []string{"id"}}, true }
		},
		Reader: NewRowReader(func(*http.Request) string { return rest.URL }, nil, "", nil),
	}
	hooks := map[string]TableHooksView{"posts": {EventAfterChange: {Function: "after"}}}
	g := newRunnerRig(t, hooks, nil, after, func(http.ResponseWriter, *http.Request) {})
	req := postsReq()
	g.runner.After(req, g.runner.TargetFor(req, "posts", OpUpdate), []byte(`{"title":"x"}`), "id=eq.7", nil, 0)

	query, _ := asked.Load().(string)
	if !strings.Contains(query, "id=in.") || !strings.Contains(query, "7") {
		t.Fatalf("read-back query = %q, want a lookup of key 7", query)
	}
}

// A write the Runner judges for an app MCP caller tells its hooks so, as the request path does:
// both the before hook and the after hook carry X-Supatype-Via and the client.
func TestRunnerHooksAreToldTheWriteCameThroughTheMCP(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	g := newRunnerRig(t, map[string]TableHooksView{"posts": {
		EventBeforeChange: {Function: "check"}, EventAfterChange: {Function: "react"},
	}}, nil, nil, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("X-Supatype-Hook")] = r.Header.Get("X-Supatype-Via") + "/" + r.Header.Get("X-Supatype-Mcp-Client")
		mu.Unlock()
	})
	req := postsReq()
	req.Header.Set("X-Supatype-Via", "mcp")
	req.Header.Set("X-Supatype-Mcp-Client", "client-9")
	target := g.runner.TargetFor(req, "posts", OpInsert)
	if _, refusal := g.runner.Before(req, target, manyRows(1), "", 0); refusal != nil {
		t.Fatalf("refused: %+v", refusal)
	}
	g.runner.After(req, target, manyRows(1), "", nil, 0)
	mu.Lock()
	defer mu.Unlock()
	for _, event := range []string{EventBeforeChange, EventAfterChange} {
		if seen[event] != "mcp/client-9" {
			t.Errorf("%s hook saw via/client %q, want mcp/client-9", event, seen[event])
		}
	}
}
