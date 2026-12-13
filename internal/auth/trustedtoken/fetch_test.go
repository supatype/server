package trustedtoken

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/cimd"
)

func TestTheSharedAddressPolicyBlocksEveryRangeAKeySetMustNotReach(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"127.255.255.254", true},
		{"::1", true},
		{"10.0.0.5", true},
		{"172.16.0.1", true},
		{"172.31.255.255", true},
		{"192.168.1.1", true},
		{"fd00::1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"100.64.0.1", true},
		{"100.127.255.255", true},
		{"64:ff9b::7f00:1", true},
		{"64:ff9b::a00:1", true},
		{"64:ff9b:1::1", true},
		{"0.0.0.0", true},
		{"0.1.2.3", true},
		{"::", true},
		{"224.0.0.1", true},
		{"ff02::1", true},
		{"ff01::1", true},
		{"240.0.0.1", true},
		{"255.255.255.255", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:10.0.0.1", true},
		{"::ffff:100.64.0.1", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"100.63.255.255", false},
		{"100.128.0.1", false},
		{"172.32.0.1", false},
		{"192.169.0.1", false},
		{"2606:4700:4700::1111", false},
		{"64:ff9a::1", false},
		{"::ffff:8.8.8.8", false},
	}
	for _, tc := range cases {
		ip, err := netip.ParseAddr(tc.ip)
		require.NoError(t, err, tc.ip)
		require.Equal(t, tc.blocked, !cimd.PublicIP(ip), tc.ip)
	}
}

func TestFetchClientRefusesToDialABlockedAddress(t *testing.T) {
	transport, ok := newFetchClient().Transport.(*http.Transport)
	require.True(t, ok)
	for _, address := range []string{"127.0.0.1:443", "[::1]:443", "100.64.0.9:443", "[64:ff9b::808:808]:443"} {
		_, err := transport.DialContext(context.Background(), "tcp", address)
		require.ErrorIs(t, err, cimd.ErrBlockedAddress, address)
	}
}

func TestFetchClientIgnoresProxySettings(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:3128")
	client := newFetchClient()
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, transport.Proxy, "no proxy, so the address checked is the address connected to")
	require.Equal(t, FetchTimeout, client.Timeout)
	require.NotNil(t, client.CheckRedirect)
}

func TestFetchClientRefusesToConnectToALoopbackServer(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	_, err = newFetchClient().Do(req)
	require.Error(t, err, "the dial itself is refused, whatever the address check said earlier")
}

func TestFetchKeySetFailsTheSameWayForEveryCause(t *testing.T) {
	for name, address := range map[string]string{
		"plain http":     "http://keys.example.com/jwks.json",
		"loopback":       "https://127.0.0.1/jwks.json",
		"carrier nat":    "https://100.64.0.1/jwks.json",
		"nat64":          "https://[64:ff9b::808:808]/jwks.json",
		"not an address": "keys",
	} {
		_, err := FetchKeySet(context.Background(), address)
		require.ErrorIs(t, err, errFetchFailed, name)
	}
}

func TestRedirectsAreReCheckedAndLimited(t *testing.T) {
	next, err := http.NewRequest(http.MethodGet, "http://keys.example.com/jwks.json", nil)
	require.NoError(t, err)
	require.Error(t, checkRedirect(next, nil), "a redirect to http is refused")

	loop, err := http.NewRequest(http.MethodGet, "https://127.0.0.1/jwks.json", nil)
	require.NoError(t, err)
	require.Error(t, checkRedirect(loop, nil), "a redirect to loopback is refused")

	via := make([]*http.Request, maxRedirects+1)
	require.Error(t, checkRedirect(next, via))
}

func TestFetchKeySetFailsTheSameWayWhenTheRequestCannotBeSent(t *testing.T) {
	// A public address given as a literal needs no lookup, and a cancelled context stops the request
	// before any connection is attempted.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := FetchKeySet(cancelled, "https://8.8.8.8/jwks.json")
	require.ErrorIs(t, err, errFetchFailed, "a request that cannot be sent gives the generic error")

	var missing context.Context
	_, err = FetchKeySet(missing, "https://8.8.8.8/jwks.json")
	require.ErrorIs(t, err, errFetchFailed, "a request that cannot be built gives the generic error")
}

func TestRedirectToAPublicHttpsAddressIsFollowed(t *testing.T) {
	next, err := http.NewRequest(http.MethodGet, "https://8.8.8.8/jwks.json", nil)
	require.NoError(t, err)
	require.NoError(t, checkRedirect(next, make([]*http.Request, maxRedirects)))
}
