package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// The state kept for a provider sign-in lasts as long as the configured flow state.
func (ts *ExternalTestSuite) TestExternalStateLastsAsLongAsFlowState() {
	previous := ts.Config.External.FlowStateExpiryDuration
	defer func() { ts.Config.External.FlowStateExpiryDuration = previous }()
	ts.Config.External.FlowStateExpiryDuration = 10 * time.Minute
	tokenCount, userCount := 0, 0
	server := XTestSignupSetup(ts, &tokenCount, &userCount, "authcode", xUser)
	defer server.Close()

	w := performAuthorizationRequest(ts, "x", "")
	ts.Require().Equal(http.StatusFound, w.Code)
	location, err := url.Parse(w.Header().Get("Location"))
	ts.Require().NoError(err)
	require.NoError(ts.T(), ts.API.db.RawQuery(
		"UPDATE "+models.OAuthClientState{}.TableName()+" SET created_at = ?", time.Now().Add(-6*time.Minute)).Exec())

	callback := url.Values{"code": {"authcode"}, "state": {location.Query().Get("state")}}
	req := httptest.NewRequest(http.MethodGet, "http://localhost/callback?"+callback.Encode(), nil)
	w = httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)

	ts.NotContains(w.Header().Get("Location"), "error")
	ts.Equal(1, tokenCount)
}
