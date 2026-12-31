package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/customhost"
	"github.com/supatype/server/internal/jwtsecret"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/memlimit"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/origins"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/utilities"
)

// The app MCP's side of the gateway (Phase-15.6-App-MCP-Contract section 4). The audience guard admits
// an app-resource token only on the routes in isAppMCPRoute and only with the MCP's proof. What is
// done with an admitted token is here: it is verified, its session is checked, and for a data call
// the exposure is enforced and a short-lived user token is minted in its place.

// The headers the gateway sets on a data call so app logic can tell it came through the MCP. A caller
// cannot set them: they are overwritten.
const (
	viaHeader       = "X-Supatype-Via"
	mcpClientHeader = "X-Supatype-Mcp-Client"
	viaMCP          = "mcp"
)

// apiKeyClientPrefix starts the client_id of a token exchanged from a per-user API key.
const apiKeyClientPrefix = "api-key:"

// appMCP verifies and serves the calls an app-resource token makes.
type appMCP struct {
	secret   string
	verify   jwtsecret.Set
	wantAud  string
	issuer   string
	anonKey  string
	proofKey string
	// replay refuses a second use of a proof; it is per process, so per gateway replica.
	replay *mcpproof.ReplayCache
	// origins are the project's own origins: the issuer's and each verified custom domain's. An app
	// audience is accepted only on one of them.
	origins map[string]struct{}
	// appOrigins are the origins of the allowed app resources besides the issuer's, as GET
	// /app-mcp/origins lists them.
	appOrigins  []string
	manifestFor func(*http.Request) *proxy.RouteManifest
	restSchema  func(*http.Request) string
	sessions    studioauth.SessionCheck
	keys        MCPKeyStore
	// switches is the runtime switch, read on every call so a change takes effect at once, as the REST
	// overrides do; tenantOf names whose switch this request is under. Nil switches lays nothing over.
	switches apiconfig.MCPSwitchReader
	tenantOf func(*http.Request) string
	keyLimit *clientLimiter
	// writes is the transaction path SQL tools and bulk calls run on. Its Available says whether this server can.
	writes func() *txwrite.Executor
	// adminConfig is the admin config the last push recorded, or nil when there is none to read. The models
	// answer takes the shape of rich text and blocks fields from it.
	adminConfig func(context.Context) []byte
	// shapes keeps the parsed reading of that config until a push changes it.
	shapes *proxy.FieldShapeCache
	now    func() time.Time
	// cfg and inProcessDeno resolve where a function tool is sent, as the invocation proxy does.
	cfg           *config.Config
	inProcessDeno bool
	// handlers says which functions work a queue, which no tool may call.
	handlers *schedules.Service
	// toolHTTP calls function tools, which are never followed through a redirect.
	toolHTTP *http.Client
	// line is where a call waits its turn before it is run.
	line callLine
	// capsTold holds the project caps already logged as lower here than asked.
	capsTold sync.Map
	// bodies is the memory the bodies of calls, running and waiting, may take.
	bodies *bodybudget.Budget
	// functionBodies is the room for bodies that functions send and that wait for a turn. It is apart from
	// bodies: a function's own call holds some of that, so waiting for more of it could never end.
	functionBodies waitingRoom
}

func newAppMCP(d *Deps) *appMCP {
	return (&appMCP{
		secret:        d.Config.JWTSecret,
		verify:        d.Config.JWTSecrets(),
		wantAud:       d.Config.JWTAud,
		issuer:        d.MCPIssuer,
		anonKey:       strings.TrimSpace(d.Config.AnonKey),
		proofKey:      d.Config.MCPGatewayKey.Reveal(),
		replay:        mcpproof.NewReplayCache(0),
		origins:       origins.Set(d.MCPHosts, issuerOrigin(d.MCPIssuer)),
		appOrigins:    customhost.Origins(d.MCPHosts, d.MCPIssuer),
		manifestFor:   d.ManifestFor,
		restSchema:    d.RestSchema,
		sessions:      d.Studio.SessionCheck,
		keys:          d.MCPKeys,
		switches:      apiconfig.NewLastKnownMCPSwitch(d.MCPSwitch),
		tenantOf:      tenantOf(d.Config),
		keyLimit:      newClientLimiter(keyExchangeBurst, keyExchangeRefill),
		writes:        d.txExecutor,
		adminConfig:   newAdminConfigSource(d).read,
		shapes:        &proxy.FieldShapeCache{},
		now:           time.Now,
		cfg:           d.Config,
		inProcessDeno: d.Deno != nil,
		handlers:      d.Schedules,
		toolHTTP:      newToolHTTPClient(),
	}).withLimits()
}

