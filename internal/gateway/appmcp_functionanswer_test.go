package gateway

import (
	"net/http"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// What the function answered is marked as its own, whatever it says. A refusal or a failure of the
// gateway's own is not.
func TestOnlyAFunctionsOwnAnswerIsMarked(t *testing.T) {
	r := newToolRig(t, nil)
	r.worker.status, r.worker.body = http.StatusForbidden, `{"error":"forbidden"}`
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusForbidden || rec.Header().Get(proxy.AppMCPFunctionAnswerHeader) == "" {
		t.Errorf("the function's own %d is not marked", rec.Code)
	}

	rec = r.callTool(t, "admin_report", `{}`)
	if rec.Code != http.StatusForbidden || rec.Header().Get(proxy.AppMCPFunctionAnswerHeader) != "" {
		t.Errorf("the gateway's refusal %d %s is marked as the function's", rec.Code, rec.Body)
	}

	r.worker.srv.Close()
	rec = r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusBadGateway || rec.Header().Get(proxy.AppMCPFunctionAnswerHeader) != "" {
		t.Errorf("an unreachable function answered %d, marked %q", rec.Code, rec.Header().Get(proxy.AppMCPFunctionAnswerHeader))
	}
}
