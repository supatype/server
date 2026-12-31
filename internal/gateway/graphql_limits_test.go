package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

// graphQLLimitsRig is the GraphQL handler in front of a fake pg_graphql that answers every
// query with five edges and counts how many requests reached it.
type graphQLLimitsRig struct {
	d       *Deps
	handler http.Handler
	reached atomic.Int32
}

func newGraphQLLimitsRig(t *testing.T) *graphQLLimitsRig {
	t.Helper()
	g := &graphQLLimitsRig{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		g.reached.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"postsCollection":{"edges":[` +
			`{"cursor":"c1","node":{"id":1}},{"cursor":"c2","node":{"id":2}},{"cursor":"c3","node":{"id":3}},` +
			`{"cursor":"c4","node":{"id":4}},{"cursor":"c5","node":{"id":5}}],` +
			`"pageInfo":{"hasNextPage":false,"endCursor":"c5"}}}}`))
	}))
	t.Cleanup(upstream.Close)
	cfg := &config.Config{
		Mode: "standalone", PostgRESTURL: upstream.URL,
		ApiConfigPath: filepath.Join(t.TempDir(), "api.json"),
	}
	g.d = depsFor(t, cfg, &proxy.RouteManifest{Schema: "public", PostgRESTURL: upstream.URL, GraphQLURL: upstream.URL})
	g.handler = buildGraphQL(g.d)
	return g
}

func (g *graphQLLimitsRig) set(t *testing.T, mutate func(*apiconfig.GraphQLConfig)) {
	t.Helper()
	api := apiconfig.DefaultApiConfig()
	mutate(&api.GraphQL)
	if err := g.d.APIStore.Set(t.Context(), api); err != nil {
		t.Fatal(err)
	}
}

func (g *graphQLLimitsRig) post(query string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"query": query})
	req := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	g.handler.ServeHTTP(rr, req)
	return rr
}

type graphQLErrors struct {
	Errors []struct {
		Message    string            `json:"message"`
		Extensions map[string]string `json:"extensions"`
	} `json:"errors"`
}

func requireRefused(t *testing.T, g *graphQLLimitsRig, rr *httptest.ResponseRecorder, code string) {
	t.Helper()
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", rr.Code, rr.Body.String())
	}
	var got graphQLErrors
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || len(got.Errors) != 1 {
		t.Fatalf("body is not one GraphQL error: %v: %s", err, rr.Body.String())
	}
	if got.Errors[0].Extensions["code"] != code || got.Errors[0].Message == "" {
		t.Errorf("error = %+v, want code %s and a message", got.Errors[0], code)
	}
	if g.reached.Load() != 0 {
		t.Error("the refused query reached pg_graphql")
	}
}

func TestGraphQLIntrospectionOffRefusesIntrospectionQueries(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.Introspection = false })

	for name, q := range map[string]string{
		"schema":             `{ __schema { types { name } } }`,
		"type":               `query { __type(name: "Post") { fields { name } } }`,
		"through a fragment": `query { ...F } fragment F on Query { __schema { queryType { name } } }`,
		"beside real data":   `{ postsCollection { edges { node { id } } } __schema { types { name } } }`,
	} {
		g.reached.Store(0)
		t.Run(name, func(t *testing.T) { requireRefused(t, g, g.post(q), "graphql_introspection_disabled") })
	}

	// __typename is not introspection and an ordinary query still goes through.
	if rr := g.post(`{ __typename postsCollection { edges { node { id } } } }`); rr.Code != http.StatusOK {
		t.Errorf("ordinary query: status %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestGraphQLIntrospectionOnAllowsIntrospectionQueries(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	if rr := g.post(`{ __schema { types { name } } }`); rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestGraphQLIntrospectionOffAlsoCoversGetAndFormRequests(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.Introspection = false })
	q := `{ __schema { types { name } } }`

	get := httptest.NewRequest(http.MethodGet, "/graphql/v1?query="+strings.ReplaceAll(q, " ", "%20"), nil)
	rr := httptest.NewRecorder()
	g.handler.ServeHTTP(rr, get)
	requireRefused(t, g, rr, "graphql_introspection_disabled")

	form := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader("query="+strings.ReplaceAll(q, " ", "%20")))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr = httptest.NewRecorder()
	g.handler.ServeHTTP(rr, form)
	requireRefused(t, g, rr, "graphql_introspection_disabled")
}

func TestGraphQLMaxDepthRefusesDeeperQueries(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.MaxQueryDepth = 3 })

	deep := `{ a { b { c { d } } } }`
	requireRefused(t, g, g.post(deep), "graphql_max_depth_exceeded")

	// Depth is counted through fragments, not just in the operation body.
	viaFragment := `query { a { ...F } } fragment F on A { b { c { d } } }`
	g.reached.Store(0)
	requireRefused(t, g, g.post(viaFragment), "graphql_max_depth_exceeded")

	// Exactly at the limit is allowed.
	if rr := g.post(`{ a { b { c } } }`); rr.Code != http.StatusOK {
		t.Errorf("query at the limit: status %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestGraphQLMaxDepthDefaultAppliesWithNothingConfigured(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	q := "{ a" + strings.Repeat(" { a", 10) + strings.Repeat(" }", 11) // 11 levels, default limit is 10
	requireRefused(t, g, g.post(q), "graphql_max_depth_exceeded")
}

func TestGraphQLMaxDepthDoesNotCountIntrospectionNesting(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.MaxQueryDepth = 2 })
	q := `{ __schema { types { fields { type { ofType { ofType { name } } } } } } }`
	if rr := g.post(q); rr.Code != http.StatusOK {
		t.Errorf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

func TestGraphQLMaxRowsCapsEveryConnectionInTheResponse(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.MaxRows = 2 })

	rr := g.post(`{ postsCollection { edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var got struct {
		Data struct {
			Posts struct {
				Edges    []map[string]any `json:"edges"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"postsCollection"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("response is not JSON: %v: %s", err, rr.Body.String())
	}
	if n := len(got.Data.Posts.Edges); n != 2 {
		t.Errorf("%d edges came back, want 2", n)
	}
	if !got.Data.Posts.PageInfo.HasNextPage || got.Data.Posts.PageInfo.EndCursor != "c2" {
		t.Errorf("pageInfo = %+v, want hasNextPage true and endCursor c2", got.Data.Posts.PageInfo)
	}
}

func TestGraphQLLimitsTakeEffectWithoutARestart(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	q := `{ __schema { types { name } } }`
	if rr := g.post(q); rr.Code != http.StatusOK {
		t.Fatalf("before the change: status %d", rr.Code)
	}
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.Introspection = false })
	g.reached.Store(0)
	requireRefused(t, g, g.post(q), "graphql_introspection_disabled")
}

func TestGraphQLRefusesAKnownAndAlternateQueryName(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.Introspection = false })
	req := httptest.NewRequest(http.MethodPost, "/graphql/v1?columns=query",
		strings.NewReader(`{"query":"{ __schema { types { name } } }","Query":"{ a }"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	g.handler.ServeHTTP(rr, req)
	requireRefused(t, g, rr, "graphql_invalid_query")
}

func TestGraphQLUnparseableQueryIsRefusedNotForwarded(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	requireRefused(t, g, g.post(`{ a { `), "graphql_invalid_query")
}

// A store that cannot be read enforces the defaults, not nothing.
func TestGraphQLLimitsFallBackToDefaultsWhenTheStoreCannotBeRead(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	g.set(t, func(c *apiconfig.GraphQLConfig) { c.Introspection = true })
	path := g.d.Config.ApiConfigPath
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := g.d.graphQLLimits(httptest.NewRequest(http.MethodPost, "/graphql/v1", nil))
	want := apiconfig.DefaultApiConfig().GraphQL
	if !l.Introspection || l.MaxDepth != want.MaxQueryDepth || l.MaxRows != want.MaxRows {
		t.Errorf("limits = %+v, want the defaults %+v", l, want)
	}
}

type failingReadCloser struct{}

func (failingReadCloser) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingReadCloser) Close() error             { return nil }

func jsonResponse(body io.ReadCloser) *http.Response {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: body}
}

func TestGraphQLRowCapChainsAndReportsFailures(t *testing.T) {
	t.Run("an earlier hook's error wins", func(t *testing.T) {
		want := errors.New("earlier hook")
		o := proxy.ProxyOpts{ModifyResponse: func(*http.Response) error { return want }}
		graphQLRowCap(2)(&o)
		if err := o.ModifyResponse(jsonResponse(io.NopCloser(strings.NewReader(`{}`)))); !errors.Is(err, want) {
			t.Errorf("err = %v, want the earlier hook's", err)
		}
	})
	t.Run("an unreadable body is an error", func(t *testing.T) {
		var o proxy.ProxyOpts
		graphQLRowCap(2)(&o)
		if err := o.ModifyResponse(jsonResponse(failingReadCloser{})); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("a zero cap leaves the response alone", func(t *testing.T) {
		var o proxy.ProxyOpts
		graphQLRowCap(0)(&o)
		resp := jsonResponse(io.NopCloser(strings.NewReader(`{"edges":[1,2,3]}`)))
		if err := o.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(resp.Body); string(b) != `{"edges":[1,2,3]}` {
			t.Errorf("body = %s", b)
		}
	})
}

func TestGraphQLRequestWithAnUnreadableBodyIsRefused(t *testing.T) {
	g := newGraphQLLimitsRig(t)
	req := httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	g.handler.ServeHTTP(rr, req)
	requireRefused(t, g, rr, "graphql_invalid_query")
}
