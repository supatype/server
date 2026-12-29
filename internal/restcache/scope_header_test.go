package restcache

import (
	"context"
	"net/http"
	"testing"

	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/jwtsecret"
)

func TestIdentityReadsBearerAsTheUpstreamDoes(t *testing.T) {
	secrets := jwtsecret.Just(jwtSecret)
	user := signedToken(t, jwtSecret, `{"sub":"user-1","role":"authenticated"}`)
	anon := signedToken(t, jwtSecret, `{"role":"anon"}`)

	for _, header := range []string{"bearer " + user, "BEARER " + user, "Bearer\t" + user, "Bearer \t " + user} {
		req := request("/posts", "max-age=30")
		req.Header.Set("Authorization", header)
		req.Header.Set("apikey", anon)
		if got := IdentityForCache(req, secrets, false); got != "authenticated:user-1" {
			t.Errorf("%q: identity = %q", header[:8], got)
		}
	}
}

// sharedBetween reports whether the second request was answered from the first's entry.
func sharedBetween(d Deps, first, second *http.Request) bool {
	next := &upstream{}
	serve(d, next, first)
	before := next.calls
	serve(d, next, second)
	return next.calls == before
}

func TestAnEmbeddedCallerDependentTableIsNotShared(t *testing.T) {
	d := deps(keyspacetest.New(), staticStore{cfg: cachingConfig(true)})
	d.IdentityScoped = func(context.Context) (map[string]bool, bool) {
		return map[string]bool{cachedTable: false, "profiles": true}, true
	}
	ask := func(token string) *http.Request {
		req := request("/posts?select=*,profiles(*)", "max-age=30, public")
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}
	if sharedBetween(d, ask("token-a"), ask("token-b")) {
		t.Fatal("an embed of a caller-dependent table was shared across callers")
	}
}

func TestAnElevatedCallerDoesNotFillTheSharedEntry(t *testing.T) {
	for _, role := range []string{"service_role", "supatype_sql_editor"} {
		d := deps(keyspacetest.New(), staticStore{cfg: cachingConfig(true)})
		d.Config.JWTSecret = jwtSecret
		elevated := publicRequest(signedToken(t, jwtSecret, `{"role":"`+role+`"}`))
		anon := publicRequest(signedToken(t, jwtSecret, `{"role":"anon"}`))
		if sharedBetween(d, elevated, anon) {
			t.Errorf("%s: its response was served to an anonymous caller", role)
		}
	}
}
