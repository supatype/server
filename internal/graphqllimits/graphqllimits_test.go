package graphqllimits

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckRefusesSelfSpreadingAndUndefinedFragments(t *testing.T) {
	l := Limits{Introspection: true, MaxDepth: 5}
	for name, q := range map[string]string{
		"a fragment that spreads itself": `query { ...F } fragment F on Query { a { ...F } }`,
		"an undefined fragment":          `query { ...Missing }`,
	} {
		r := Check(q, l)
		if r == nil || r.Code != CodeInvalidQuery || r.Error() == "" {
			t.Errorf("%s: got %+v, want an invalid query refusal", name, r)
		}
	}
}

func TestCheckWalksInlineFragments(t *testing.T) {
	r := Check(`{ a { ... on A { b { c } } } }`, Limits{Introspection: true, MaxDepth: 2})
	if r == nil || r.Code != CodeDepthExceeded {
		t.Errorf("got %+v, want a depth refusal", r)
	}
	if r := Check(`{ a { ... on A { b } } }`, Limits{Introspection: true, MaxDepth: 2}); r != nil {
		t.Errorf("at the limit: got %+v, want none", r)
	}
}

func TestCheckWithNoLimitsAllowsAnything(t *testing.T) {
	if r := Check(`{ a { b { c { d { e { f } } } } } }`, Limits{Introspection: true}); r != nil {
		t.Errorf("got %+v, want none", r)
	}
}

func TestCapRowsLeavesAlonewhatHasNothingToCap(t *testing.T) {
	for name, body := range map[string]string{
		"no edges":         `{"data":{"a":1}}`,
		"not json":         `edges "edges" nope`,
		"within the limit": `{"data":{"edges":[{"cursor":"a"}]}}`,
		"edges not a list": `{"edges":"x"}`,
	} {
		if got := string(CapRows([]byte(body), 2)); got != body {
			t.Errorf("%s: body changed to %s", name, got)
		}
	}
	if got := string(CapRows([]byte(`{"edges":[1,2,3]}`), 0)); got != `{"edges":[1,2,3]}` {
		t.Errorf("a zero cap changed the body: %s", got)
	}
}

func TestCapRowsCapsNestedConnectionsAndKeepsBigNumbers(t *testing.T) {
	body := `{"data":{"posts":{"edges":[` +
		`{"node":{"id":9007199254740993,"comments":{"edges":[{"n":1},{"n":2},{"n":3}]}}},` +
		`{"node":{"id":2}},{"node":{"id":3}}]}}}`
	got := string(CapRows([]byte(body), 2))
	if strings.Contains(got, `{"id":3}`) {
		t.Errorf("outer connection not capped: %s", got)
	}
	if strings.Contains(got, `{"n":3}`) {
		t.Errorf("nested connection not capped: %s", got)
	}
	if !strings.Contains(got, "9007199254740993") {
		t.Errorf("a large number was rewritten: %s", got)
	}
	// No pageInfo and no cursor: capping must still work, and must not invent them.
	if strings.Contains(got, "pageInfo") {
		t.Errorf("pageInfo invented: %s", got)
	}
}

func TestCapRowsWithoutCursorsLeavesEndCursor(t *testing.T) {
	got := string(CapRows([]byte(`{"edges":[{"node":1},{"node":2}],"pageInfo":{"hasNextPage":false,"endCursor":"z"}}`), 1))
	if !strings.Contains(got, `"hasNextPage":true`) || !strings.Contains(got, `"endCursor":"z"`) {
		t.Errorf("got %s", got)
	}
}

func TestCapRowsHandlesArraysOfConnections(t *testing.T) {
	got := string(CapRows([]byte(`[{"edges":[1,2,3]},{"edges":[1]}]`), 2))
	if got != `[{"edges":[1,2]},{"edges":[1]}]` {
		t.Errorf("got %s", got)
	}
}

