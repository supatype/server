package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// signedInUser makes a confirmed user with a session and returns its access token.
func signedInUser(t *testing.T, api *API, email string) string {
	t.Helper()
	user, err := models.NewUser("", email, "password", api.config.JWT.Aud, nil)
	require.NoError(t, err)
	require.NoError(t, api.db.Create(user))
	require.NoError(t, user.Confirm(api.db))
	session, err := models.NewSession(user.ID, nil)
	require.NoError(t, err)
	require.NoError(t, api.db.Create(session))
	token, _, err := api.generateAccessToken(httptest.NewRequest(http.MethodPost, "/token", nil), api.db, user, &session.ID, models.PasswordGrant)
	require.NoError(t, err)
	return token
}

// Every endpoint that starts a flow takes S256 only, and says so with a 400.
func TestStartingAFlowWithAnotherChallengeMethodIsRefused(t *testing.T) {
	api, config, err := setupAPIForTest()
	require.NoError(t, err)
	defer api.db.Close()
	require.NoError(t, models.TruncateAll(api.db))
	config.External.Phone.Enabled = true

	token := signedInUser(t, api, "method@example.com")

	const challenge = "testtesttesttesttesttesttesttesttesttesttesttesttest"
	pkce := `"code_challenge":"` + challenge + `","code_challenge_method":"plain"`
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/signup", `{"email":"new@example.com","password":"password123",` + pkce + `}`},
		{http.MethodPost, "/magiclink", `{"email":"method@example.com",` + pkce + `}`},
		{http.MethodPost, "/otp", `{"email":"method@example.com",` + pkce + `}`},
		{http.MethodPost, "/recover", `{"email":"method@example.com",` + pkce + `}`},
		{http.MethodPut, "/user", `{"email":"changed@example.com",` + pkce + `}`},
		{http.MethodGet, "/authorize?provider=github&code_challenge=" + challenge + "&code_challenge_method=plain", ""},
	} {
		req := httptest.NewRequest(c.method, c.path, bytes.NewBufferString(c.body))
		req.Header.Set("Content-Type", "application/json")
		if c.path == "/user" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		api.handler.ServeHTTP(w, req)

		var answer struct {
			Message string `json:"msg"`
		}
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", c.path, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
		require.Contains(t, answer.Message, "code_challenge_method must be 'S256'", c.path)
	}
}