// withLimits sets how many calls run and wait, and how much memory their bodies may take.
func (a *appMCP) withLimits() *appMCP {
	a.line = newCallLine(a.cfg)
	a.bodies = newAppBodies(memlimit.Container())
	a.functionBodies = newWaitingRoom(a.bodies.Limits().Size)
	return a
}

func tenantOf(c *config.Config) func(*http.Request) string {
	return func(r *http.Request) string {
		return restcache.TenantRef(r, c.ManagedProjectRef, c.VerifiesTenantHeader())
	}
}

// appCaller is a verified app-resource token.
type appCaller struct {
	claims   jwt.MapClaims
	sub      string
	email    string
	clientID string
	scopes   []string
	exp      time.Time
}

// app is the manifest's app MCP section when it is on, with the runtime switch laid over it. Every
// read of the section for the app MCP comes through here, so the gateway's exposure checks and
// /app-mcp/models cannot disagree about what is switched off.
func (a *appMCP) app(r *http.Request) (*proxy.AppMCP, bool) {
	m := a.manifestFor(r)
	if m == nil || m.MCPApp == nil || !m.MCPApp.Enabled {
		return nil, false
	}
	app, err := apiconfig.Overlay(r.Context(), a.switches, a.tenantOf(r), m.MCPApp)
	if err != nil {
		logrus.WithError(err).Warn("app MCP: runtime switch unreadable, serving nothing")
	}
	return app, true
}

// authenticate verifies the bearer: signature, expiry, issuer, audience and subject, then the session
// it was issued for. A token with no session must be one exchanged from an API key, which has none
// to check; a user token with its session_id stripped is not.
func (a *appMCP) authenticate(r *http.Request, bearer string) (appCaller, *appRefusal) {
	signed, ref := a.signed(r, bearer)
	if ref != nil {
		return appCaller{}, ref
	}
	claims := signed.claims
	if ref := a.checkSession(r.Context(), claims); ref != nil {
		return appCaller{}, ref
	}
	email, _ := claims["email"].(string)
	clientID, _ := claims["client_id"].(string)
	return appCaller{claims: claims, sub: signed.sub, email: email, clientID: clientID, scopes: scopesOf(claims), exp: signed.exp}, nil
}

// signedBearer is a bearer the project signed for the app MCP, by signature and claims alone: whether its
// session still stands is not in it.
type signedBearer struct {
	bearer string
	claims jwt.MapClaims
	sub    string
	exp    time.Time
}

type signedBearerKey struct{}

// signed checks a bearer's signature and claims, or goes by the check this request has already had
// (holdBody), for as long as the token is in force.
func (a *appMCP) signed(r *http.Request, bearer string) (*signedBearer, *appRefusal) {
	if s, _ := r.Context().Value(signedBearerKey{}).(*signedBearer); s != nil && s.bearer == bearer && a.now().Before(s.exp) {
		return s, nil
	}
	return a.checkSigned(bearer)
}

func (a *appMCP) checkSigned(bearer string) (*signedBearer, *appRefusal) {
	claims := jwt.MapClaims{}
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(a.now),
	}
	if a.issuer != "" {
		opts = append(opts, jwt.WithIssuer(a.issuer))
	}
	err := a.verify.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.NewParser(opts...).ParseWithClaims(bearer, claims, func(*jwt.Token) (any, error) { return []byte(secret), nil })
		return err
	})
	if err != nil || resourceIn(claims, a.origins) != resourceApp {
		return nil, unauthorized("The token is not valid for the app MCP")
	}
	sub, _ := claims["sub"].(string)
	if strings.TrimSpace(sub) == "" {
		return nil, unauthorized("The token has no subject")
	}
	exp, _ := claims.GetExpirationTime()
	return &signedBearer{bearer: bearer, claims: claims, sub: sub, exp: exp.Time}, nil
}

