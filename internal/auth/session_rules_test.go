package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// These tests drive the real handlers and need the auth database, which they truncate.

// These tests drive the real handlers and need the auth database, which they truncate.

const sessionRulesPassword = "correct horse battery"

type sessionRig struct {
	t      *testing.T
	api    *API
	config *conf.GlobalConfiguration
}

func newSessionRig(t *testing.T, configure func(*conf.GlobalConfiguration)) *sessionRig {
	t.Helper()
	api, config, err := setupAPIForTestWithCallback(func(c *conf.GlobalConfiguration, _ *storage.Connection) {
		if c != nil && configure != nil {
			configure(c)
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.db.Close() })
	models.TruncateAll(api.db)
	return &sessionRig{t: t, api: api, config: config}
}

func (r *sessionRig) user(email string) *models.User {
	r.t.Helper()
	u, err := models.NewUser("", email, sessionRulesPassword, r.config.JWT.Aud, nil)
	require.NoError(r.t, err)
	require.NoError(r.t, r.api.db.Create(u))
	require.NoError(r.t, u.Confirm(r.api.db))
	return r.reload(u)
}

func (r *sessionRig) reload(u *models.User) *models.User {
	r.t.Helper()
	found, err := models.FindUserByID(r.api.db, u.ID)
	require.NoError(r.t, err)
	return found
}

// signIn opens a session through the token service, as a finished sign-in does.
func (r *sessionRig) signIn(u *models.User, method models.AuthenticationMethod, grant models.GrantParams) (*AccessTokenResponse, *models.Session) {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/token", nil)
	token, err := r.api.issueRefreshToken(req, http.Header{}, r.api.db, r.reload(u), method, grant)
	require.NoError(r.t, err)
	claims := &AccessTokenClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(token.Token, claims)
	require.NoError(r.t, err)
	session, err := models.FindSessionByID(r.api.db, uuid.FromStringOrNil(claims.SessionId), false)
	require.NoError(r.t, err)
	return token, session
}

func (r *sessionRig) oauthSignIn(u *models.User) (*AccessTokenResponse, *models.Session) {
	r.t.Helper()
	name, hash := "Third party", "unused"
	client := &models.OAuthServerClient{
		ID: uuid.Must(uuid.NewV4()), ClientName: &name, GrantTypes: "authorization_code,refresh_token",
		RegistrationType: "dynamic", ClientType: models.OAuthServerClientTypeConfidential,
		ClientSecretHash: hash, RedirectURIs: "https://example.com/callback", TokenEndpointAuthMethod: "client_secret_basic",
	}
	require.NoError(r.t, models.CreateOAuthServerClient(r.api.db, client))
	scopes := "email"
	return r.signIn(u, models.OAuthProviderAuthorizationCode, models.GrantParams{OAuthClientID: &client.ID, Scopes: &scopes})
}

func (r *sessionRig) sign(claims jwt.MapClaims) string {
	r.t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(r.config.JWT.Secret))
	require.NoError(r.t, err)
	return signed
}

func (r *sessionRig) do(method, path, token string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	var buffer bytes.Buffer
	if body != nil {
		require.NoError(r.t, json.NewEncoder(&buffer).Encode(body))
	}
	req := httptest.NewRequest(method, "http://localhost"+path, &buffer)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.api.handler.ServeHTTP(w, req)
	return w
}

func responseErrorCode(w *httptest.ResponseRecorder) string {
	var body struct {
		ErrorCode string `json:"error_code"`
		Code      any    `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.ErrorCode != "" {
		return body.ErrorCode
	}
	code, _ := body.Code.(string)
	return code
}

func (r *sessionRig) requireRefused(w *httptest.ResponseRecorder, code apierrors.ErrorCode, what string) {
	r.t.Helper()
	require.Equal(r.t, http.StatusForbidden, w.Code, "%s: %s", what, w.Body.String())
	require.Equal(r.t, string(code), responseErrorCode(w), "%s: %s", what, w.Body.String())
}

func (r *sessionRig) refresh(refreshToken string) *httptest.ResponseRecorder {
	return r.do(http.MethodPost, "/token?grant_type=refresh_token", "", map[string]any{"refresh_token": refreshToken})
}

func decodeToken(t *testing.T, w *httptest.ResponseRecorder) *AccessTokenResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	token := &AccessTokenResponse{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), token))
	return token
}
