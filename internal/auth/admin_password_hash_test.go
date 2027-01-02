package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/stretchr/testify/require"
)

// An imported hash that asks for more work than the server allows is refused as bad input.
func (ts *AdminTestSuite) TestAdminCreateRefusesCostlyArgonHash() {
	var body bytes.Buffer
	require.NoError(ts.T(), json.NewEncoder(&body).Encode(map[string]any{
		"email":         "costly@example.com",
		"password_hash": "$argon2id$v=19$m=4294967295,t=2,p=1$c29tZXNhbHQ$c29tZWhhc2g",
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/users", &body)
	req.Header.Set("Authorization", "Bearer "+ts.token)
	ts.API.handler.ServeHTTP(w, req)

	ts.Equal(http.StatusBadRequest, w.Code)
}
