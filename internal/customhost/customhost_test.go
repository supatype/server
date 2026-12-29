package customhost

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

const platform = "https://abc.supatype.test"

func arrivingOn(host, forwarded string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://gateway.internal/", nil)
	r.Host = host
	if forwarded != "" {
		r.Header.Set("X-Forwarded-Host", forwarded)
	}
	return r
}

func TestOriginsAreTheAppResourcesBesideThePlatformHost(t *testing.T) {
	got := Origins([]string{
		platform + "/mcp", platform + "/mcp/v1", "https://App.Example:443/mcp/v1/", "https://app.example/mcp/v1",
		"https://studio-only.example/mcp", "http://plain.example/mcp/v1", "not a url", "https://b.example/mcp/v1",
	}, platform+"/auth/v1")
	require.Equal(t, []string{"https://app.example", "https://b.example"}, got)
	require.Empty(t, Origins(nil, ""))
}

func TestOriginOfARequest(t *testing.T) {
	allowed := []string{"https://app.example", "https://b.example"}
	for _, tc := range []struct{ name, host, forwarded, want string }{
		{"the forwarded host", "gateway.internal", "app.example", "https://app.example"},
		{"in any case, with the default port", "gateway.internal", "B.Example:443", "https://b.example"},
		{"the first of a list", "gateway.internal", "b.example, app.example", "https://b.example"},
		{"the request's own host with nothing forwarded", "app.example", "", "https://app.example"},
		{"the forwarded host wins", "app.example", "abc.supatype.test", ""},
		{"a host that is not the project's", "gateway.internal", "evil.example", ""},
		{"a host that carries more than a host", "gateway.internal", "x@app.example/", ""},
		{"no host", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Origin(arrivingOn(tc.host, tc.forwarded), allowed))
		})
	}
	require.Empty(t, Origin(arrivingOn("app.example", ""), nil))
}

func TestIssuerIsTheAuthServerOnTheOrigin(t *testing.T) {
	require.Equal(t, "https://app.example/auth/v1", Issuer("https://app.example"))
}
