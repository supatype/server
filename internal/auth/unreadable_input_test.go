package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/stretchr/testify/require"
)

// A signature that cannot be read is the caller's mistake, not a server failure.
func (ts *Web3TestSuite) TestEthereumUnreadableSignatureIsRefused() {
	message := "example.netlify.com wants you to sign in with your Ethereum account:\n0xa1E993d09257291470e86778399D79A0864F327E\n\nStatement\n\nURI: https://example.netlify.com\nVersion: 1\nIssued At: 2025-03-29T00:00:00.000Z"
	for _, signature := range []string{
		"0x" + string(bytes.Repeat([]byte("z"), 130)),
		string(bytes.Repeat([]byte("a"), 130)),
		"0x" + string(bytes.Repeat([]byte("0"), 130)),
	} {
		var body bytes.Buffer
		require.NoError(ts.T(), json.NewEncoder(&body).Encode(map[string]any{
			"chain": ChainEthereum, "message": message, "signature": signature,
		}))
		req := httptest.NewRequest(http.MethodPost, "http://localhost/token?grant_type=web3", &body)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		ts.API.handler.ServeHTTP(w, req)

		ts.Equal(http.StatusBadRequest, w.Code, signature)
	}
}

// A provider that sends no email address gets an answer, not a crash.
func (ts *ExternalTestSuite) TestSignupExternalLinkedinWithoutEmail() {
	tokenCount, userCount := 0, 0
	server := LinkedinTestSignupSetup(ts, &tokenCount, &userCount, "authcode", linkedinUser, `{"elements": []}`)
	defer server.Close()

	w := performAuthorizationRequest(ts, "linkedin", "")
	ts.Require().Equal(http.StatusFound, w.Code)
	location, err := url.Parse(w.Header().Get("Location"))
	ts.Require().NoError(err)
	callback := url.Values{"code": {"authcode"}, "state": {location.Query().Get("state")}}
	req := httptest.NewRequest(http.MethodGet, "http://localhost/callback?"+callback.Encode(), nil)
	w = httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)

	ts.Equal(http.StatusFound, w.Code)
	ts.Contains(w.Header().Get("Location"), "error")
}
