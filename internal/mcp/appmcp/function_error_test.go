package appmcp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/proxy"
)

// failingTool calls a function tool that the gateway answers with status and body, marked or not as
// the function's own, and returns what the agent reads and the audit result.
func failingTool(t *testing.T, status int, body string, marked bool) (string, string) {
	t.Helper()
	r := toolsRig(t, nil)
	r.gw.restStatus, r.gw.restBody = status, body
	if marked {
		r.gw.restHeader = http.Header{proxy.AppMCPFunctionAnswerHeader: {"true"}}
	}
	res := call(t, r.connect(t, token(t, "u1", nil)), "summarise_week", args{})
	if !res.IsError {
		t.Fatalf("status %d was not an error: %s", status, textOf(res))
	}
	entries := r.audit.all()
	return textOf(res), entries[len(entries)-1].Result
}

func TestAFunctionsErrorReachesTheAgentInItsOwnWords(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"error text":           {`{"error":"the week has no tasks"}`, "the week has no tasks"},
		"error object":         {`{"error":{"message":"pick a later date","code":7}}`, "pick a later date"},
		"message":              {`{"message":"nothing to sum"}`, "nothing to sum"},
		"plain text":           {"  no such week\n", "no such week"},
		"a refusal's own code": {`{"error":"forbidden"}`, "forbidden"},
		"other JSON":           {`{"reason":1}`, `{"reason":1}`},
		"an empty error":       {`{"error":""}`, `{"error":""}`},
		"no body":              {"", "the function answered 400 Bad Request with no error text"},
	} {
		if got, result := failingTool(t, http.StatusBadRequest, c.body, true); got != c.want || result != mcpserver.ResultError {
			t.Errorf("%s: agent reads %q (%s), want %q", name, got, result, c.want)
		}
	}
}

func TestAFunctionsRefusalIsStillADenialToTheAudit(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		if _, result := failingTool(t, status, `{"error":"not yours"}`, true); result != mcpserver.ResultDenied {
			t.Errorf("a function's %d was audited as %s", status, result)
		}
	}
}

func TestAFunctionsErrorIsBounded(t *testing.T) {
	got, _ := failingTool(t, http.StatusBadRequest, `{"error":"`+strings.Repeat("a", 5000)+`"}`, true)
	if len(got) > 2100 || !strings.HasSuffix(got, "... (truncated)") {
		t.Errorf("%d bytes reached the agent, ending %q", len(got), got[len(got)-20:])
	}
}

// A gateway older than the mark, and every refusal of the gateway's own, read as before.
func TestAnAnswerWithoutTheMarkIsWordedAsTheGateways(t *testing.T) {
	if got, _ := failingTool(t, http.StatusForbidden, `{"error":"forbidden"}`, false); !strings.Contains(got, "your role may not call this tool") {
		t.Errorf("a gateway refusal reads %q", got)
	}
	if got, _ := failingTool(t, http.StatusBadRequest, `{"error":"x y"}`, false); got != `the gateway answered 400 Bad Request: {"error":"x y"}` {
		t.Errorf("an unmarked answer reads %q", got)
	}
}

// The token is redacted before the text is cut, so no part of one is left at the cut.
func TestAFunctionsErrorDoesNotCarryTheCallersToken(t *testing.T) {
	resp := mcpserver.UpstreamResponse{Status: http.StatusBadRequest, Body: []byte(`{"error":"got ` + strings.Repeat("a", 2040) + ` tok-secret"}`)}
	if got := functionFailure(resp, "tok-secret").Msg; strings.Contains(got, "tok-") {
		t.Errorf("part of the token is left: %q", got[len(got)-40:])
	}
}
