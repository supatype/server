package auth

import (
	"net/http"

	"github.com/supatype/server/internal/auth/hooks/hookshttp"
	"github.com/supatype/server/internal/auth/provider"
)

// The auth suite serves provider and hook endpoints from loopback httptest
// servers and intercepts hook requests with gock, so its tests use the default
// transport instead of the production SSRF guard. The guard itself is covered by
// the hookshttp and provider package tests, which do not call these hooks.
func init() {
	provider.SetTransportForTest(http.DefaultTransport)
	hookshttp.AllowDefaultTransportForTest()
}
