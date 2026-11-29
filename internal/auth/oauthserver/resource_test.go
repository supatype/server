package oauthserver

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckResourceAllowed(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"

	require.NoError(t, checkResourceAllowed(mcp, nil), "empty list allows any resource")
	require.NoError(t, checkResourceAllowed("", []string{mcp}), "no resource is never refused")
	require.NoError(t, checkResourceAllowed(mcp, []string{"https://other.example.com", " " + mcp + " "}))

	err := checkResourceAllowed("https://evil.example.com", []string{mcp})
	require.Error(t, err)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_target", authzErr.code)

	require.Error(t, checkResourceAllowed(mcp+"/", []string{mcp}), "match is exact")
}

func TestCheckResourcePKCE(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"

	require.NoError(t, checkResourcePKCE(mcp, "S256"))
	require.NoError(t, checkResourcePKCE(mcp, "s256"))
	require.NoError(t, checkResourcePKCE("", "plain"), "plain stays accepted without a resource")

	err := checkResourcePKCE(mcp, "plain")
	require.Error(t, err)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_request", authzErr.code)
	require.Error(t, checkResourcePKCE(mcp, ""))
}
