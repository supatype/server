package studioauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studiobootstrap"
)

// These pin the refusals and pass-throughs of the write guard that the main cases do not reach.

func TestAPathWithMoreThanOneTableSegmentIsNotAProtectedWrite(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/todo/extra", nil)
	if kind, table := classifyWrite(req, "/rest/v1/todo/extra"); kind != writeNone || table != "" {
		t.Fatalf("got %v %q, want no protected write", kind, table)
	}
}

func TestReadBodyOutcomes(t *testing.T) {
	cases := []struct {
		name string
		body io.ReadCloser
		want int
		ok   bool
	}{
		{"no body", nil, http.StatusOK, true},
		{"an explicitly empty body", http.NoBody, http.StatusOK, true},
		{"a body that cannot be read", failingBody{}, http.StatusBadRequest, false},
		{"a body over the limit", io.NopCloser(strings.NewReader(strings.Repeat("a", writeGuardBodyLimit+1))), http.StatusRequestEntityTooLarge, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			g := writeGuard{w: rec, req: &http.Request{Body: tc.body}}
			_, ok := g.readBody()
			if ok != tc.ok || rec.Code != tc.want {
				t.Fatalf("ok = %v, status = %d; want %v, %d", ok, rec.Code, tc.ok, tc.want)
			}
		})
	}
}

func TestAKindWithNoRuleIsPassedThroughUnchanged(t *testing.T) {
	g := writeGuard{w: httptest.NewRecorder(), req: httptest.NewRequest(http.MethodGet, "/", nil)}
	out, ok := g.rewrite(writeNone, "todo", []byte(`{"a":1}`))
	if !ok || string(out) != `{"a":1}` {
		t.Fatalf("got %s, %v", out, ok)
	}
}

func TestRewriteCreateRefusesWhatIsNotRows(t *testing.T) {
	for _, body := range []string{`[1]`, `[{"a":1},null]`, `[`, `null`, `"text"`} {
		if _, err := rewriteCreate([]byte(body), todoProtection, guardCaller); !errors.Is(err, errNotRows) {
			t.Errorf("%s: err = %v, want errNotRows", body, err)
		}
	}
	out, err := rewriteCreate([]byte("  \n"), todoProtection, guardCaller)
	if err != nil || string(out) != "  \n" {
		t.Errorf("a blank body: got %q, %v; want it back unchanged", out, err)
	}
}

func TestStudioRPCCreateIsRefusedOrPassedAsTheBodyDemands(t *testing.T) {
	cases := []struct {
		name, body string
		wantCode   int
		forwarded  bool
	}{
		{"a body that is not an object", `[]`, http.StatusBadRequest, false},
		{"a null body", `null`, http.StatusBadRequest, false},
		{"data that is not rows", `{"model_table":"todo","data":"text"}`, http.StatusBadRequest, false},
		{"an unprotected table", `{"model_table":"other","data":{"created_by":"x"}}`, http.StatusOK, true},
		{"no data to guard", `{"model_table":"todo"}`, http.StatusOK, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &guardUpstream{}
			rec := guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/rpc/create_record", tc.body)
			if rec.Code != tc.wantCode || (len(up.writes()) == 1) != tc.forwarded {
				t.Fatalf("got %d with %d writes, want %d forwarded=%v", rec.Code, len(up.writes()), tc.wantCode, tc.forwarded)
			}
			if tc.forwarded && up.writes()[0].body != tc.body {
				t.Errorf("forwarded %q, want %q as sent", up.writes()[0].body, tc.body)
			}
		})
	}
}

// keylessConfig protects a column but names no key, so a draft of the table has nothing to be
// matched to a stored record by.
func keylessConfig() Config {
	cfg := membershipConfig("editor")
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return map[string]studiobootstrap.TableProtection{"owned": {Owners: []string{"created_by"}}}, true
	}
	return cfg
}

func TestStudioDraftRPCRefusalsAndPassThroughs(t *testing.T) {
	cases := []struct {
		name, body string
		cfg        Config
		wantCode   int
		forwarded  bool
	}{
		{"a body that is not an object", `[]`, guardConfig("editor"), http.StatusBadRequest, false},
		{"an unprotected table", `{"model_table":"other","record_id":"1","data":{"created_by":"x"}}`, guardConfig("editor"), http.StatusOK, true},
		{"no data", `{"model_table":"todo","record_id":"1"}`, guardConfig("editor"), http.StatusOK, true},
		{"a protected table with no key", `{"model_table":"owned","record_id":"1","data":{"title":"x"}}`, keylessConfig(), http.StatusBadRequest, false},
		{"data that touches no protected column", `{"model_table":"todo","record_id":"1","data":{"title":"x"}}`, guardConfig("editor"), http.StatusOK, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &guardUpstream{}
			rec := guardSendConfig(t, up, tc.cfg, "", http.MethodPost, "/rest/v1/rpc/create_draft", tc.body, func(*http.Request) {})
			if rec.Code != tc.wantCode || (len(up.writes()) == 1) != tc.forwarded {
				t.Fatalf("got %d with %d writes, want %d forwarded=%v", rec.Code, len(up.writes()), tc.wantCode, tc.forwarded)
			}
			if tc.forwarded && len(up.calls) != 1 {
				t.Errorf("calls %v: nothing needed reading from the stored record", up.calls)
			}
		})
	}
}

