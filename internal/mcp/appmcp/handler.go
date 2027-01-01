package appmcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/customhost"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/memlimit"
)

// Where the app MCP is served. The Studio MCP keeps /mcp, so the two are separate token audiences.
const (
	// Path is the Streamable HTTP endpoint, versioned like /rest/v1.
	Path = "/mcp/v1"
	// MetadataPath is the RFC 9728 Protected Resource Metadata of the app resource.
	MetadataPath = "/.well-known/oauth-protected-resource/mcp/v1"
)

// Deps is everything the handler is built from. Every outside dependency is an interface, so the
// handler runs under test with fakes. None of them holds a project secret.
type Deps struct {
	Tenancy mcpserver.Tenancy
	// Verify makes the short calls made before every request (verify, models, key exchange). An
	// HTTPUpstream with a short timeout and a small body cap is right.
	Verify mcpserver.Upstream
	// Data makes every call a tool makes.
	Data  mcpserver.Upstream
	Audit mcpserver.Auditor
	// Usage meters tool calls on the app surface. Nil meters nothing.
	Usage mcpserver.SurfaceCounter
	// Limits are the defaults for a project that sets none of its own.
	Limits Limits
	// Ceilings are the most any project may set. A zero field means no ceiling.
	Ceilings Limits
	// Line bounds the calls open to a gateway that keeps a line. Zero is DefaultLineCaps.
	Line LineCaps
	// LineWait is how long the timeout of Data allows a call to wait for its turn at the gateway, on top of
	// the work. A request that waits here for room waits out of the same time. The gateway is told what is
	// left, and keeps a call no longer than that. Zero says nothing, and lets no request wait.
	LineWait time.Duration
	// Bodies is the memory requests may take. Nil is DefaultBodies for this container.
	Bodies *bodybudget.Budget
	// Log receives the line written once per project held at a ceiling. Nil is the standard logger.
	Log   logrus.FieldLogger
	Clock func() time.Time
	// Keys gives the tenant's gateway key, which list cursors are signed with (derived, never used as is).
	// Nil leaves cursor paging off: a list still answers, and a cursor is refused.
	Keys mcpserver.GatewayKeys
	// VerifyTTL and ModelsTTL default to the Studio MCP's.
	VerifyTTL time.Duration
	ModelsTTL time.Duration
}

// modelsKey is whose manifest an entry is: the gateway admitted this token, so one caller's entry
// never serves another. Only a hash of the token is held.
type modelsKey struct {
	tenant  mcpserver.Tenant
	gateway string
	token   [32]byte
}

type endpoint struct {
	d         Deps
	gw        gatewayClient
	verifier  *mcpserver.CachingVerifier
	keys      *keyExchanger
	manifests *mcpserver.TTLCache[modelsKey, Manifest]
	about     *aboutSource
	modelsTTL time.Duration
	tools     toolSet
	policy    *limitPolicy
	mcp       http.Handler
}

// served is what an admitted request carries to the server that answers it.
type served struct {
	caller   mcpserver.Caller
	manifest Manifest
	caps     Limits
	// lineWait is what is left of the wait a call is allowed, once its request had its room.
	lineWait time.Duration
	off      bool
}

type servedKey struct{}

// Handler assembles the app MCP: the Streamable HTTP endpoint behind bearer authentication, and
// its Protected Resource Metadata. It does not serve /health, which the Studio handler does.
func Handler(d Deps) (http.Handler, error) {
	if d.Tenancy == nil || d.Verify == nil || d.Data == nil || d.Audit == nil {
		return nil, errors.New("appmcp: Tenancy, Verify, Data and Audit are required")
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.ModelsTTL <= 0 {
		d.ModelsTTL = mcpserver.DefaultModelsTTL
	}
	if d.Bodies == nil {
		d.Bodies = DefaultBodies(memlimit.Container())
	}
	gw := gatewayClient{verify: d.Verify, data: d.Data}
	e := &endpoint{
		d: d, gw: gw, keys: newKeyExchanger(d.Verify, d.Clock), modelsTTL: d.ModelsTTL,
		verifier:  mcpserver.NewCachingVerifier(gw, d.VerifyTTL, d.Clock),
		manifests: mcpserver.NewTTLCache[modelsKey, Manifest](1024, d.Clock),
		about:     newAboutSource(d.Verify, d.Clock),
		tools:     toolSet{gw: gw, audit: d.Audit, usage: d.Usage, clock: d.Clock, limits: newCallLimits(), keys: d.Keys},
		policy:    newLimitPolicy(d.Limits, d.Ceilings, d.Line, d.Log),
	}
	e.mcp = sdk.NewStreamableHTTPHandler(e.serverFor, &sdk.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: maxRequestBody})
	mux := http.NewServeMux()
	mux.Handle(Path, e)
	mux.Handle(MetadataPath, http.HandlerFunc(e.metadata))
	mux.Handle(MetadataPath+"/{$}", http.HandlerFunc(e.metadata))
	return mux, nil
}

