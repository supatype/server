package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

// A failing hook is named by its kind in the answer; where it lives stays in the server log.
func (ts *HooksTestSuite) TestHookFailureAnswerNamesOnlyTheKind() {
	previous := ts.Config.Hook.BeforeUserCreated
	defer func() { ts.Config.Hook.BeforeUserCreated = previous }()
	ts.Config.Hook.BeforeUserCreated = conf.ExtensibilityPointConfiguration{
		Enabled:  true,
		URI:      "pg-functions://postgres/auth/hook_that_is_missing",
		HookName: `"auth"."hook_that_is_missing"`,
	}

	var body bytes.Buffer
	require.NoError(ts.T(), json.NewEncoder(&body).Encode(map[string]any{
		"email": "hooked@example.com", "password": "a-long-test-password",
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/signup", &body)
	req.Header.Set("Content-Type", "application/json")
	ts.API.handler.ServeHTTP(w, req)

	ts.Equal(http.StatusInternalServerError, w.Code)
	ts.Contains(w.Body.String(), "Error running hook: before-user-created")
	ts.NotContains(w.Body.String(), "hook_that_is_missing")
}