func (a *appMCP) checkSession(ctx context.Context, claims jwt.MapClaims) *appRefusal {
	sessionID, _ := claims["session_id"].(string)
	if strings.TrimSpace(sessionID) == "" {
		clientID, _ := claims["client_id"].(string)
		if id, ok := strings.CutPrefix(clientID, apiKeyClientPrefix); ok && id != "" {
			return nil
		}
		return unauthorized("The token has no session")
	}
	if a.sessions == nil {
		return &appRefusal{status: http.StatusServiceUnavailable, code: "session_unavailable"}
	}
	switch err := a.sessions(ctx, sessionID); {
	case err == nil:
		return nil
	case errors.Is(err, studioauth.ErrSessionEnded):
		return unauthorized("Session ended: sign in again")
	default:
		return &appRefusal{status: http.StatusServiceUnavailable, code: "session_unavailable"}
	}
}

// scopesOf is the MCP scopes a token holds, in the order it lists them. A token with none is a read token.
func scopesOf(claims jwt.MapClaims) []string {
	raw, _ := claims["scope"].(string)
	var scopes []string
	for _, s := range strings.Fields(raw) {
		if (s == scopeRead || s == scopeWrite) && !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	if len(scopes) == 0 {
		return []string{scopeRead}
	}
	return scopes
}

func unauthorized(message string) *appRefusal {
	return &appRefusal{status: http.StatusUnauthorized, code: "invalid_token", message: message}
}

// serveData is one app MCP call to /rest/v1: verified, checked against what the developer exposed, and
// forwarded to the data API under a token minted for the end user alone. It takes its turn on the way, at
// PostgREST's door (dataInTurn).
func (a *appMCP) serveData(w http.ResponseWriter, r *http.Request, bearer string, next http.Handler) {
	app, on := a.app(r)
	if !on {
		writeAppOff(w)
		return
	}
	caller, ref := a.authenticate(r, bearer)
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	call, ref := checkAppData(r, app, a.restSchema(r), caller.scopes)
	if ref != nil {
		writeAppRefusal(w, ref)
		return
	}
	forwarded, err := a.forward(r, caller, call)
	if err != nil {
		writeMintFailure(w, err)
		return
	}
	waiting := &waitingData{app: a, caller: caller, call: call, from: r, wait: waitLeft(r)}
	next.ServeHTTP(w, forwarded.WithContext(context.WithValue(forwarded.Context(), waitingDataKey{}, waiting)))
}

// writeMintFailure answers a call whose token could not be minted: a caller whose role may not use the
// app MCP is refused, and anything else is the gateway failing to sign, which no caller can fix.
func writeMintFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, studioauth.ErrAppMCPRole) {
		writeAppRefusal(w, &appRefusal{status: http.StatusForbidden, code: "role_not_allowed"})
		return
	}
	utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "mint_failed"})
}

// forward is r as PostgREST is to receive it: the minted token in place of the caller's, the MCP
// markers set, and nothing that identified the caller to the MCP left in the headers.
func (a *appMCP) forward(r *http.Request, caller appCaller, call *dataCall) (*http.Request, error) {
	token, err := studioauth.MintAppMCPUserToken(a.secret, a.wantAud, caller.claims, a.now())
	if err != nil {
		return nil, err
	}
	return a.forwardWith(r, token, caller, call), nil
}

