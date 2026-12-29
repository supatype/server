package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/utilities"
	"golang.org/x/oauth2"
)

// maxProviderResponseBytes caps every response from an identity provider.
const maxProviderResponseBytes = 1 << 20

var errProviderResponseTooLarge = errors.New("provider response is too large")

// newProviderTransport is the guarded transport used for runtime OIDC/OAuth
// calls. Tests replace it to reach loopback httptest servers.
var newProviderTransport = func(timeout time.Duration) http.RoundTripper {
	return &providerTransport{base: cimd.NewGuardedTransport(timeout)}
}

func newProviderHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: newProviderTransport(timeout),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func withProviderClient(ctx context.Context, timeout time.Duration) context.Context {
	// A caller that supplied its own client (tests, or a caller with a special
	// network path) keeps it; otherwise install the guarded client.
	if ctx.Value(oauth2.HTTPClient) != nil {
		return ctx
	}
	return oidc.ClientContext(ctx, newProviderHTTPClient(timeout))
}

// SetTransportForTest replaces the provider HTTP transport. Tests outside this
// package use it so httptest servers on loopback remain reachable; production
// never calls it.
func SetTransportForTest(rt http.RoundTripper) {
	newProviderTransport = func(time.Duration) http.RoundTripper { return rt }
}

// WithDevModeClient returns ctx carrying an unguarded HTTP client for local
// identity providers in dev mode. Callers use it only when the server runs in
// dev mode; production keeps the guarded transport.
func WithDevModeClient(ctx context.Context) context.Context {
	if ctx.Value(oauth2.HTTPClient) != nil {
		return ctx
	}
	return oidc.ClientContext(ctx, &http.Client{Timeout: defaultTimeout})
}

// providerTransport enforces https and a public address for every request,
// revalidates the URL at request time, and caps the response body.
type providerTransport struct {
	base http.RoundTripper
}

func (t *providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, errors.New("provider request has no URL")
	}
	if err := utilities.ValidateOAuthURL(req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.Body != nil {
		resp.Body = &cappedBody{rc: resp.Body, limit: maxProviderResponseBytes}
	}
	return resp, nil
}

type cappedBody struct {
	rc       io.ReadCloser
	limit    int64
	read     int64
	exceeded bool
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.exceeded {
		return 0, errProviderResponseTooLarge
	}
	if b.read >= b.limit {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, errProviderResponseTooLarge
		}
		return 0, err
	}
	remaining := b.limit - b.read
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	return n, err
}

func (b *cappedBody) Close() error {
	return b.rc.Close()
}
