package studioauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/studiobootstrap"
)

// These pin what a request acting as Studio may not write (write_guard.go): the pen test found an
// editor could set created_by, the key and created_at through the Studio proxy and the MCP.

const guardCaller = "user-1"

var todoProtection = studiobootstrap.TableProtection{
	Owners:       []string{"created_by"},
	Keys:         []string{"id"},
	KeyGenerated: true,
	Managed:      []string{"created_at", "updated_at"},
}

var guardTables = map[string]studiobootstrap.TableProtection{
	"todo": todoProtection,
	"page": {Keys: []string{"slug"}},
}

// guardUpstream records every request the proxy sends on, and answers the guard's read of the
// stored rows with what the test set.
type guardUpstream struct {
	calls     []guardCall
	rows      string
	readCode  int
	readRange string
	noRange   bool
}

type guardCall struct {
	method, path, query, auth string
	body                      string
	profile                   string
}

func (u *guardUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	u.calls = append(u.calls, guardCall{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(raw), r.Header.Get("Accept-Profile")})
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Header.Get("Accept-Profile") == "supatype" {
		// As PostgREST answers for a model table asked for in the functions' schema.
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"PGRST205","message":"Could not find the table 'supatype.todo'"}`)
		return
	}
	w.Header().Set("Content-Range", u.contentRange())
	if u.readCode != 0 {
		w.WriteHeader(u.readCode)
		return
	}
	_, _ = io.WriteString(w, u.rows)
}

// writes are the calls that were not the guard's own read.
func (u *guardUpstream) writes() []guardCall {
	var out []guardCall
	for _, c := range u.calls {
		if c.method != http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

func guardSend(t *testing.T, up *guardUpstream, role, mode, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return guardSendAs(t, up, role, mode, method, path, body, func(*http.Request) {})
}

// guardSendWith sends as an editor in the default mode, after set has adjusted the request.
func guardSendWith(t *testing.T, up *guardUpstream, method, path, body string, set func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return guardSendAs(t, up, "editor", "", method, path, body, set)
}

func guardSendAs(t *testing.T, up *guardUpstream, role, mode, method, path, body string, set func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return guardSendConfig(t, up, guardConfig(role), mode, method, path, body, set)
}

// guardConfig is a role's proxy config, protecting guardTables.
func guardConfig(role string) Config {
	cfg := membershipConfig(role)
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return guardTables, true
	}
	return cfg
}

func guardSendConfig(t *testing.T, up *guardUpstream, cfg Config, mode, method, path, body string, set func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer(t, jwt.MapClaims{"sub": guardCaller, "role": "authenticated"}))
	if mode != "" {
		req.Header.Set(ActingModeHeader, mode)
	}
	set(req)
	rec := httptest.NewRecorder()
	ProxyHandler(up, cfg).ServeHTTP(rec, req)
	return rec
}

func forwardedRow(t *testing.T, up *guardUpstream) map[string]any {
	t.Helper()
	w := up.writes()
	if len(w) != 1 {
		t.Fatalf("want one forwarded write, got %d (%v)", len(w), up.calls)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(w[0].body), &row); err != nil {
		t.Fatalf("forwarded body %q: %v", w[0].body, err)
	}
	return row
}

func TestStudioCreateSetsTheOwnerAndLetsTheDatabaseFillTheRest(t *testing.T) {
	up := &guardUpstream{}
	body := `{"title":"x","created_by":"someone-else","id":"11111111-1111-1111-1111-111111111111","created_at":"2001-01-01T00:00:00Z"}`
	if rec := guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/todo", body); rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	row := forwardedRow(t, up)
	if row["created_by"] != guardCaller || row["title"] != "x" {
		t.Errorf("owner and title: %v", row)
	}
	if _, has := row["id"]; has {
		t.Errorf("a database-generated key was forwarded: %v", row)
	}
	if _, has := row["created_at"]; has {
		t.Errorf("a server-managed timestamp was forwarded: %v", row)
	}
}

func TestStudioCreateSetsTheOwnerWhenNoneWasSent(t *testing.T) {
	up := &guardUpstream{}
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/todo", `{"title":"x"}`)
	if row := forwardedRow(t, up); row["created_by"] != guardCaller {
		t.Errorf("owner not set: %v", row)
	}
}

func TestStudioCreateKeepsAKeyTheCallerTypes(t *testing.T) {
	up := &guardUpstream{}
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/page", `{"slug":"about","title":"About"}`)
	if row := forwardedRow(t, up); row["slug"] != "about" {
		t.Errorf("a typed key was dropped: %v", row)
	}
}

func TestStudioBulkCreateGuardsEveryRow(t *testing.T) {
	up := &guardUpstream{}
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/todo", `[{"title":"a","created_by":"x"},{"title":"b","id":"y"}]`)
	w := up.writes()
	var rows []map[string]any
	if len(w) != 1 || json.Unmarshal([]byte(w[0].body), &rows) != nil || len(rows) != 2 {
		t.Fatalf("forwarded %v", up.calls)
	}
	for _, row := range rows {
		if row["created_by"] != guardCaller || row["id"] != nil {
			t.Errorf("row not guarded: %v", row)
		}
	}
}

func TestStudioCreateRefusesABodyItCannotRead(t *testing.T) {
	up := &guardUpstream{}
	if rec := guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/todo", `id,created_by\n1,x`); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d", rec.Code)
	}
	if len(up.calls) != 0 {
		t.Errorf("a body the guard could not read was forwarded: %v", up.calls)
	}
}

func TestStudioCreateRecordRPCIsGuardedLikeAnInsert(t *testing.T) {
	up := &guardUpstream{}
	body := `{"model_table":"todo","data":{"title":"x","created_by":"someone-else","created_at":"2001-01-01T00:00:00Z"}}`
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/rpc/create_record", body)
	var call struct {
		Data map[string]any `json:"data"`
	}
	w := up.writes()
	if len(w) != 1 || json.Unmarshal([]byte(w[0].body), &call) != nil {
		t.Fatalf("forwarded %v", up.calls)
	}
	if call.Data["created_by"] != guardCaller || call.Data["created_at"] != nil || call.Data["title"] != "x" {
		t.Errorf("data not guarded: %v", call.Data)
	}
}

func TestStudioUpdateRefusesAChangeToProtectedColumns(t *testing.T) {
	for _, field := range []string{"created_by", "id", "created_at", "updated_at"} {
		up := &guardUpstream{rows: `[{"` + field + `":"stored"}]`}
		rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=eq.1", `{"`+field+`":"forged"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), field) {
			t.Errorf("%s: got %d %s, want a 400 naming it", field, rec.Code, rec.Body)
		}
		if len(up.writes()) != 0 {
			t.Errorf("%s: the change was forwarded", field)
		}
	}
}