func sha256Of(s string) [32]byte { return sha256.Sum256([]byte(s)) }

func appResource(p mcpserver.Project) string { return p.Origin + Path }

// issuerOf is the project's own supatype-auth, the only issuer accepted.
func issuerOf(p mcpserver.Project) string { return p.Issuer }

// metadataURL is the Protected Resource Metadata URL of the app resource, as RFC 9728 section 3.1
// builds it: the well-known segment goes between the host and the resource's own path.
func metadataURL(p mcpserver.Project) string { return p.Origin + MetadataPath }

// metadata serves the app resource's metadata. Public, from the tenant header and no token: it
// names only URLs built from the project's reference.
func (e *endpoint) metadata(w http.ResponseWriter, r *http.Request) {
	p, err := e.d.Tenancy.Project(r)
	if err != nil {
		mcpserver.WriteJSONError(w, http.StatusBadRequest, "bad_tenant", err.Error())
		return
	}
	known := e.about.of(r, p)
	auth.ProtectedResourceMetadataHandler(ProtectedResourceMetadata(p, known.name, signInAt(p, known))).ServeHTTP(w, r)
}

// signInAt is the issuer a client is sent to: the project's auth server on the custom domain the request
// arrived on, once the project's server answers as one there, else the project's own. Tokens carry the
// project's own issuer either way (issuerOf).
func signInAt(p mcpserver.Project, known about) string {
	if known.signInOnOrigin && !p.OnPlatformHost() {
		return customhost.Issuer(p.Origin)
	}
	return issuerOf(p)
}

// ProtectedResourceMetadata is the document RFC 9728 has a client fetch to learn the app resource,
// the issuer to sign in at and the scopes to ask for. The authorization server accepts exactly these
// scopes for the app resource, so a client that asks for what this lists is not refused.
func ProtectedResourceMetadata(p mcpserver.Project, name, issuer string) *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               appResource(p),
		AuthorizationServers:   []string{issuer},
		ScopesSupported:        Scopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           name,
	}
}

// Scopes are the scopes the app MCP advertises and its 401 challenge names.
func Scopes() []string { return []string{ScopeRead, ScopeWrite} }

// ServeHTTP is the protected endpoint. Stateless: every request is verified and gets a server built
// for that caller, so a scope change shows in tools/list on the next call and no session outlives
// the token that opened it.
//
// The order keeps projects apart, as on the Studio MCP: the project a request claims is only read
// (string work), the token's claims are checked against it (no call), and then the project's own
// gateway verifies the token and the Kong tenant signature. An API key is the one thing that needs
// a gateway call first, to be exchanged for a token, and the gateway checks the Kong signature on it.
func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := e.d.Tenancy.Project(r)
	if err != nil {
		mcpserver.WriteJSONError(w, http.StatusBadRequest, "bad_tenant", err.Error())
		return
	}
	r, ok := e.exchangeKey(w, r, p)
	if !ok {
		return
	}
	bearer := auth.RequireBearerToken(e.claimsVerifier(p), &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL(p), ClockSkew: mcpserver.ClockSkew,
	})(http.HandlerFunc(e.admitted))
	mcpserver.NameScopesInChallenge(Scopes(), bearer).ServeHTTP(w, r)
}

// bearerOf reads a bearer token from the Authorization header.
func bearerOf(r *http.Request) string {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// exchangeKey swaps an API key in the Authorization header for the token the gateway exchanges it
// for, so everything after this sees an ordinary token. It answers the request itself when the key
// is refused or the gateway cannot say.
func (e *endpoint) exchangeKey(w http.ResponseWriter, r *http.Request, p mcpserver.Project) (*http.Request, bool) {
	bearer := bearerOf(r)
	if !isAPIKey(bearer) {
		return r, true
	}
	id := mcpserver.Identity{Project: p, TenantHeaders: mcpserver.TenantHeadersFor(p, r), Surface: mcpserver.SurfaceApp, ClientIP: clientIPOf(r)}
	tok, err := e.keys.exchange(r.Context(), id, bearer)
	if err != nil {
		writeRefusal(w, p, err)
		return r, false
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return r, true
}

const identityExtra = "identity"

// claimsVerifier is the bearer check for one project. It reads the token's claims without checking
// the signature, which is the gateway's job, and refuses a token that was not issued for the app
// resource by this project's auth (RFC 8707) or has expired: a Studio MCP token names a different
// resource and is refused here. It makes no call, so it is safe on a project claim nobody has
// verified yet. A refusal is a 401 with the metadata challenge.
func (e *endpoint) claimsVerifier(p mcpserver.Project) auth.TokenVerifier {
	return func(_ context.Context, raw string, req *http.Request) (*auth.TokenInfo, error) {
		claims, err := e.checkClaims(raw, p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		id := mcpserver.Identity{
			Project: p, Sub: claims.Subject, ClientID: claims.ClientID, Token: raw, Surface: mcpserver.SurfaceApp,
			TenantHeaders: mcpserver.TenantHeadersFor(p, req), Expires: claims.ExpiresAt.Time,
		}
		return &auth.TokenInfo{
			Expiration: claims.ExpiresAt.Time, UserID: claims.Subject, Extra: map[string]any{identityExtra: id},
		}, nil
	}
}

func (e *endpoint) checkClaims(raw string, p mcpserver.Project) (*mcpserver.AccessClaims, error) {
	if !p.OwnsOrigin() {
		return nil, errors.New("the request host is not one of the project's hosts")
	}
	return mcpserver.CheckAccessClaims(raw, appResource(p), issuerOf(p), e.d.Clock())
}

// admitted runs for a request whose token passed the claims check: the gateway verifies the
// caller, the manifest says what to serve, and the streamable handler answers.
func (e *endpoint) admitted(w http.ResponseWriter, r *http.Request) {
	info := auth.TokenInfoFromContext(r.Context())
	id, ok := info.Extra[identityExtra].(mcpserver.Identity)
	if !ok {
		mcpserver.WriteJSONError(w, http.StatusUnauthorized, "unauthenticated", "no verified identity")
		return
	}
	s, err := e.serve(r.Context(), id)
	if err != nil {
		writeRefusal(w, id.Project, err)
		return
	}
	left, release, ok := e.holdBody(w, r, id, s.caps)
	if !ok {
		return
	}
	defer release()
	s.lineWait = left
	e.mcp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), servedKey{}, s)))
}

