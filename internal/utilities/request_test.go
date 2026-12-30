package utilities

import (
	"net/http"
	"net/http/httptest"
	tst "testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/stff"
)

func TestGetIPAddressWithSTFF(t *tst.T) {
	testCases := []struct {
		name       string
		remoteAddr string
		headerVal  string
		expAddr    string
	}{
		{
			name:       "ValidSTFF",
			remoteAddr: "60.60.60.60",
			headerVal:  "192.168.1.100",
			expAddr:    "192.168.1.100",
		},
		{
			name:       "MissingSTFF",
			remoteAddr: "60.60.60.60",
			headerVal:  "",
			expAddr:    "60.60.60.60",
		},
		{
			name:       "InvalidSTFF",
			remoteAddr: "60.60.60.60",
			headerVal:  "invalid",
			expAddr:    "60.60.60.60",
		},
	}

	config := conf.SecurityConfiguration{
		StForwardedForEnabled: true,
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *tst.T) {
			var handler http.HandlerFunc = func(rw http.ResponseWriter, r *http.Request) {
				obsAddr := GetIPAddress(r)
				require.Equal(t, tc.expAddr, obsAddr)
			}

			errCallback := func(r *http.Request, err error) {
			}

			middleware := stff.Middleware(&config, errCallback)

			wrappedHandler := middleware(handler)

			r := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)

			r.RemoteAddr = tc.remoteAddr

			if tc.headerVal != "" {
				r.Header.Set(stff.HeaderName, tc.headerVal)
			}

			wrappedHandler.ServeHTTP(nil, r)
		})

	}
}

func TestGetIPAddressWithXFF(t *tst.T) {
	examples := []func(r *http.Request) string{
		func(r *http.Request) string {
			r.Header = nil
			r.RemoteAddr = "127.0.0.1:8080"

			return "127.0.0.1"
		},

		func(r *http.Request) string {
			r.Header = nil
			r.RemoteAddr = "incorrect"

			return "incorrect"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"

			return "127.0.0.1"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "[::1]:8080"

			return "::1"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2,")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "127.0.0.2,127.0.0.3")

			return "127.0.0.2"
		},

		func(r *http.Request) string {
			r.Header = make(http.Header)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Add("X-Forwarded-For", "::1,127.0.0.2")

			return "::1"
		},
	}

	for _, example := range examples {
		req := &http.Request{}
		expected := example(req)

		require.Equal(t, GetIPAddress(req), expected)
	}
}

func TestGetReferrer(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL:      "https://example.com",
		URIAllowList: []string{"http://localhost:8000/*", "http://*.localhost:8000/*", "http://*:12345/*", "http://**:12345/*"},
		JWT: conf.JWTConfiguration{
			Secret: "testsecret",
		},
	}
	require.NoError(t, config.ApplyDefaults())
	cases := []struct {
		desc        string
		redirectURL string
		expected    string
	}{
		{
			desc:        "valid redirect url",
			redirectURL: "http://localhost:8000/path",
			expected:    "http://localhost:8000/path",
		},
		{
			desc:        "invalid redirect url",
			redirectURL: "http://localhost:3000",
			expected:    config.SiteURL,
		},
		{
			desc:        "no / separator",
			redirectURL: "http://localhost:8000",
			expected:    config.SiteURL,
		},
		{
			desc:        "* respects separator",
			redirectURL: "http://localhost:8000/path/to/page",
			expected:    config.SiteURL,
		},
		{
			desc:        "* respects parameters",
			redirectURL: "http://localhost:8000/path?param=1",
			expected:    "http://localhost:8000/path?param=1",
		},
		{
			desc:        "invalid redirect url due to decimal IP address",
			redirectURL: "http://123?.localhost:8000/path",
			expected:    config.SiteURL,
		},
		{
			desc:        "invalid redirect url due to IPv4 address",
			redirectURL: "http://123.123.123.123?localhost:8000/path",
			expected:    config.SiteURL,
		},
		{
			desc:        "invalid redirect url due to IPv6 address",
			redirectURL: "http://[65e7:9410:d8b6:e227:58cd:e55b:8fc0:206d]?localhost:8000/path",
			expected:    config.SiteURL,
		},
		{
			desc:        "invalid redirect url due to bad URL",
			redirectURL: "http://65e7:9410:d8b6:e227:58cd:e55b:8fc0:206d?localhost:8000/path",
			expected:    config.SiteURL,
		},
		{
			desc:        "valid loopback IPv4 address",
			redirectURL: "http://127.0.0.1:12345/path",
			expected:    "http://127.0.0.1:12345/path",
		},
		{
			desc:        "valid loopback IPv6 address",
			redirectURL: "http://[0:0:0:0:0:0:0:1]:12345/path",
			expected:    "http://[0:0:0:0:0:0:0:1]:12345/path",
		},
	}

	for _, c := range cases {
		t.Run(c.desc, func(t *tst.T) {
			r := httptest.NewRequest("GET", "http://localhost?redirect_to="+c.redirectURL, nil)
			referrer := GetReferrer(r, &config)
			require.Equal(t, c.expected, referrer)
		})
	}
}