func TestStudioUpdatePassesAFullBodyThatChangesNothingProtected(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"AAAAAAAA-0000-0000-0000-000000000001","created_at":"2026-11-27T10:00:00.123456+00:00","id":7}]`}
	body := `{"title":"new","created_by":"aaaaaaaa-0000-0000-0000-000000000001","created_at":"2026-11-27T10:00:00Z","id":7}`
	if rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=eq.7", body); rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	if len(up.writes()) != 1 {
		t.Errorf("the save was not forwarded: %v", up.calls)
	}
}

func TestStudioUpdateReadsTheRowsTheWriteSelectsAsTheServiceRole(t *testing.T) {
	up := &guardUpstream{rows: `[]`}
	guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?done=eq.false&select=title&limit=5", `{"created_by":"x"}`)
	read := up.calls[0]
	q, _ := url.ParseQuery(read.query)
	if read.method != http.MethodGet || read.path != "/rest/v1/todo" || read.auth != "Bearer service-role-key" {
		t.Fatalf("read %+v", read)
	}
	if q.Get("done") != "eq.false" || q.Get("select") != "created_by" || q.Get("limit") != "5" {
		t.Errorf("read query %v, want the write's filter and only the protected column", q)
	}
}

func TestStudioBulkUpdateRefusesWhenAnyRowWouldChange(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"u1"},{"created_by":"u2"}]`}
	rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?done=eq.false", `{"created_by":"u1"}`)
	if rec.Code != http.StatusBadRequest || len(up.writes()) != 0 {
		t.Fatalf("got %d, writes %v", rec.Code, up.writes())
	}
}

