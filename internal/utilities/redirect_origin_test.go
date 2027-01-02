package utilities

import (
	tst "testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

func redirectsFor(t *tst.T, site string, allow []string, cases map[string]bool) {
	t.Helper()
	config := conf.GlobalConfiguration{SiteURL: site, URIAllowList: allow, JWT: conf.JWTConfiguration{Secret: "testsecret"}}
	require.NoError(t, config.ApplyDefaults())
	for uri, want := range cases {
		assert.Equal(t, want, IsRedirectURLValid(&config, uri), "site %s, redirect %s", site, uri)
	}
}

// Without an allow list entry, the site's own addresses are those with its scheme, host and port.
func TestRedirectToTheSiteNeedsItsOrigin(t *tst.T) {
	redirectsFor(t, "https://app.example.com", nil, map[string]bool{
		"https://app.example.com/a/b?c=d": true,
		"https://app.example.com:443/a":   true,
		"http://app.example.com/a":        false,
		"https://app.example.com:8443/a":  false,
		"myapp://app.example.com/a":       false,
		"https://other.example.com/a":     false,
		"http://localhost:5173/cb":        false,
		"http://127.0.0.1:5173/cb":        true,
	})
	redirectsFor(t, "http://app.example.com:8080", nil, map[string]bool{
		"http://app.example.com:8080/a": true,
		"http://app.example.com/a":      false,
		"https://app.example.com:8080/": false,
	})
}

// A loopback site keeps every port, over http or https.
func TestRedirectToALoopbackSiteKeepsAnyPort(t *tst.T) {
	for _, site := range []string{"http://localhost:3000", "http://studio.localhost:3000", "http://127.0.0.1:3000", "http://[::1]:3000"} {
		host := site[:len(site)-len("3000")]
		redirectsFor(t, site, nil, map[string]bool{
			host + "5173/cb":                         true,
			host + "18473":                           true,
			"https" + host[len("http"):] + "5173/cb": true,
			"http://app.example.com/cb":              false,
		})
	}
}

// What the allow list names stays allowed, on the site's host too.
func TestRedirectOnTheAllowListStaysAllowed(t *tst.T) {
	redirectsFor(t, "https://app.example.com", []string{"http://app.example.com:8080/**", "myapp://app.example.com/**"}, map[string]bool{
		"http://app.example.com:8080/cb": true,
		"myapp://app.example.com/cb":     true,
		"http://app.example.com:9090/cb": false,
	})
	redirectsFor(t, "http://192.168.1.10:3000", []string{"http://192.168.1.10:8080/**"}, map[string]bool{
		"http://192.168.1.10:3000/cb": true,
		"http://192.168.1.10:8080/cb": true,
		"http://192.168.1.10:9090/cb": false,
	})
	redirectsFor(t, "http://my_host:3000", []string{"http://my_host:8080/**"}, map[string]bool{
		"http://my_host:8080/cb": true,
		"http://my_host:9090/cb": false,
	})
}