// forwardWith is forward with the token already minted.
func (a *appMCP) forwardWith(r *http.Request, token string, caller appCaller, call *dataCall) *http.Request {
	out := r.Clone(r.Context())
	out.Header.Set("Authorization", "Bearer "+token)
	if a.anonKey != "" {
		out.Header.Set("apikey", a.anonKey)
	} else {
		out.Header.Del("apikey")
	}
	for _, h := range []string{mcpproof.Header, "X-Supatype-Acting-Mode", proxy.AppMCPLineWaitHeader} {
		out.Header.Del(h)
	}
	out.Header.Set(viaHeader, viaMCP)
	out.Header.Set(mcpClientHeader, caller.clientID)
	if call.addSelect != "" {
		out.URL.RawQuery = joinQuery(out.URL.RawQuery, "select="+url.QueryEscape(call.addSelect))
	}
	if call.body != nil {
		out.Body = io.NopCloser(bytes.NewReader(call.body))
		out.ContentLength = int64(len(call.body))
		out.Header.Set("Content-Length", strconv.Itoa(len(call.body)))
	}
	return out
}

func joinQuery(existing, added string) string {
	if existing == "" {
		return added
	}
	return existing + "&" + added
}

// proofValid reports whether r carries the MCP's proof for exactly this call, for a route that takes no
// bearer and so is not judged by the audience guard.
func (a *appMCP) proofValid(r *http.Request) bool {
	return mcpproof.VerifyRequest(a.replay, a.proofKey, r, r.Header.Get(modes.TenantHeader), bearerToken(r), a.now())
}

// refuseProof answers a call to a proof-only route whose proof did not verify, telling the caller which
// tenant key version this gateway holds when the call carried a proof.
func (a *appMCP) refuseProof(w http.ResponseWriter, r *http.Request) {
	version := 1
	if a.cfg != nil {
		version = a.cfg.KeyVersion()
	}
	refusedProof(w, r, version)
	writeAppRefusal(w, unauthorized("The app MCP's proof is required"))
}

func writeAppOff(w http.ResponseWriter) { writeAppRefusal(w, appOff()) }

func appOff() *appRefusal { return &appRefusal{status: http.StatusNotFound, code: "app_mcp_off"} }

// refusalBody is a refusal as the MCP reads it.
type refusalBody struct {
	Error   string `json:"error"`
	Column  string `json:"column,omitempty"`
	Message string `json:"message,omitempty"`
	// BeforeHookRan says that the write did not happen, but the hook that runs before it did.
	BeforeHookRan bool `json:"before_hook_ran,omitempty"`
}

// hookRanText is said of a write that was refused after its before hook.
const hookRanText = "The write was not made, but the app's before hook for it had already run, and it will run again if the call is sent again"

// writeAppRefusal answers a refused app MCP call. insufficient_scope carries the step-up challenge the
// MCP specification gives a client (a 403 naming the scope it would need).
func writeAppRefusal(w http.ResponseWriter, ref *appRefusal) {
	switch ref.code {
	case "insufficient_scope":
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+ref.scope+`"`)
	case "invalid_token":
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	}
	body := refusalBody{Error: ref.code, Column: ref.column, Message: ref.message, BeforeHookRan: ref.hookRan}
	if ref.hookRan {
		body.Message = strings.TrimPrefix(body.Message+". "+hookRanText, ". ")
	}
	utilities.WriteJSON(w, ref.status, body)
}

// adminConfigSource reads the admin config for the models answer. The database copy comes through the
// loader Studio's admission already caches, so there is one cached reader over the stored config, and
// what it resolves, file fallback included, is kept for a few seconds too. A config that cannot be
// read is nil: the models are then described as before, which is better than an answer that fails.
type adminConfigSource struct {
	stored studioauth.StoredAdminConfig
	path   string
	now    func() time.Time

	mu     sync.Mutex
	body   []byte
	loaded time.Time
}

func newAdminConfigSource(d *Deps) *adminConfigSource {
	return &adminConfigSource{stored: d.Studio.StoredAdminConfig, path: d.Config.AdminConfigPath, now: time.Now}
}

func (s *adminConfigSource) read(ctx context.Context) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded.IsZero() && s.now().Sub(s.loaded) < adminConfigCacheTTL {
		return s.body
	}
	body, err := studioauth.ResolveAdminConfig(ctx, s.stored, s.path)
	if err != nil {
		body = nil
	}
	s.body, s.loaded = body, s.now()
	return s.body
}