func TestStudioUpdateWithNoProtectedColumnIsNotRead(t *testing.T) {
	up := &guardUpstream{}
	guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=eq.1", `{"title":"x"}`)
	if len(up.calls) != 1 || up.calls[0].method != http.MethodPatch {
		t.Errorf("calls %v, want the update alone", up.calls)
	}
}

func TestStudioUpdateIsRefusedWhenTheStoredRowsCannotBeChecked(t *testing.T) {
	cases := map[string]*guardUpstream{
		"read fails":      {readCode: http.StatusInternalServerError},
		"row cap":         {rows: `[{"created_by":"x"}]`, readRange: "0-0/2"},
		"unreadable rows": {rows: `not json`},
	}
	for name, up := range cases {
		rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=gt.0", `{"created_by":"x"}`)
		if rec.Code != http.StatusServiceUnavailable || len(up.writes()) != 0 {
			t.Errorf("%s: got %d, writes %v", name, rec.Code, up.writes())
		}
	}
}

func TestStudioDraftSaveIsComparedWithTheStoredRecord(t *testing.T) {
	changed := &guardUpstream{rows: `[{"created_by":"u1"}]`}
	body := `{"model_table":"todo","record_id":"7","data":{"created_by":"u2","title":"x"}}`
	if rec := guardSend(t, changed, "editor", "", http.MethodPost, "/rest/v1/rpc/create_draft", body); rec.Code != http.StatusBadRequest || len(changed.writes()) != 0 {
		t.Errorf("a changed owner: got %d, writes %v", rec.Code, changed.writes())
	}
	if q, _ := url.ParseQuery(changed.calls[0].query); q.Get("id") != "eq.7" {
		t.Errorf("read query %v, want the record's key", q)
	}
	same := &guardUpstream{rows: `[{"created_by":"u1"}]`}
	body = `{"model_table":"todo","record_id":"7","data":{"created_by":"u1","title":"x"}}`
	if rec := guardSend(t, same, "editor", "", http.MethodPost, "/rest/v1/rpc/create_draft", body); rec.Code != http.StatusOK || len(same.writes()) != 1 {
		t.Errorf("an unchanged owner: got %d, writes %v", rec.Code, same.writes())
	}
	missing := &guardUpstream{rows: `[]`}
	if rec := guardSend(t, missing, "editor", "", http.MethodPost, "/rest/v1/rpc/create_draft", body); rec.Code != http.StatusBadRequest {
		t.Errorf("a record that is not there: got %d", rec.Code)
	}
}

