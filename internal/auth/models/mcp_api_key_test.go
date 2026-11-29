package models

import (
	"crypto/sha256"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGenerateMCPAPIKey(t *testing.T) {
	key, hash, err := GenerateMCPAPIKey()
	require.NoError(t, err)
	require.Regexp(t, regexp.MustCompile(`^stmcp_[0-9A-Za-z]{40}$`), key)

	sum := sha256.Sum256([]byte(key))
	require.Equal(t, sum[:], hash, "the stored hash is SHA-256 of the whole key")
	require.Equal(t, hash, HashMCPAPIKey(key))

	other, otherHash, err := GenerateMCPAPIKey()
	require.NoError(t, err)
	require.NotEqual(t, key, other)
	require.NotEqual(t, hash, otherHash)
}

func TestIsMCPAPIKeyFormat(t *testing.T) {
	key, _, err := GenerateMCPAPIKey()
	require.NoError(t, err)
	require.True(t, IsMCPAPIKeyFormat(key))
	require.False(t, IsMCPAPIKeyFormat(""))
	require.False(t, IsMCPAPIKeyFormat("stmcp_short"))
	require.False(t, IsMCPAPIKeyFormat("other_"+key[len("stmcp_"):]))
	require.False(t, IsMCPAPIKeyFormat(key+"x"))
	require.False(t, IsMCPAPIKeyFormat("stmcp_"+key[len("stmcp_"):len(key)-1]+"-"))
}

func TestNormaliseMCPAPIKeyScopes(t *testing.T) {
	got, err := NormaliseMCPAPIKeyScopes(nil)
	require.NoError(t, err)
	require.Equal(t, []string{ScopeMCPRead}, got, "no scope means read")

	got, err = NormaliseMCPAPIKeyScopes([]string{"mcp:write", "mcp:read", "mcp:write"})
	require.NoError(t, err)
	require.Equal(t, []string{ScopeMCPRead, ScopeMCPWrite}, got, "deduplicated, in a fixed order")

	_, err = NormaliseMCPAPIKeyScopes([]string{"mcp:read", "email"})
	require.Error(t, err)
	_, err = NormaliseMCPAPIKeyScopes([]string{""})
	require.Error(t, err)
}

func TestValidateMCPAPIKeyName(t *testing.T) {
	name, err := ValidateMCPAPIKeyName("  Claude on my laptop ")
	require.NoError(t, err)
	require.Equal(t, "Claude on my laptop", name)

	_, err = ValidateMCPAPIKeyName("   ")
	require.Error(t, err)
	long := make([]byte, 101)
	for i := range long {
		long[i] = 'a'
	}
	_, err = ValidateMCPAPIKeyName(string(long))
	require.Error(t, err)
	_, err = ValidateMCPAPIKeyName("bad\x00name")
	require.Error(t, err)
}

func TestMCPAPIKeyIsActive(t *testing.T) {
	k := &MCPAPIKey{}
	require.True(t, k.IsActive())
	now := time.Now()
	k.RevokedAt = &now
	require.False(t, k.IsActive())
}
