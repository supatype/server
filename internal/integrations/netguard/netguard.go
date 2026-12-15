// Package netguard is the address guard for every outbound call to an integration's service
// (decision 24). The guard is the server's one address policy (cimd.NewGuardedTransport): a call
// connects only to public addresses, judged at dial time on the address actually used, after name
// resolution, so a redirect or a name that resolves differently cannot lead past it. Self-host may
// turn it off for a service on its own network.
package netguard

import (
	"net/http"
	"time"

	"github.com/supatype/server/internal/cimd"
)

// Transport is the transport for calls to an integration. With allowPrivate false it refuses
// private, loopback, link-local and other non-public addresses. With allowPrivate true the guard is
// off and it returns nil, which an http.Client reads as the standard transport.
func Transport(timeout time.Duration, allowPrivate bool) http.RoundTripper {
	if allowPrivate {
		return nil
	}
	return cimd.NewGuardedTransport(timeout)
}

// Client is a client over Transport that never follows a redirect, for a call that carries a
// secret: the answer is the redirect itself and nothing is forwarded.
func Client(timeout time.Duration, allowPrivate bool) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     Transport(timeout, allowPrivate),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