func TestStudioCannotUpsertAProtectedTable(t *testing.T) {
	up := &guardUpstream{}
	if rec := guardSend(t, up, "editor", "", http.MethodPut, "/rest/v1/todo?id=eq.1", `{"title":"x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PUT: got %d", rec.Code)
	}
	if len(up.calls) != 0 {
		t.Errorf("an upsert was forwarded: %v", up.calls)
	}
}

func TestOnlyStudioModeIsGuarded(t *testing.T) {
	forged := `{"title":"x","created_by":"someone-else"}`
	for _, c := range []struct{ role, mode string }{{"admin", ModeElevated}, {"editor", ModeSelf}} {
		up := &guardUpstream{}
		guardSend(t, up, c.role, c.mode, http.MethodPost, "/rest/v1/todo", forged)
		if w := up.writes(); len(w) != 1 || w[0].body != forged {
			t.Errorf("%s mode: body %v, want it untouched", c.mode, w)
		}
	}
}

func TestAnUnprotectedTableIsLeftAlone(t *testing.T) {
	up := &guardUpstream{}
	body := `{"title":"x","created_by":"someone"}`
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/other", body)
	if w := up.writes(); len(w) != 1 || w[0].body != body {
		t.Errorf("forwarded %v", w)
	}
}

func TestStudioWriteIsRefusedWhenTheProtectionCannotBeRead(t *testing.T) {
	cfg := membershipConfig("editor")
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) { return nil, false }
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/todo", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+bearer(t, jwt.MapClaims{"sub": guardCaller, "role": "authenticated"}))
	up := &guardUpstream{}
	rec := httptest.NewRecorder()
	ProxyHandler(up, cfg).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || len(up.calls) != 0 {
		t.Errorf("got %d, calls %v", rec.Code, up.calls)
	}
}

func TestProtectedColumnsAreSortedAndUnique(t *testing.T) {
	got := protectedColumns(studiobootstrap.TableProtection{Owners: []string{"id"}, Keys: []string{"id"}, Managed: []string{"b", "a"}})
	if !slices.Equal(got, []string{"a", "b", "id"}) {
		t.Errorf("got %v", got)
	}
}

// contentRange is what PostgREST states with count=exact: the test's override, else the rows held.
func (u *guardUpstream) contentRange() string {
	if u.readRange != "" || u.noRange {
		return u.readRange
	}
	var rows []json.RawMessage
	_ = json.Unmarshal([]byte(u.rows), &rows)
	if len(rows) == 0 {
		return "*/0"
	}
	return "0-" + strconv.Itoa(len(rows)-1) + "/" + strconv.Itoa(len(rows))
}

func TestStudioCannotUpsertThroughAPost(t *testing.T) {
	cases := map[string]func(*http.Request){
		"merge-duplicates":  func(r *http.Request) { r.Header.Set("Prefer", "resolution=merge-duplicates") },
		"ignore-duplicates": func(r *http.Request) { r.Header.Set("Prefer", "return=representation, resolution=ignore-duplicates") },
	}
	paths := map[string]string{"on_conflict": "/rest/v1/todo?on_conflict=id"}
	for name, set := range cases {
		up := &guardUpstream{}
		if rec := guardSendWith(t, up, http.MethodPost, "/rest/v1/todo", `{"id":"other-row","title":"x"}`, set); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", name, rec.Code)
		}
		if len(up.calls) != 0 {
			t.Errorf("%s: forwarded %v", name, up.calls)
		}
	}
	for name, path := range paths {
		up := &guardUpstream{}
		if rec := guardSendWith(t, up, http.MethodPost, path, `{"id":"other-row"}`, func(*http.Request) {}); rec.Code != http.StatusBadRequest || len(up.calls) != 0 {
			t.Errorf("%s: got %d, calls %v", name, rec.Code, up.calls)
		}
	}
}

func TestAnUpsertIntoAnUnprotectedTableIsLeftAlone(t *testing.T) {
	up := &guardUpstream{}
	guardSendWith(t, up, http.MethodPost, "/rest/v1/other", `{"a":1}`, func(r *http.Request) { r.Header.Set("Prefer", "resolution=merge-duplicates") })
	if len(up.writes()) != 1 {
		t.Errorf("calls %v", up.calls)
	}
}

func TestStudioUpdateIsRefusedWhenTheReadStatesNoTotal(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"x"}]`, noRange: true}
	rec := guardSend(t, up, "editor", "", http.MethodPatch, "/rest/v1/todo?id=gt.0", `{"created_by":"x"}`)
	if rec.Code != http.StatusServiceUnavailable || len(up.writes()) != 0 {
		t.Errorf("got %d, writes %v", rec.Code, up.writes())
	}
}

