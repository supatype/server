package trustedtoken

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTailFilterReadsTheIdAtTheEndOfAGlobalId(t *testing.T) {
	claims := map[string]any{
		"account": map[string]any{"id": "gid://acme/Account/1234"},
		"bare":    "1234",
		"ended":   "gid://acme/Account/",
	}
	got, ok := lookup(claims, []string{"account", "id|tail"})
	require.True(t, ok)
	require.Equal(t, "1234", got)

	got, ok = lookup(claims, []string{"bare|tail"})
	require.True(t, ok, "a string with no slash is left as it is")
	require.Equal(t, "1234", got)

	_, ok = lookup(claims, []string{"ended|tail"})
	require.False(t, ok, "an empty tail finds nothing")
}
