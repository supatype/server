package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/supatype/server/internal/auth/models"
)

// stubProvider is a GitHub stand-in whose account follows the code it is given.
func (ts *ExternalTestSuite) stubProvider() *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		person := r.Header.Get("Authorization")
		id, name := 1, "first"
		switch person {
		case "Bearer second":
			id, name = 2, "second"
		case "Bearer unverified":
			id, name = 3, "unverified"
		}
		w.Header().Add("Content-Type", "application/json")
		writeJSON := func(body interface{}) { ts.NoError(json.NewEncoder(w).Encode(body)) }
		switch r.URL.Path {
		case "/login/oauth/access_token":
			writeJSON(map[string]interface{}{"access_token": r.FormValue("code"), "expires_in": 100000})
		case "/api/v3/user":
			writeJSON(map[string]interface{}{"id": id, "name": name})
		case "/api/v3/user/emails":
			writeJSON([]map[string]interface{}{{"email": name + "@example.com", "primary": true, "verified": name != "unverified"}})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	ts.Config.External.Github.URL = server.URL
	return server
}

func (ts *ExternalTestSuite) providerCallback(code, state string) *httptest.ResponseRecorder {
	q := url.Values{"code": {code}, "state": {state}}
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/callback?"+q.Encode(), nil))
	return w
}

// A provider sign-in is finished once.
func (ts *ExternalTestSuite) TestProviderSignInIsFinishedOnce() {
	server := ts.stubProvider()
	defer server.Close()

	verifier := "testtesttesttesttesttesttesttesttesttesttesttesttesttest"
	sum := sha256.Sum256([]byte(verifier))
	begin := performPKCEAuthorizationRequest(ts, "github", base64.RawURLEncoding.EncodeToString(sum[:]), "s256")
	ts.Require().Equal(http.StatusFound, begin.Code)
	start, err := url.Parse(begin.Header().Get("Location"))
	ts.Require().NoError(err)
	state := start.Query().Get("state")

	finished, err := url.Parse(ts.providerCallback("first", state).Header().Get("Location"))
	ts.Require().NoError(err)
	code := finished.Query().Get("code")
	ts.Require().NotEmpty(code)

	again, err := url.Parse(ts.providerCallback("second", state).Header().Get("Location"))
	ts.Require().NoError(err)

	body, err := json.Marshal(map[string]string{"auth_code": code, "code_verifier": verifier})
	ts.Require().NoError(err)
	req := httptest.NewRequest(http.MethodPost, "http://localhost/token?grant_type=pkce", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)
	ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
	var signedIn AccessTokenResponse
	ts.Require().NoError(json.NewDecoder(w.Body).Decode(&signedIn))

	first, err := models.FindUserByEmailAndAudience(ts.API.db, "first@example.com", ts.Config.JWT.Aud)
	ts.Require().NoError(err)
	ts.Equal(first.ID, signedIn.User.ID)
	ts.Equal("flow_state_already_used", again.Query().Get("error_code"))
	_, err = models.FindUserByEmailAndAudience(ts.API.db, "second@example.com", ts.Config.JWT.Aud)
	ts.True(models.IsNotFoundError(err), "no account is made for it")
}