func TestStudioSaveDraftsIsComparedWithEachStoredRecord(t *testing.T) {
	body := `{"model_table":"todo","record_ids":["7","8"],"data":{"created_by":"u1"},"publish":false}`
	same := &guardUpstream{rows: `[{"created_by":"u1"},{"created_by":"u1"}]`}
	if rec := guardSend(t, same, "editor", "", http.MethodPost, "/rest/v1/rpc/save_drafts", body); rec.Code != http.StatusOK || len(same.writes()) != 1 {
		t.Errorf("unchanged: got %d, writes %v", rec.Code, same.writes())
	}
	if q, _ := url.ParseQuery(same.calls[0].query); q.Get("id") != `in.("7","8")` {
		t.Errorf("read query %v, want both keys", q)
	}
	one := &guardUpstream{rows: `[{"created_by":"u1"},{"created_by":"u2"}]`}
	if rec := guardSend(t, one, "editor", "", http.MethodPost, "/rest/v1/rpc/save_drafts", body); rec.Code != http.StatusBadRequest || len(one.writes()) != 0 {
		t.Errorf("one record differs: got %d, writes %v", rec.Code, one.writes())
	}
}

func TestStudioCreateRecordsRPCGuardsEachRecordOfTheArray(t *testing.T) {
	up := &guardUpstream{}
	body := `{"model_table":"todo","data":[{"title":"a","created_by":"x"},{"title":"b","created_at":"2001-01-01T00:00:00Z"}]}`
	guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/rpc/create_records", body)
	var call struct {
		Data []map[string]any `json:"data"`
	}
	w := up.writes()
	if len(w) != 1 || json.Unmarshal([]byte(w[0].body), &call) != nil || len(call.Data) != 2 {
		t.Fatalf("forwarded %v", up.calls)
	}
	for _, row := range call.Data {
		if row["created_by"] != guardCaller || row["created_at"] != nil {
			t.Errorf("record not guarded: %v", row)
		}
	}
}

func gqlBody(query, operationName string) string {
	b, _ := json.Marshal(map[string]string{"query": query, "operationName": operationName})
	return string(b)
}

func TestStudioModeRefusesGraphQLMutations(t *testing.T) {
	cases := map[string]struct{ method, path, body string }{
		"mutation":            {http.MethodPost, "/graphql/v1", gqlBody("mutation { insertIntoTodoCollection(objects: [{created_by: \"x\"}]) { affectedCount } }", "")},
		"named pick":          {http.MethodPost, "/graphql/v1", gqlBody("query A { a } mutation B { x }", "B")},
		"unnamed, mixed":      {http.MethodPost, "/graphql/v1", gqlBody("query A { a } mutation B { x }", "")},
		"batch with mutation": {http.MethodPost, "/graphql/v1", "[" + gqlBody("{ a }", "") + "," + gqlBody("mutation { x }", "") + "]"},
		"unparseable":         {http.MethodPost, "/graphql/v1", "not json"},
		"no query":            {http.MethodPost, "/graphql/v1", "{}"},
		"subscription":        {http.MethodPost, "/graphql/v1", gqlBody("subscription { x }", "")},
		"GET mutation":        {http.MethodGet, "/graphql/v1?query=" + url.QueryEscape("mutation { x }"), ""},
	}
	for name, c := range cases {
		up := &guardUpstream{}
		rec := guardSend(t, up, "editor", "", c.method, c.path, c.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "GraphQL changes are not available in Studio mode") {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
		}
		if len(up.calls) != 0 {
			t.Errorf("%s: forwarded %v", name, up.calls)
		}
	}
}

