package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// One sign-in code redeemed twice at once signs in once.
func (ts *TokenTestSuite) TestOneSignInCodeRedeemedTwiceAtOnce() {
	const rounds = 15
	verifier := "4a9505b9-0857-42bb-ab3c-098b4d28ddc2"
	sum := sha256.Sum256([]byte(verifier))
	twice := 0
	for i := range rounds {
		code := fmt.Sprintf("race-code-%d", i)
		flow, err := models.NewFlowState(models.FlowStateParams{
			ProviderType:         "github",
			AuthenticationMethod: models.OAuth,
			CodeChallenge:        base64.RawURLEncoding.EncodeToString(sum[:]),
			CodeChallengeMethod:  "s256",
			UserID:               &ts.User.ID,
		})
		require.NoError(ts.T(), err)
		flow.AuthCode = &code
		require.NoError(ts.T(), ts.API.db.Create(flow))
		body, err := json.Marshal(map[string]string{"auth_code": code, "code_verifier": verifier})
		require.NoError(ts.T(), err)

		var status [2]int
		var wg sync.WaitGroup
		start := make(chan struct{})
		for n := range status {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, "http://localhost/token?grant_type=pkce", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				ts.API.handler.ServeHTTP(w, req)
				status[n] = w.Code
			}()
		}
		close(start)
		wg.Wait()
		require.Contains(ts.T(), status[:], http.StatusOK, "nobody signed in")
		if status[0] == http.StatusOK && status[1] == http.StatusOK {
			twice++
		}
	}
	require.Zero(ts.T(), twice, "one code signed in twice")
}
