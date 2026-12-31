package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// echoRig is a tool rig whose function answers with what answer makes of the token it was given.
func echoRig(t *testing.T, status int, answer func(token string) (contentType, body string)) (*toolRig, *string) {
	t.Helper()
	var minted string
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		minted = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		contentType, body := answer(minted)
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(echo.Close)
	r := newToolRig(t, nil)
	r.worker.srv.Config.Handler = echo.Config.Handler
	return r, &minted
}

// A function that echoes its Authorization header does not hand the agent the token the gateway
// minted for it, on success or on error.
func TestTheMintedTokenIsRedactedFromAFunctionsAnswer(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		r, minted := echoRig(t, status, func(token string) (string, string) {
			return "text/" + token, `{"error":"got Bearer ` + token + ` twice ` + token + `"}`
		})
		rec := r.callTool(t, "summarise_week", `{}`)
		if *minted == "" || rec.Code != status {
			t.Fatalf("status %d, token %q", rec.Code, *minted)
		}
		if got := rec.Body.String() + rec.Header().Get("Content-Type"); strings.Contains(got, *minted) || !strings.Contains(got, "[redacted]") {
			t.Errorf("status %d: the token reached the answer: %.200s", status, got)
		}
		if rec.Header().Get(proxy.AppMCPFunctionAnswerHeader) == "" {
			t.Error("the answer is no longer marked as the function's")
		}
	}
}

// An answer is read only to the tool's cap, which can fall inside an echoed token. No part of one
// is left at the end, and an answer that was cut still reads as cut.
func TestATokenCutByTheOutputCapLeavesNoPartBehind(t *testing.T) {
	r, minted := echoRig(t, http.StatusOK, func(token string) (string, string) {
		return "text/plain", strings.Repeat(token+" ", 40)
	})
	rec := r.callTool(t, "summarise_week", `{}`)
	body := rec.Body.String()
	if strings.Contains(body, (*minted)[:20]) {
		t.Errorf("part of the token is left: ...%s", body[max(0, len(body)-80):])
	}
	if rec.Header().Get(outputCutHeader) == "" && len(body) <= 1024 {
		t.Errorf("a cut answer of %d bytes reads as whole", len(body))
	}
}