func TestStudioModeLetsGraphQLQueriesThrough(t *testing.T) {
	for name, body := range map[string]string{
		"query":       gqlBody("{ todoCollection { edges { node { id } } } }", ""),
		"introspect":  gqlBody("query { __typename }", ""),
		"named pick":  gqlBody("query A { a } mutation B { x }", "A"),
		"query batch": "[" + gqlBody("{ a }", "") + "," + gqlBody("{ b }", "") + "]",
	} {
		up := &guardUpstream{}
		if rec := guardSend(t, up, "editor", "", http.MethodPost, "/graphql/v1", body); rec.Code != http.StatusOK || len(up.calls) != 1 {
			t.Errorf("%s: got %d, calls %v", name, rec.Code, up.calls)
		}
	}
}

func TestGraphQLMutationsAreOnlyRefusedInStudioMode(t *testing.T) {
	mutation := gqlBody("mutation { x }", "")
	for _, c := range []struct{ role, mode string }{{"admin", ModeElevated}, {"editor", ModeSelf}} {
		up := &guardUpstream{}
		if rec := guardSend(t, up, c.role, c.mode, http.MethodPost, "/graphql/v1", mutation); rec.Code != http.StatusOK || len(up.calls) != 1 {
			t.Errorf("%s mode: got %d, calls %v", c.mode, rec.Code, up.calls)
		}
	}
}

func inFunctionSchema(r *http.Request) { r.Header.Set("Content-Profile", "supatype") }

// The drafts functions are called with the functions' schema as the profile, but the model's own
// table is not there: the read of the stored record must not ask for it in that schema.
func TestDraftRPCsReadTheModelTableNotTheFunctionSchema(t *testing.T) {
	for _, fn := range []string{"create_draft", "save_drafts"} {
		ids := `"record_id":"7"`
		if fn == "save_drafts" {
			ids = `"record_ids":["7"]`
		}
		body := `{"model_table":"todo",` + ids + `,"data":{"created_by":"u1","title":"x"}}`
		same := &guardUpstream{rows: `[{"created_by":"u1"}]`}
		if rec := guardSendWith(t, same, http.MethodPost, "/rest/v1/rpc/"+fn, body, inFunctionSchema); rec.Code != http.StatusOK || len(same.writes()) != 1 {
			t.Errorf("%s unchanged owner: got %d %s", fn, rec.Code, rec.Body)
		}
		if same.calls[0].profile != "" {
			t.Errorf("%s: read profile %q, want the default schema", fn, same.calls[0].profile)
		}
		changed := &guardUpstream{rows: `[{"created_by":"u1"}]`}
		body = strings.Replace(body, `"created_by":"u1"`, `"created_by":"u2"`, 1)
		rec := guardSendWith(t, changed, http.MethodPost, "/rest/v1/rpc/"+fn, body, inFunctionSchema)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "created_by") {
			t.Errorf("%s changed owner: got %d %s, want the owner refusal", fn, rec.Code, rec.Body)
		}
	}
}