func TestQueryOf(t *testing.T) {
	json := func(body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	ok := map[string]struct {
		req  *http.Request
		want string
	}{
		"json":       {json(`{"query":"{ a }"}`), "{ a }"},
		"empty body": {json("  "), ""},
		"no body":    {httptest.NewRequest(http.MethodPost, "/graphql/v1", nil), ""},
		"get":        {httptest.NewRequest(http.MethodGet, "/graphql/v1?query=%7Ba%7D", nil), "{a}"},
	}
	for name, tc := range ok {
		got, err := QueryOf(tc.req)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v, want %q", name, got, err, tc.want)
		}
	}

	bad := map[string]*http.Request{
		"not an object": json(`[1]`),
		"no query":      json(`{"variables":{}}`),
		"not json":      json(`nope`),
		"too large":     json(`{"query":"` + strings.Repeat("a", maxBody) + `"}`),
		"broken form": func() *http.Request {
			r := json("query=%zz")
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r
		}(),
	}
	for name, r := range bad {
		if _, err := QueryOf(r); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestQueryOfPutsTheBodyBack(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(`{"query":"{ a }"}`))
	if _, err := QueryOf(r); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	if string(b) != `{"query":"{ a }"}` {
		t.Errorf("body after reading: %s", b)
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestQueryOfReportsAnUnreadableBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/graphql/v1", failingBody{})
	if _, err := QueryOf(r); err == nil {
		t.Error("want an error")
	}
}

func TestIsJSONResponse(t *testing.T) {
	mk := func(status int, ct, enc string) *http.Response {
		h := http.Header{}
		h.Set("Content-Type", ct)
		if enc != "" {
			h.Set("Content-Encoding", enc)
		}
		return &http.Response{StatusCode: status, Header: h}
	}
	if !IsJSONResponse(mk(200, "application/json; charset=utf-8", "")) {
		t.Error("plain JSON 200 should qualify")
	}
	for name, r := range map[string]*http.Response{
		"error status": mk(500, "application/json", ""),
		"compressed":   mk(200, "application/json", "gzip"),
		"not json":     mk(200, "text/plain", ""),
	} {
		if IsJSONResponse(r) {
			t.Errorf("%s should not qualify", name)
		}
	}
}

func TestCheckRefusesAnUnparseableQuery(t *testing.T) {
	r := Check(`{ a { `, Limits{Introspection: true})
	if r == nil || r.Code != CodeInvalidQuery {
		t.Errorf("got %+v, want an invalid query refusal", r)
	}
}

func TestCheckRefusesIntrospectionOnlyWhenOff(t *testing.T) {
	q := `{ __type(name: "A") { name } }`
	if r := Check(q, Limits{Introspection: false}); r == nil || r.Code != CodeIntrospectionDisabled {
		t.Errorf("off: got %+v, want a refusal", r)
	}
	if r := Check(q, Limits{Introspection: true}); r != nil {
		t.Errorf("on: got %+v, want none", r)
	}
}

func TestQueryOfReadsAFormBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader("query=%7Ba%7D"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got, err := QueryOf(r)
	if err != nil || got != "{a}" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestQueryOfRefusesRepeatedQueries(t *testing.T) {
	get := httptest.NewRequest(http.MethodGet, "/graphql/v1?query=%7Ba%7D&query=%7B__schema%7Btypes%7Bname%7D%7D%7D", nil)
	form := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader("query=%7Ba%7D&query=%7B__schema%7Btypes%7Bname%7D%7D%7D"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	jsonReq := func(body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	for name, req := range map[string]*http.Request{
		"get":             get,
		"form":            form,
		"json duplicate":  jsonReq(`{"query":"{ a }","query":"{ __schema { types { name } } }"}`),
		"json other case": jsonReq(`{"query":"{ a }","Query":"{ __schema { types { name } } }"}`),
	} {
		if got, err := QueryOf(req); err == nil {
			t.Errorf("%s: got %q with no error, want a refusal", name, got)
		}
	}
}

func TestQueryOfReadsOnlyTheExactJSONQueryKey(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(`{"Query":"{ a }","variables":{}}`))
	r.Header.Set("Content-Type", "application/json")
	if got, err := QueryOf(r); err == nil {
		t.Errorf("got %q with no error, want no query from another case", got)
	}
}

func TestQueryOfHandlesMalformedAndEdgeCases(t *testing.T) {
	jsonReq := func(body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	if _, err := QueryOf(httptest.NewRequest(http.MethodGet, "/graphql/v1?query=%zz", nil)); err == nil {
		t.Error("an unreadable query string should be refused")
	}
	if got, err := QueryOf(httptest.NewRequest(http.MethodGet, "/graphql/v1", nil)); err != nil || got != "" {
		t.Errorf("a GET with no query should be empty, got %q, %v", got, err)
	}
	for name, req := range map[string]*http.Request{
		"query is null":      jsonReq(`{"query":null}`),
		"query is not text":  jsonReq(`{"query":1}`),
		"body is truncated":  jsonReq(`{"query":"{ a }"`),
		"trailing tokens":    jsonReq(`{"query":"{ a }"} {}`),
		"value is not json":  jsonReq(`{"query":}`),
		"not an object":      jsonReq(`[1]`),
		"key without value":  jsonReq(`{"query"`),
		"unexpected closing": jsonReq(`}`),
	} {
		if got, err := QueryOf(req); err == nil {
			t.Errorf("%s: got %q with no error, want a refusal", name, got)
		}
	}
}

func TestCapRowsMovesEndCursorToTheLastKeptEdge(t *testing.T) {
	got := string(CapRows([]byte(`{"edges":[{"cursor":"a"},{"cursor":"b"},{"cursor":"c"}],"pageInfo":{"hasNextPage":false,"endCursor":"c"}}`), 2))
	if !strings.Contains(got, `"endCursor":"b"`) || !strings.Contains(got, `"hasNextPage":true`) {
		t.Errorf("got %s", got)
	}
}
