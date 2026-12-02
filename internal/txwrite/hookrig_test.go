package txwrite

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/supatype/server/internal/modelhooks"
)

// hookCall is one call a hook server received.
type hookCall struct {
	Event string
	Body  string
}

// hookRig is a Runner over a hook server that answers through a function, recording what it was asked.
type hookRig struct {
	runner *modelhooks.Runner
	mu     sync.Mutex
	calls  []hookCall
}

// newHookRig serves answer for every hook call of the tables in hooks and validators.
func newHookRig(t *testing.T, hooks map[string]modelhooks.TableHooksView, validators map[string]modelhooks.TableValidatorsView,
	after *modelhooks.AfterRows, answer func(w http.ResponseWriter, event string, body []byte)) *hookRig {
	t.Helper()
	g := &hookRig{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		event := r.Header.Get("X-Supatype-Hook")
		g.mu.Lock()
		g.calls = append(g.calls, hookCall{Event: event, Body: string(raw)})
		g.mu.Unlock()
		if answer != nil {
			answer(w, event, raw)
		}
	}))
	t.Cleanup(srv.Close)
	g.runner = modelhooks.NewRunner(modelhooks.Options{
		Dispatcher: modelhooks.NewDispatcher(nil, ""),
		Hooks:      func(*http.Request) map[string]modelhooks.TableHooksView { return hooks },
		Validators: func(*http.Request) map[string]modelhooks.TableValidatorsView { return validators },
		ResolveURL: func(*http.Request, string) (string, error) { return srv.URL, nil },
		Claims: func(*http.Request) *modelhooks.Claims {
			return &modelhooks.Claims{Sub: "user-1", Role: "authenticated"}
		},
		RequestID: func(*http.Request) string { return "req-1" },
		AfterRows: after,
	})
	return g
}

func (g *hookRig) count(event string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.Event == event {
			n++
		}
	}
	return n
}

func (g *hookRig) bodies(event string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range g.calls {
		if c.Event == event {
			out = append(out, c.Body)
		}
	}
	return out
}

// beforeOn is the hook map for a table with a before hook.
func beforeOn(table string, timeoutMs int) map[string]modelhooks.TableHooksView {
	return map[string]modelhooks.TableHooksView{
		table: {modelhooks.EventBeforeChange: {Function: "check", TimeoutMs: timeoutMs}},
	}
}

func afterOn(table string) map[string]modelhooks.TableHooksView {
	return map[string]modelhooks.TableHooksView{
		table: {modelhooks.EventAfterChange: {Function: "react"}},
	}
}

// postsTable is a table description for tests that never reach a database.
func postsTable() Table {
	return Table{
		Name: "posts", Key: []string{"id"}, UpsertKey: "slug",
		Columns:   map[string]string{"id": "uuid", "slug": "text", "title": "text"},
		Returning: []string{"id", "slug", "title"},
	}
}

func postRows(titles ...string) []Row {
	rows := make([]Row, len(titles))
	for i, title := range titles {
		slug := `"s` + string(rune('a'+i)) + `"`
		rows[i] = Row{Index: i, Key: "s" + string(rune('a'+i)), rawKey: "s" + string(rune('a'+i)),
			Fields: map[string]json.RawMessage{"slug": json.RawMessage(slug), "title": json.RawMessage(`"` + title + `"`)}}
	}
	return rows
}

func httptestRequest() *http.Request { return httptest.NewRequest(http.MethodPost, "/t", nil) }
