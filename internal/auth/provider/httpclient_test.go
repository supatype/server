package provider

import (
	"net/http"
	"testing"
	"time"
)

// allowLoopbackProviderHTTPForTest replaces the guarded transport with the
// default transport for tests that run httptest servers on loopback.
func allowLoopbackProviderHTTPForTest(t *testing.T) {
	t.Helper()
	previous := newProviderTransport
	newProviderTransport = func(time.Duration) http.RoundTripper {
		return http.DefaultTransport
	}
	t.Cleanup(func() {
		newProviderTransport = previous
	})
}