func TestIsRedirectURLValidAuthorizationPages(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL: "https://api.example.com",
		JWT:     conf.JWTConfiguration{Secret: "testsecret"},
		OAuthServer: conf.OAuthServerConfiguration{
			AuthorizationPath: "https://app.acme.com/oauth/consent",
			AuthorizationPages: conf.ResourcePages{
				"https://x.example.org/mcp/v1": "https://login.other.org/auth/v1/oauth/consent",
				"https://y.example.org/mcp/v1": "/relative/page",
			},
		},
	}
	require.NoError(t, config.ApplyDefaults())
	cases := []struct {
		desc string
		url  string
		want bool
	}{
		{"fallback page with authorization id", "https://app.acme.com/oauth/consent?authorization_id=abc", true},
		{"per resource page", "https://login.other.org/auth/v1/oauth/consent?authorization_id=abc", true},
		{"normalised trailing slash", "https://app.acme.com/oauth/consent/?authorization_id=abc", true},
		{"origin host case", "https://APP.acme.com/oauth/consent", true},
		{"different path same host", "https://app.acme.com/other?authorization_id=abc", false},
		{"sibling path sharing a prefix", "https://app.acme.com/oauth/consentx", false},
		{"dot segments climbing out", "https://app.acme.com/oauth/consent/../admin", false},
		{"different host", "https://evil.com/oauth/consent", false},
		{"different scheme", "http://app.acme.com/oauth/consent", false},
		{"different port", "https://app.acme.com:8443/oauth/consent", false},
		{"userinfo trick", "https://app.acme.com@evil.com/oauth/consent", false},
		{"relative page is not an origin", "https://login.other.org/relative/page", false},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *tst.T) {
			require.Equal(t, c.want, IsRedirectURLValid(&config, c.url))
		})
	}
}

func TestIsRedirectURLValidRefusesScriptAndLocalSchemes(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL:      "https://app.example.com",
		URIAllowList: []string{"**"},
		JWT:          conf.JWTConfiguration{Secret: "testsecret"},
	}
	require.NoError(t, config.ApplyDefaults())
	for _, uri := range []string{
		"javascript://app.example.com/x",
		"JavaScript:x",
		"data:text/html,x",
		"blob:https://app.example.com/id",
		"vbscript://app.example.com/x",
		"file://app.example.com/etc/passwd",
	} {
		require.False(t, IsRedirectURLValid(&config, uri), uri)
	}
	require.True(t, IsRedirectURLValid(&config, "myapp://callback"))
}

// The allow list is matched against the address as text, so the host is judged first, read the way a
// browser reads it.
func TestIsRedirectURLValidReadsHostAsBrowserDoes(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL:      "https://app.example.com",
		URIAllowList: []string{"http://localhost:*/**", "https://*.example.com/**", "myapp://**"},
		JWT:          conf.JWTConfiguration{Secret: "testsecret"},
	}
	require.NoError(t, config.ApplyDefaults())
	for uri, want := range map[string]bool{
		"http://localhost:5173/cb":                 true,
		"http://127.0.0.1:5173/cb":                 true,
		"https://preview-1.example.com/cb?a=b":     true,
		"myapp://1.2":                              true,
		"https://0x7f000002?.example.com/cb":       false,
		"https://0X7F000002?.example.com/cb":       false,
		"http://localhost:x@0x7f000002/cb":         false,
		"http://localhost:x@host/cb":               false,
		"https://user@preview-1.example.com/cb":    false,
		"https://preview-1.example.com.0x1/cb":     false,
		"https:///preview-1.example.com/cb":        false,
		"https://\\preview-1.example.com/cb":       false,
		"https://preview-1.example.com\\@other/cb": false,
	} {
		assert.Equal(t, want, IsRedirectURLValid(&config, uri), uri)
	}
}

// A site address with no host, such as a native app's bare scheme, matches its own scheme only.
func TestIsRedirectURLValidSiteWithoutHost(t *tst.T) {
	config := conf.GlobalConfiguration{
		SiteURL: "myapp://",
		JWT:     conf.JWTConfiguration{Secret: "testsecret"},
	}
	require.NoError(t, config.ApplyDefaults())
	for uri, want := range map[string]bool{
		"myapp://":                 true,
		"myapp:///signed-in":       true,
		"other:///signed-in":       false,
		"https:///app.example.com": false,
		"/signed-in":               false,
	} {
		assert.Equal(t, want, IsRedirectURLValid(&config, uri), uri)
	}
}
