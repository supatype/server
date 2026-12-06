package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

const postgrestReadOnlyBody = `{"code":"25006","details":null,"hint":null,"message":"cannot execute INSERT in a read-only transaction"}`

// throughRestProxy sends one write through the proxy the REST mount builds, against a PostgREST that
// refuses it as read-only, and returns what the caller sees.
func throughRestProxy(t *testing.T, cfg *config.Config) (int, string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, postgrestReadOnlyBody)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	upstreamProxy(u, withReadOnlyRefusal(cfg)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rest/v1/notes", nil))
	return rec.Code, rec.Body.String()
}

func TestAManagedServerAnswersAReadOnlyDatabaseWithThePlanLimitRefusal(t *testing.T) {
	status, body := throughRestProxy(t, &config.Config{Mode: "managed"})
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", status, body)
	}
	if want := `"error":"database_limit_reached"`; !strings.Contains(body, want) {
		t.Errorf("body %s lacks %s", body, want)
	}
}

// A self-hosted server has no allowance to name, so the database's own answer reaches the caller.
func TestASelfHostedServerPassesAReadOnlyDatabaseErrorThrough(t *testing.T) {
	for _, mode := range []string{"dev", "standalone", ""} {
		status, body := throughRestProxy(t, &config.Config{Mode: mode})
		if status != http.StatusMethodNotAllowed || body != postgrestReadOnlyBody {
			t.Errorf("mode %q: got %d %s, want PostgREST's own answer", mode, status, body)
		}
	}
}

// A GraphQL mutation reaches the same PostgREST as a REST write, so it gets the same answer.
func TestAGraphQLMutationRefusedAsReadOnlyGetsThePlanLimitRefusal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, postgrestReadOnlyBody)
	}))
	t.Cleanup(upstream.Close)
	cfg := &config.Config{Mode: "managed", GraphQLURL: upstream.URL}
	d := depsFor(t, cfg, &proxy.RouteManifest{Schema: "public"})

	rec := httptest.NewRecorder()
	buildGraphQL(d).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/graphql/v1", strings.NewReader(`{"query":"mutation { x }"}`)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"database_limit_reached"`) {
		t.Fatalf("got %d %s, want the 403 plan limit refusal", rec.Code, rec.Body.String())
	}
}
