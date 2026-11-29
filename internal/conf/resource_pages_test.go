package conf

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResourcePagesDecode(t *testing.T) {
	var pages ResourcePages
	require.NoError(t, pages.Decode("https://api.example.com/mcp=https://api.example.com/studio/oauth/consent, https://api.example.com/mcp/v1=https://api.example.com/auth/v1/oauth/consent?theme=dark,"))
	require.Equal(t, ResourcePages{
		"https://api.example.com/mcp":    "https://api.example.com/studio/oauth/consent",
		"https://api.example.com/mcp/v1": "https://api.example.com/auth/v1/oauth/consent?theme=dark",
	}, pages)

	var empty ResourcePages
	require.NoError(t, empty.Decode(""))
	require.Empty(t, empty)

	for _, bad := range []string{"no-equals-sign", "=https://x.example.com", "https://x.example.com/mcp="} {
		var p ResourcePages
		require.Error(t, p.Decode(bad), bad)
	}
}
