package auth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
)

func TestParseMCPKeyCreateParams(t *testing.T) {
	name, scopes, err := parseMCPKeyCreateParams([]byte(`{"name":" Claude Code ","scopes":["mcp:write","mcp:read"]}`))
	require.NoError(t, err)
	require.Equal(t, "Claude Code", name)
	require.Equal(t, []string{"mcp:read", "mcp:write"}, scopes)

	_, scopes, err = parseMCPKeyCreateParams([]byte(`{"name":"ci"}`))
	require.NoError(t, err)
	require.Equal(t, []string{"mcp:read"}, scopes, "no scopes means read")

	for _, bad := range []string{
		`not json`,
		`{}`,
		`{"name":""}`,
		`{"name":"x","scopes":["admin"]}`,
		`{"name":"x","scopes":["mcp:read","email"]}`,
		`{"name":"x","unknown_field":1}`,
	} {
		_, _, err := parseMCPKeyCreateParams([]byte(bad))
		require.Error(t, err, bad)
		var httpErr *apierrors.HTTPError
		require.ErrorAs(t, err, &httpErr, bad)
		require.Equal(t, 400, httpErr.HTTPStatus, bad)
	}
}

func TestMCPKeyResponses(t *testing.T) {
	created := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	key := &models.MCPAPIKey{ID: uuid.Must(uuid.NewV4()), Name: "ci", Scopes: []string{"mcp:read"}, CreatedAt: created, KeyHash: []byte{1, 2, 3}}

	raw, err := json.Marshal(newMCPKeyCreated(key, "stmcp_secret"))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, "stmcp_secret", got["key"])
	require.Equal(t, key.ID.String(), got["id"])
	require.Equal(t, "ci", got["name"])
	require.Equal(t, []any{"mcp:read"}, got["scopes"])
	require.Equal(t, "2026-11-29T10:00:00Z", got["created_at"])
	require.NotContains(t, got, "key_hash")

	raw, err = json.Marshal(newMCPKeyListItem(key))
	require.NoError(t, err)
	got = map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &got))
	require.NotContains(t, got, "key", "the key is shown once, never listed")
	require.NotContains(t, got, "key_hash")
	require.Contains(t, got, "last_used_at")
	require.Nil(t, got["last_used_at"])
}

func TestAnMFAUserNeedsAnAAL2SessionToCreateAKey(t *testing.T) {
	one, two := models.AAL1.String(), models.AAL2.String()
	aal1 := &models.Session{AAL: &one}
	aal2 := &models.Session{AAL: &two}

	require.NoError(t, checkMCPKeyAAL(models.AAL1, aal1), "no MFA: any session")
	require.NoError(t, checkMCPKeyAAL(models.AAL1, nil))
	require.NoError(t, checkMCPKeyAAL(models.AAL2, aal2))

	for name, session := range map[string]*models.Session{"aal1": aal1, "no session": nil} {
		err := checkMCPKeyAAL(models.AAL2, session)
		var httpErr *apierrors.HTTPError
		require.ErrorAs(t, err, &httpErr, name)
		require.Equal(t, 403, httpErr.HTTPStatus, name)
		require.Equal(t, apierrors.ErrorCodeInsufficientAAL, httpErr.ErrorCode, name)
	}
}

func TestTheTwentySixthActiveKeyIsRefused(t *testing.T) {
	require.NoError(t, checkMCPKeyCap(0))
	require.NoError(t, checkMCPKeyCap(models.MaxActiveMCPAPIKeysPerUser-1), "the 25th")
	err := checkMCPKeyCap(models.MaxActiveMCPAPIKeysPerUser)
	var httpErr *apierrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, 403, httpErr.HTTPStatus)
	require.Equal(t, apierrors.ErrorCodeMCPAPIKeyLimit, httpErr.ErrorCode)
	require.Contains(t, httpErr.Message, "25")
	require.Equal(t, 25, models.MaxActiveMCPAPIKeysPerUser)
}