// serve verifies the caller and reads the manifest. A project whose app MCP is off is served with
// no tools and a message, not refused, so a client learns why there is nothing to call.
func (e *endpoint) serve(ctx context.Context, id mcpserver.Identity) (served, error) {
	c, err := e.verifier.Verify(ctx, id)
	if errors.Is(err, ErrAppMCPOff) {
		return served{off: true}, nil
	}
	if err != nil {
		return served{}, err
	}
	mf, err := e.manifest(ctx, c)
	if errors.Is(err, ErrAppMCPOff) {
		return served{off: true}, nil
	}
	return served{caller: c, manifest: mf, caps: e.policy.forManifest(c.Tenant, mf)}, err
}

func (e *endpoint) manifest(ctx context.Context, c mcpserver.Caller) (Manifest, error) {
	key := modelsKey{tenant: c.Tenant, gateway: c.Gateway, token: sha256Of(c.Token)}
	if mf, ok := e.manifests.Get(key); ok {
		return mf, nil
	}
	mf, err := e.gw.manifest(ctx, c)
	if err == nil {
		mf.resolveNested()
		e.manifests.Put(key, mf, e.manifests.Now().Add(e.modelsTTL))
	}
	return mf, err
}

// serverFor builds the MCP server for the caller the gateway admitted. A request that carries
// nothing got past admitted by mistake, and gets no server.
func (e *endpoint) serverFor(r *http.Request) *sdk.Server {
	s, ok := r.Context().Value(servedKey{}).(served)
	if !ok {
		return nil
	}
	if s.off {
		return newOffServer()
	}
	ts := e.tools
	ts.caps, ts.gw.lineWait = s.caps, s.lineWait
	if s.manifest.Line.Kept() {
		ts.client = r.Context()
	}
	return newServer(ts, s.caller, s.manifest)
}

// writeRefusal answers a request the gateway did not admit. A refused token is a 401 with the
// metadata challenge, so the client signs in again; a paused or unreachable project is a 503 that
// says so; anything else is a 503.
func writeRefusal(w http.ResponseWriter, p mcpserver.Project, err error) {
	switch {
	case errors.Is(err, mcpserver.ErrTokenRefused):
		w.Header().Set("WWW-Authenticate", mcpserver.Challenge(metadataURL(p), Scopes()))
		mcpserver.WriteJSONError(w, http.StatusUnauthorized, "invalid_token", err.Error())
	case errors.Is(err, mcpserver.ErrProjectPaused):
		mcpserver.WriteJSONError(w, http.StatusServiceUnavailable, "project_paused", mcpserver.ErrProjectPaused.Error())
	case errors.Is(err, mcpserver.ErrGatewayUnreachable):
		mcpserver.WriteJSONError(w, http.StatusServiceUnavailable, "gateway_unreachable", mcpserver.ErrGatewayUnreachable.Error())
	default:
		mcpserver.WriteJSONError(w, http.StatusServiceUnavailable, "gateway_unavailable", mcpserver.ErrGatewayUnavailable.Error())
	}
}

// clientIPOf is the address of the client, as the proxy in front of the MCP saw it: the last valid
// entry of X-Forwarded-For, which is the one that proxy appended (the entries before it are whatever
// the client sent), else the connection's own address.
func clientIPOf(r *http.Request) string {
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if ip := net.ParseIP(strings.TrimSpace(parts[i])); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}
