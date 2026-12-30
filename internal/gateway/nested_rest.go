package gateway

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/jwtsecret"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/tokenaud"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/utilities"
)

// POST /nested/v1/{table}: write a parent record and its children in one transaction, for an ordinary
// signed-in caller (Nested-Child-Forms-Plan section 7.3). It takes the body and gives the answers of
// POST /app-mcp/nested/{table}, so one client parser serves both, and runs on the same transaction path,
// as the end user, so every row passes its own model's rules as a REST write of that row would.
//
// What differs is who may call it and what they may write. The caller is the user of the bearer token, as
// on the REST mount, and the relations are the ones the route manifest's models map declares, not the
// app MCP's exposure: there is no scope, no field list and no runtime switch, because those describe
// what an agent may do on a user's behalf.

// nestedAPIPrefix is where a nested write to one table is posted.
const nestedAPIPrefix = "/nested/v1/"

// nestedAPI answers POST /nested/v1/{table}.
type nestedAPI struct {
	secrets     jwtsecret.Set
	wantAud     string
	manifestFor func(*http.Request) *proxy.RouteManifest
	restSchema  func(*http.Request) string
	writes      func() *txwrite.Executor
	now         func() time.Time
}

func buildNested(d *Deps) http.Handler {
	return nestedAPI{
		secrets: d.Config.JWTSecrets(), wantAud: tokenaud.Want(d.Config.JWTAud), manifestFor: d.ManifestFor,
		restSchema: d.RestSchema, writes: d.txExecutor, now: time.Now,
	}.handler()
}

func (n nestedAPI) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ref := n.signedIn(r)
		if ref != nil {
			writeAppRefusal(w, ref)
			return
		}
		call, ref := readNestedWith(r, modelRules{models: n.models(r)}, n.restSchema(r), chi.URLParam(r, "table"))
		if ref != nil {
			writeAppRefusal(w, ref)
			return
		}
		run := nestedRun{ex: n.writes(), restSchema: n.restSchema(r), identity: func(r *http.Request) (txwrite.Identity, error) {
			return n.identity(r, claims), nil
		}}
		if run.passes(w, call) {
			run.run(w, r, call)
		}
	})
}

// identity is who the transaction runs as: the signed-in user, writing directly and not as an app MCP
// agent. The marks an agent's call carries are the gateway's to set, so whatever the caller sent is dropped
// before the request reaches a hook.
func (n nestedAPI) identity(r *http.Request, claims jwt.MapClaims) txwrite.Identity {
	r.Header.Del(viaHeader)
	r.Header.Del(mcpClientHeader)
	return txwrite.Identity{
		Direct: true, Claims: claims, RequestID: utilities.GetRequestID(r.Context()), Depth: modelhooks.DepthOf(r),
		Schema: n.restSchema(r), Request: r,
	}
}

// models is the route manifest's models map for this request's project.
func (n nestedAPI) models(r *http.Request) map[string]proxy.ModelMeta {
	if m := n.manifestFor(r); m != nil {
		return m.Models
	}
	return nil
}

// signedIn is the claims of the user the bearer token names. The data pool can only become the
// authenticated role, so a project key (anon or service_role) is refused as a call with no one signed
// in, and a token that does not verify, or is not for this project's users, is refused as invalid.
func (n nestedAPI) signedIn(r *http.Request) (jwt.MapClaims, *appRefusal) {
	token := bearerToken(r)
	if token == "" {
		return nil, signInRequired()
	}
	claims := jwt.MapClaims{}
	err := n.secrets.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithTimeFunc(n.now)).
			ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(secret), nil })
		return err
	})
	if err != nil || !tokenaud.AcceptsClaims(claims, n.wantAud) {
		return nil, unauthorized("The token is not valid for this project")
	}
	if role, _ := claims["role"].(string); role != txwrite.AppRole {
		return nil, signInRequired()
	}
	if sub, _ := claims["sub"].(string); strings.TrimSpace(sub) == "" {
		return nil, signInRequired()
	}
	return claims, nil
}

func signInRequired() *appRefusal {
	return &appRefusal{status: http.StatusUnauthorized, code: "sign_in_required", message: "Sign in to write this record"}
}