func TestStudioDraftWithANumericRecordIDReadsThatRecord(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"u1"}]`}
	body := `{"model_table":"todo","record_id":7,"data":{"created_by":"u1"}}`
	if rec := guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/rpc/create_draft", body); rec.Code != http.StatusOK {
		t.Fatalf("got %d", rec.Code)
	}
	if q, _ := url.ParseQuery(up.calls[0].query); q.Get("id") != "eq.7" {
		t.Errorf("read query %v, want the numeric key as text", q)
	}
}

// secondReadFails answers the guard's first read of the stored rows and fails the second, which
// is the one that checks a draft's target exists.
type secondReadFails struct {
	*guardUpstream
	reads int
}

func (s *secondReadFails) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.reads++
		if s.reads == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	s.guardUpstream.ServeHTTP(w, r)
}

func TestStudioDraftIsRefusedWhenItsTargetCannotBeChecked(t *testing.T) {
	up := &secondReadFails{guardUpstream: &guardUpstream{rows: `[{"created_by":"u1"}]`}}
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/rpc/create_draft",
		strings.NewReader(`{"model_table":"todo","record_id":"7","data":{"created_by":"u1"}}`))
	req.Header.Set("Authorization", "Bearer "+bearer(t, jwt.MapClaims{"sub": guardCaller, "role": "authenticated"}))
	rec := httptest.NewRecorder()
	ProxyHandler(up, guardConfig("editor")).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || len(up.writes()) != 0 {
		t.Fatalf("got %d with writes %v, want 503 and nothing forwarded", rec.Code, up.writes())
	}
}

func TestStudioUpdateRefusesABodyThatIsNotAnObject(t *testing.T) {
	for _, body := range []string{`[1]`, `null`, `"text"`} {
		up := &guardUpstream{}
		rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=eq.1", body)
		if rec.Code != http.StatusBadRequest || len(up.calls) != 0 {
			t.Errorf("%s: got %d, calls %v", body, rec.Code, up.calls)
		}
	}
}

func TestStudioUpdateIsRefusedWithoutAServiceRoleKey(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"u1"}]`}
	cfg := guardConfig("editor")
	cfg.ServiceRoleKey = "  "
	rec := guardSendConfig(t, up, cfg, "", http.MethodPatch, "/rest/v1/todo?id=eq.1", `{"created_by":"u1"}`, func(*http.Request) {})
	if rec.Code != http.StatusServiceUnavailable || len(up.calls) != 0 {
		t.Fatalf("got %d, calls %v; want 503 and nothing sent", rec.Code, up.calls)
	}
}

func TestQuotedColumnsQuoteOnlyWhatPostgRESTWouldMisread(t *testing.T) {
	got := quotedColumns([]string{"created_by", "Mixed", `we"ird`, "has space"})
	want := []string{"created_by", `"Mixed"`, `"we\"ird"`, `"has space"`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSameValueIsFalseForAValueThatIsNotJSON(t *testing.T) {
	if sameValue(nil, json.RawMessage(`"a"`)) {
		t.Error("a column missing from the stored row matched a sent value")
	}
	if sameValue(json.RawMessage(`"a"`), json.RawMessage(`{`)) {
		t.Error("an unreadable sent value matched")
	}
	if !sameValue(json.RawMessage(`{"a":1}`), json.RawMessage(`{ "a": 1 }`)) {
		t.Error("the same object, spaced differently, did not match")
	}
}

func TestACachedAdminConfigNeedsALoader(t *testing.T) {
	if got := CachedAdminConfig(nil, time.Second); got != nil {
		t.Fatal("a cache of nothing must be nothing")
	}
}

func TestModelsRefusesARoleThatCannotReadContent(t *testing.T) {
	const role = "no-read-test-role"
	studioRolePermissions[role] = StudioPermissions{}
	t.Cleanup(func() { delete(studioRolePermissions, role) })
	rec := getModels(t, membershipConfig(role), manifestWithModels(map[string]proxy.ModelMeta{"Post": {}}), http.MethodGet, memberToken(t))
	if rec.Code != http.StatusForbidden || bytes.Contains(rec.Body.Bytes(), []byte("Post")) {
		t.Fatalf("got %d %s, want 403 and no model names", rec.Code, rec.Body)
	}
}

// unreachableResources has an admin pool that points at a port nothing listens on. The pool
// connects lazily, so opening it needs no database and every read through it fails.
func unreachableResources(t *testing.T) *data.Resources {
	t.Helper()
	r, err := data.Open(context.Background(), &config.Config{SQLDatabaseURL: "postgres://nobody:none@127.0.0.1:1/none?connect_timeout=1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestTheDefaultLookupsReadThePushedSchemaAndFailClosedWhenTheyCannot(t *testing.T) {
	cfg := Config{Resources: unreachableResources(t)}

	lookup := cfg.protectionLookup()
	if lookup == nil {
		t.Fatal("a config with a database must read the pushed schema")
	}
	if tables, ok := lookup(context.Background()); ok || tables != nil {
		t.Errorf("protection = %v, %v; want nothing and not known", tables, ok)
	}
	if cfg.databaseGuardsWrites(context.Background()) {
		t.Error("a marker that cannot be read must count as absent, so the proxy check runs")
	}
}
