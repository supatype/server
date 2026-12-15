package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/supatype/server/internal/modes"
)

// Defaults for HTTPUpstream: a call that takes longer than this is stuck, and a
// body larger than this is more than an agent can usefully read.
const (
	DefaultUpstreamTimeout = 15 * time.Second
	DefaultMaxBody         = 4 << 20
)

// actingModeHeader is how the gateway's Studio proxy is told whose authority the
// call runs with.
const actingModeHeader = "X-Supatype-Acting-Mode"

// UpstreamRequest is one call to a project's gateway on behalf of a caller. It
// carries the caller's own bearer token, never a service credential: the gateway
// verifies it against that project's secret, which is what keeps one project's
// token from working on another.
type UpstreamRequest struct {
	// Gateway is the project's gateway, from the project the caller verified
	// against. It never comes from the request's Host or body.
	Gateway string
	// TenantHeaders are the Kong tenant headers, sent as received so the
	// gateway accepts the call as one for its own tenant.
	TenantHeaders http.Header
	// Token is the caller's bearer token, forwarded as received.
	Token string
	// ActingMode is the X-Supatype-Acting-Mode to send, as ResolveActingMode
	// decided it (studioauth.ModeStudio or studioauth.ModeElevated). Empty sends
	// no header, for a route that is not the Studio proxy.
	ActingMode string
	Method     string
	// ProveWithoutToken signs the call although it carries no bearer token, for the one gateway route
	// that takes none (the app MCP key exchange). The proof then binds an empty token.
	ProveWithoutToken bool
	// Path is the path on the gateway, with its query string if it has one.
	Path string
	Body []byte
	// Header holds extra headers for this one request, such as Prefer and the
	// PostgREST schema profiles.
	Header http.Header
}

// UpstreamResponse is what the gateway answered.
type UpstreamResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// Upstream sends a request to a project's gateway.
type Upstream interface {
	Do(ctx context.Context, req UpstreamRequest) (UpstreamResponse, error)
}

// ErrResponseTooLarge is returned when the gateway's answer is over the cap.
var ErrResponseTooLarge = errors.New("the gateway's response is larger than this service reads")

var errNoGateway = errors.New("no gateway to send the call to")

// HTTPUpstream is the Upstream that talks to a project's gateway over HTTP.
type HTTPUpstream struct {
	// Client defaults to a plain http.Client.
	Client *http.Client
	// Timeout bounds one call. Zero means DefaultUpstreamTimeout.
	Timeout time.Duration
	// MaxBody bounds the response body. Zero means DefaultMaxBody.
	MaxBody int64
	// Paused is asked when the gateway refuses a connection: only a project it
	// reports paused is told as paused. Set it where projects can be paused
	// (Supatype Cloud). Nil, as on self-host, never says paused.
	Paused PausedChecker
	// Keys gives the MCP gateway key each call is proved with (gateway_proof.go). Nil sends no
	// proof, and the gateway then refuses every MCP token.
	Keys GatewayKeys
}

// Do sends the request and reads the whole response, up to the cap. When the gateway refuses the call's
// proof and names a higher key version than the call was proved at, Do remembers it and sends the call
// once more with the same body bytes and a proof for that version. It never sends a third time.
func (u HTTPUpstream) Do(ctx context.Context, req UpstreamRequest) (UpstreamResponse, error) {
	resp, proved, err := u.attempt(ctx, req, 0)
	if err != nil {
		return resp, err
	}
	next, retry := newerKeyVersion(resp, proved.version)
	if !retry {
		return resp, nil
	}
	if vk, ok := u.Keys.(VersionedGatewayKeys); ok {
		vk.Learn(proved.tenant, next)
	}
	resp, _, err = u.attempt(ctx, req, next)
	return resp, err
}

// provedAt is the key version a call was proved at (0 when it has no versioned proof) and the tenant it names.
type provedAt struct {
	version int
	tenant  string
}

// attempt sends req once, proved at version (0 for the version known), and says what it proved at.
func (u HTTPUpstream) attempt(ctx context.Context, req UpstreamRequest, version int) (UpstreamResponse, provedAt, error) {
	timeout := u.Timeout
	if timeout <= 0 {
		timeout = DefaultUpstreamTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hreq, err := newGatewayRequest(ctx, req)
	if err != nil {
		return UpstreamResponse{}, provedAt{}, err
	}
	proved := provedAt{tenant: hreq.Header.Get(modes.TenantHeader)}
	proved.version = signGatewayRequest(hreq, u.Keys, proofInput{token: req.Token, body: req.Body, withoutToken: req.ProveWithoutToken, now: time.Now()}, version)
	client := u.Client
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return UpstreamResponse{}, proved, fmt.Errorf("%w: %v", u.dialFailure(ctx, req, err), err)
	}
	defer resp.Body.Close()

	body, err := ReadCapped(resp.Body, u.maxBody())
	if err != nil {
		return UpstreamResponse{}, proved, err
	}
	return UpstreamResponse{Status: resp.StatusCode, Header: resp.Header, Body: body}, proved, nil
}

func newGatewayRequest(ctx context.Context, req UpstreamRequest) (*http.Request, error) {
	if req.Gateway == "" {
		return nil, errNoGateway
	}
	var body io.Reader
	if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}
	target := strings.TrimRight(req.Gateway, "/") + req.Path
	hreq, err := http.NewRequestWithContext(ctx, req.Method, target, body)
	if err != nil {
		return nil, fmt.Errorf("build the gateway request: %w", err)
	}
	setGatewayHeaders(hreq.Header, req, body != nil)
	return hreq, nil
}

// setGatewayHeaders writes the per-call headers first and the ones this service
// owns last, so a per-call header can never replace the token, the acting mode
// or a tenant header.
func setGatewayHeaders(h http.Header, req UpstreamRequest, hasBody bool) {
	for k, vs := range req.Header {
		for _, v := range vs {
			h.Add(k, v)
		}
	}
	if hasBody {
		h.Set("Content-Type", "application/json")
	}
	h.Set("Accept", "application/json")
	for k := range req.TenantHeaders {
		h.Set(k, req.TenantHeaders.Get(k))
	}
	if req.Token != "" {
		h.Set("Authorization", "Bearer "+req.Token)
	}
	if req.ActingMode != "" {
		h.Set(actingModeHeader, req.ActingMode)
	}
}

func (u HTTPUpstream) maxBody() int64 {
	if u.MaxBody <= 0 {
		return DefaultMaxBody
	}
	return u.MaxBody
}

// ReadCapped reads at most limit bytes and fails with ErrResponseTooLarge when there is more, so an
// oversized answer is an error and never a silently cut one.
func ReadCapped(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read the response: %w", err)
	}
	if int64(len(b)) > limit {
		return nil, ErrResponseTooLarge
	}
	return b, nil
}
