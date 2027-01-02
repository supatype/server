package conf

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An address that cannot be read is refused without repeating it: it may hold a secret.
func TestAnUnreadableHookAddressIsNotRepeated(t *testing.T) {
	point := ExtensibilityPointConfiguration{URI: "https://user:a-secret@hook.example.com:bad/path?key=a-secret"}
	for _, err := range []error{point.ValidateExtensibilityPoint(), point.PopulateExtensibilityPoint()} {
		require.Error(t, err)
		require.NotContains(t, err.Error(), "a-secret")
	}
	require.NotContains(t, point.LogURI(), "a-secret")
}