// A plain update keeps the request's own profile, which is its table's schema.
func TestUpdateReadsTheTableInTheRequestsOwnSchema(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"u1"}]`}
	set := func(r *http.Request) { r.Header.Set("Content-Profile", "app") }
	guardSendWith(t, up, http.MethodPatch, "/rest/v1/todo?id=eq.1", `{"created_by":"u1"}`, set)
	if up.calls[0].profile != "app" {
		t.Errorf("read profile %q, want app", up.calls[0].profile)
	}
}

// databaseGuarded is guardConfig for a project whose last push marked the database as enforcing
// the protected columns itself, answering marked and ok as given.
func databaseGuarded(marked, ok bool) Config {
	cfg := guardConfig("editor")
	cfg.DatabaseGuard = func(context.Context) (bool, bool) { return marked, ok }
	return cfg
}

// Once the database enforces the protected columns, the proxy forwards Studio writes as sent:
// no rewritten body, no read of the stored rows, and upserts and GraphQL mutations pass, because
// the table's trigger answers them on every path.
func TestADatabaseGuardedProjectIsForwardedAsSent(t *testing.T) {
	cases := map[string]struct{ method, path, body string }{
		"insert":   {http.MethodPost, "/rest/v1/todo", `{"title":"x","created_by":"someone-else","id":"1"}`},
		"update":   {http.MethodPatch, "/rest/v1/todo?id=eq.1", `{"created_by":"someone-else"}`},
		"upsert":   {http.MethodPost, "/rest/v1/todo?on_conflict=id", `{"id":"1","title":"x"}`},
		"put":      {http.MethodPut, "/rest/v1/todo?id=eq.1", `{"id":"1","title":"x"}`},
		"draft":    {http.MethodPost, "/rest/v1/rpc/create_draft", `{"model_table":"todo","record_id":"1","data":{"created_by":"x"}}`},
		"mutation": {http.MethodPost, "/graphql/v1", gqlBody("mutation { updateTodoCollection(set: {created_by: \"x\"}) { affectedCount } }", "")},
	}
	for name, c := range cases {
		up := &guardUpstream{}
		rec := guardSendConfig(t, up, databaseGuarded(true, true), "", c.method, c.path, c.body, func(*http.Request) {})
		if rec.Code != http.StatusOK {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
			continue
		}
		if len(up.calls) != 1 || up.calls[0].body != c.body {
			t.Errorf("%s: want the request forwarded once as sent, got %v", name, up.calls)
		}
	}
}

// Without the marker, or when it cannot be read, the proxy check stays exactly as it was.
func TestTheProxyGuardStaysWithoutTheMarker(t *testing.T) {
	mutation := gqlBody("mutation { x }", "")
	for name, cfg := range map[string]Config{"unmarked": databaseGuarded(false, true), "unreadable": databaseGuarded(true, false)} {
		up := &guardUpstream{}
		rec := guardSendConfig(t, up, cfg, "", http.MethodPost, "/graphql/v1", mutation, func(*http.Request) {})
		if rec.Code != http.StatusBadRequest || len(up.calls) != 0 {
			t.Errorf("%s: a GraphQL mutation got %d, calls %v", name, rec.Code, up.calls)
		}
		up = &guardUpstream{}
		rec = guardSendConfig(t, up, cfg, "", http.MethodPost, "/rest/v1/todo", `{"created_by":"someone-else"}`, func(*http.Request) {})
		if rec.Code != http.StatusOK || forwardedRow(t, up)["created_by"] != guardCaller {
			t.Errorf("%s: an insert got %d, calls %v", name, rec.Code, up.calls)
		}
	}
}

const incrementPath = "/rest/v1/rpc/increment"

func incrementBody(table, deltas string) string {
	return `{"model_table":"` + table + `","record_id":"7","deltas":` + deltas + `,"returning":true}`
}

func TestStudioIncrementOfAProtectedColumnIsRefusedAndNotForwarded(t *testing.T) {
	for _, column := range []string{"created_by", "id", "created_at", "updated_at"} {
		up := &guardUpstream{}
		rec := guardSendWith(t, up, http.MethodPost, incrementPath, incrementBody("todo", `{"`+column+`":1}`), inFunctionSchema)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), column) {
			t.Errorf("%s: got %d %s, want a 400 naming it", column, rec.Code, rec.Body)
		}
		if len(up.calls) != 0 {
			t.Errorf("%s: the increment was forwarded: %v", column, up.calls)
		}
	}
}

func TestStudioIncrementOfAnUnprotectedColumnPassesWithTheBodyIntact(t *testing.T) {
	up := &guardUpstream{}
	body := incrementBody("todo", `{"views": 2,  "likes":-1}`)
	if rec := guardSendWith(t, up, http.MethodPost, incrementPath, body, inFunctionSchema); rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if len(up.calls) != 1 || up.calls[0].body != body {
		t.Errorf("want the call forwarded once as sent, got %v", up.calls)
	}
	up = &guardUpstream{}
	other := incrementBody("page", `{"slug":1}`)
	if rec := guardSendWith(t, up, http.MethodPost, incrementPath, other, inFunctionSchema); rec.Code != http.StatusBadRequest {
		t.Errorf("a protected key on another table: got %d", rec.Code)
	}
	up = &guardUpstream{}
	unlisted := incrementBody("unlisted", `{"id":1}`)
	if rec := guardSendWith(t, up, http.MethodPost, incrementPath, unlisted, inFunctionSchema); rec.Code != http.StatusOK || len(up.calls) != 1 || up.calls[0].body != unlisted {
		t.Errorf("an unprotected table: got %d, calls %v", rec.Code, up.calls)
	}
}

func TestStudioIncrementMixingProtectedAndOtherColumnsIsRefusedWhole(t *testing.T) {
	up := &guardUpstream{}
	rec := guardSendWith(t, up, http.MethodPost, incrementPath, incrementBody("todo", `{"views":1,"created_by":1}`), inFunctionSchema)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "created_by") || strings.Contains(rec.Body.String(), "views") {
		t.Errorf("got %d %s, want a 400 naming only created_by", rec.Code, rec.Body)
	}
	if len(up.calls) != 0 {
		t.Errorf("part of a refused call was forwarded: %v", up.calls)
	}
}

func TestStudioIncrementRefusesABodyItCannotRead(t *testing.T) {
	for _, body := range []string{`views,1`, `[1]`, `{"model_table":"todo","deltas":`} {
		up := &guardUpstream{}
		if rec := guardSendWith(t, up, http.MethodPost, incrementPath, body, inFunctionSchema); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: got %d", body, rec.Code)
		}
		if len(up.calls) != 0 {
			t.Errorf("%q: a body the guard could not read was forwarded: %v", body, up.calls)
		}
	}
}

func TestIncrementIsLeftToTheDatabaseOnceItGuardsWrites(t *testing.T) {
	up := &guardUpstream{}
	body := incrementBody("todo", `{"created_by":1}`)
	rec := guardSendConfig(t, up, databaseGuarded(true, true), "", http.MethodPost, incrementPath, body, inFunctionSchema)
	if rec.Code != http.StatusOK || len(up.calls) != 1 || up.calls[0].body != body {
		t.Errorf("got %d, calls %v, want the call forwarded once as sent", rec.Code, up.calls)
	}
}

func TestOnlyStudioModeIsGuardedForIncrement(t *testing.T) {
	up := &guardUpstream{}
	body := incrementBody("todo", `{"created_by":1}`)
	if rec := guardSendAs(t, up, "editor", "self", http.MethodPost, incrementPath, body, inFunctionSchema); rec.Code != http.StatusOK || len(up.calls) != 1 {
		t.Errorf("self mode: got %d, calls %v", rec.Code, up.calls)
	}
}

func TestStudioIncrementReadsItsKeysExactly(t *testing.T) {
	for name, body := range map[string]string{
		"a later table in another case":    `{"model_table":"todo","MODEL_TABLE":"unlisted","record_id":"7","deltas":{"created_by":1}}`,
		"an earlier table in another case": `{"MODEL_TABLE":"unlisted","model_table":"todo","record_id":"7","deltas":{"created_by":1}}`,
		"deltas in another case":           `{"model_table":"todo","record_id":"7","Deltas":{"views":1},"deltas":{"created_by":1}}`,
	} {
		up := &guardUpstream{}
		rec := guardSendWith(t, up, http.MethodPost, incrementPath, body, inFunctionSchema)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "created_by") {
			t.Errorf("%s: got %d %s, want a 400 naming created_by", name, rec.Code, rec.Body)
		}
		if len(up.calls) != 0 {
			t.Errorf("%s: the increment was forwarded: %v", name, up.calls)
		}
	}
}
