package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

func accountRoutes() [][2]string {
	id := uuid.Must(uuid.NewV4()).String()
	return [][2]string{
		{http.MethodPut, "/user"},
		{http.MethodGet, "/user/mcp-keys"},
		{http.MethodPost, "/user/mcp-keys"},
		{http.MethodDelete, "/user/mcp-keys/" + id},
		{http.MethodGet, "/user/oauth/grants"},
		{http.MethodDelete, "/user/oauth/grants?client_id=" + id},
		{http.MethodGet, "/user/identities/authorize?provider=github"},
		{http.MethodDelete, "/user/identities/" + id},
		{http.MethodPost, "/factors"},
		{http.MethodPost, "/factors/" + id + "/challenge"},
		{http.MethodDelete, "/factors/" + id},
		{http.MethodPost, "/passkeys/registration/options"},
		{http.MethodPost, "/passkeys/registration/verify"},
		{http.MethodGet, "/reauthenticate"},
		{http.MethodPost, "/logout?scope=local"},
		{http.MethodGet, "/oauth/authorizations/" + id},
		{http.MethodPost, "/oauth/authorizations/" + id + "/consent"},
	}
}

func allAccountFeatures(c *conf.GlobalConfiguration) {
	c.OAuthServer.Enabled = true
	c.Security.ManualLinkingEnabled = true
	c.Passkey.Enabled = true
}

func TestBannedUsersTokenIsRefused(t *testing.T) {
	r := newSessionRig(t, allAccountFeatures)
	u := r.user("banned@example.com")
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.NoError(t, u.Ban(r.api.db, time.Hour))

	routes := append(accountRoutes(), [2]string{http.MethodGet, "/user"}, [2]string{http.MethodGet, "/oauth/userinfo"})
	for _, route := range routes {
		r.requireRefused(r.do(route[0], route[1], token.Token, map[string]any{}), apierrors.ErrorCodeUserBanned, route[0]+" "+route[1])
	}
}

func TestIdentityLinkDoesNotFinishForABannedUser(t *testing.T) {
	r := newSessionRig(t, nil)
	u := r.user("linker@example.com")
	require.NoError(t, u.Ban(r.api.db, time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/callback", nil)
	data := &provider.UserProvidedData{
		Emails:   []provider.Email{{Email: "linker@example.com", Verified: true, Primary: true}},
		Metadata: &provider.Claims{Subject: "subject-1", Email: "linker@example.com", EmailVerified: true},
	}
	err := r.api.db.Transaction(func(tx *storage.Connection) error {
		_, err := r.api.linkIdentityToUser(req, withTargetUser(context.Background(), r.reload(u)), tx, data, "github")
		return err
	})
	var refused *apierrors.HTTPError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, apierrors.ErrorCodeUserBanned, refused.ErrorCode)
}
