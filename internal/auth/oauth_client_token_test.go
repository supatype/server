package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
)

func TestOAuthClientTokensDoNotChangeTheAccount(t *testing.T) {
	r := newSessionRig(t, allAccountFeatures)
	u := r.user("owner@example.com")
	u.Role = "supatype_admin"
	require.NoError(t, r.api.db.UpdateOnly(u, "role"))
	client, _ := r.oauthSignIn(u)
	// The shape of a token the app MCP makes from an API key: a client and no session.
	keyed := r.sign(jwt.MapClaims{
		"sub": u.ID.String(), "aud": r.config.JWT.Aud, "role": "authenticated",
		"client_id": "api-key:1", "exp": time.Now().Add(time.Minute).Unix(),
	})

	for name, token := range map[string]string{"an OAuth client's session": client.Token, "a client with no session": keyed} {
		for _, route := range accountRoutes() {
			w := r.do(route[0], route[1], token, map[string]any{"data": map[string]any{"a": 1}})
			r.requireRefused(w, apierrors.ErrorCodeNoAuthorization, name+" "+route[0]+" "+route[1])
		}
		require.Equal(t, http.StatusOK, r.do(http.MethodGet, "/user", token, nil).Code, name)
		require.Equal(t, http.StatusOK, r.do(http.MethodGet, "/oauth/userinfo", token, nil).Code, name)
	}
	for _, path := range []string{"/admin/users", "/admin/audit"} {
		r.requireRefused(r.do(http.MethodGet, path, client.Token, nil), apierrors.ErrorCodeNoAuthorization, path)
	}

	own, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	w := r.do(http.MethodPut, "/user", own.Token, map[string]any{"data": map[string]any{"a": 1}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}
