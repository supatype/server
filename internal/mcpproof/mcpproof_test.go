package mcpproof

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var now = time.Unix(1_800_000_000, 0)

func call() Call {
	return Call{Method: "GET", Target: "/studio/proxy/rest/v1/posts?select=id", Tenant: "abc", Token: "tok"}
}

func TestAProofVerifiesForItsOwnCall(t *testing.T) {
	h := Sign("key", call(), now)
	require.True(t, Verify("key", h, call(), now))
	require.True(t, Verify("key", h, call(), now.Add(MaxSkew)))
}

func TestAProofIsBoundToEverythingItCovers(t *testing.T) {
	h := Sign("key", call(), now)
	changes := map[string]func(*Call){
		"method": func(c *Call) { c.Method = "POST" },
		"target": func(c *Call) { c.Target = "/studio/proxy/rest/v1/secrets" },
		"query":  func(c *Call) { c.Target = "/studio/proxy/rest/v1/posts?select=*" },
		"tenant": func(c *Call) { c.Tenant = "other" },
		"token":  func(c *Call) { c.Token = "another" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			c := call()
			change(&c)
			require.False(t, Verify("key", h, c, now))
		})
	}
}

func TestAProofIsRefused(t *testing.T) {
	h := Sign("key", call(), now)
	require.False(t, Verify("other-key", h, call(), now), "another tenant's key")
	require.False(t, Verify("", h, call(), now), "no key configured")
	require.False(t, Verify("key", h, call(), now.Add(MaxSkew+time.Second)), "stale")
	require.False(t, Verify("key", h, call(), now.Add(-MaxSkew-time.Second)), "from the future")
	for _, bad := range []string{"", "t=1", "s=abc", "t=x,s=abc", "t=1800000000,s="} {
		require.False(t, Verify("key", bad, call(), now), bad)
	}
}

func TestTenantKeysDifferPerTenant(t *testing.T) {
	master := make([]byte, 32)
	require.NotEqual(t, TenantKey(master, "a"), TenantKey(master, "b"))
	require.Equal(t, TenantKey(master, "a"), TenantKey(master, "a"))
}

// The control plane derives both values with node:crypto (derived-hmac.ts). These are node's
// answers for the local Tilt internal secret "dev-local-internal-hmac-tilt-only" and tenant "abc":
// the master is hkdfSync("sha256", secret, "", "mcp-gateway", 32) and the key is
// derivedHmac(secret, "mcp-gateway", "abc").
func TestTenantKeyMatchesTheControlPlane(t *testing.T) {
	master, err := DecodeMaster("p7mg9e7Akh5TK0NlqnKwn-iAYIYMZ4-RxYp3bsxmiE8")
	require.NoError(t, err)
	require.Equal(t, "8doa1cPNXU7edK6mPCnNE9e4rbkJloJBN7SLjs_r7ps", TenantKey(master, "abc"))
}

func TestDecodeMaster(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	b, err := DecodeMaster(enc)
	require.NoError(t, err)
	require.Len(t, b, 32)
	_, err = DecodeMaster("short")
	require.ErrorIs(t, err, ErrBadMaster)
	_, err = DecodeMaster("!!not base64!!")
	require.ErrorIs(t, err, ErrBadMaster)
}

func TestVerifiedIsBoundToTheToken(t *testing.T) {
	ctx := WithVerified(context.Background(), "tok")
	require.True(t, Verified(ctx, "tok"))
	require.False(t, Verified(ctx, "minted-by-the-proxy"))
	require.False(t, Verified(context.Background(), "tok"))
	require.False(t, Verified(WithVerified(context.Background(), ""), ""))
}

func TestRelayedIsBoundToTheToken(t *testing.T) {
	ctx := WithRelayed(context.Background(), "tok")
	require.True(t, Relayed(ctx, "tok"))
	require.False(t, Relayed(ctx, "other"))
	require.False(t, Relayed(ctx, ""))
	require.False(t, Relayed(context.Background(), "tok"))
	require.False(t, Relayed(WithVerified(context.Background(), "tok"), "tok"))
}

// Version 1 is what every project has derived since the proof began. These strings are today's output for
// this master and tenant; a change here locks every running project out of the shared MCP.
func TestKeyVersionOneIsTodaysDerivationByteForByte(t *testing.T) {
	master := []byte("0123456789abcdef0123456789abcdef")
	want := TenantKey(master, "tenant-a")
	if want != "wvASNW5jDwcaM7K06geP0-mqpz7nzMue8gjtg4zwHPM" {
		t.Fatalf("TenantKey drifted: %s", want)
	}
	for _, v := range []int{0, 1, -3} {
		if got := TenantKeyVersion(master, "tenant-a", v); got != want {
			t.Errorf("version %d = %s, want today's %s", v, got, want)
		}
	}
}

func TestKeyVersionAboveOneDerivesOverTenantNewlineVersion(t *testing.T) {
	master := []byte("0123456789abcdef0123456789abcdef")
	got := TenantKeyVersion(master, "tenant-a", 2)
	if got != "wJ8PZ8GWxiGCYSBpB7g-2sLg176LMJUD2Ez0JG2R-h4" {
		t.Fatalf("version 2 is not over tenant LF 2: %s", got)
	}
	if got == TenantKey(master, "tenant-a") || got == TenantKeyVersion(master, "tenant-a", 3) || got == TenantKeyVersion(master, "tenant-b", 2) {
		t.Fatal("versions or tenants share a key")
	}
}

func TestParseKeyVersionIsStrict(t *testing.T) {
	for raw, want := range map[string]int{"1": 1, "2": 2, "17": 17, "2147483647": 2147483647} {
		if got, ok := ParseKeyVersion(raw); !ok || got != want {
			t.Errorf("%q = %d %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"", "0", "-1", "+2", "01", " 2", "2 ", "2.0", "abc", "2147483648", "99999999999", "٣"} {
		if _, ok := ParseKeyVersion(raw); ok {
			t.Errorf("%q was accepted", raw)
		}
	}
}
