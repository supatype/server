package gateway

import (
	"net/http"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

const otherSessionID = "22222222-2222-2222-2222-222222222222"

func verify(t *testing.T, a *appRig, token string) (int, map[string]any) {
	t.Helper()
	rec := a.do(http.MethodGet, "/app-mcp/auth/verify", proven(token, testMCPKey, ""))
	return rec.Code, bodyOf(rec.Body.Bytes())
}

func TestVerifyAnswersWhoTheTokenIsFor(t *testing.T) {
	a := newAppRig(t, appManifest())
	exp := time.Now().Add(10 * time.Minute).Unix()
	code, body := verify(t, a, signApp(t, appClaims(withClaim("exp", exp))))
	if code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	if body["sub"] != "user-1" || body["email"] != "u1@example.com" || body["client_id"] != "client-1" {
		t.Errorf("identity: %v", body)
	}
	if scopes, _ := body["scopes"].([]any); len(scopes) != 2 || scopes[0] != "mcp:read" || scopes[1] != "mcp:write" {
		t.Errorf("scopes: %v", body["scopes"])
	}
	if exp64, _ := body["exp"].(float64); int64(exp64) != exp {
		t.Errorf("exp: %v, want %d", body["exp"], exp)
	}
	if a.sessions.called() != 1 {
		t.Errorf("the session was checked %d times, want 1", a.sessions.called())
	}
}

// A token with no scope is treated as mcp:read.
func TestVerifyTreatsNoScopeAsRead(t *testing.T) {
	a := newAppRig(t, appManifest())
	_, body := verify(t, a, signApp(t, appClaims(without("scope"))))
	if scopes, _ := body["scopes"].([]any); len(scopes) != 1 || scopes[0] != "mcp:read" {
		t.Errorf("scopes: %v, want [mcp:read]", body["scopes"])
	}
}

func TestVerifyRefusesATokenThatIsNotGood(t *testing.T) {
	cases := map[string]func(jwt.MapClaims){
		"expired":         withClaim("exp", time.Now().Add(-time.Minute).Unix()),
		"no expiry":       without("exp"),
		"another issuer":  withClaim("iss", "https://evil.example/auth/v1"),
		"no issuer":       without("iss"),
		"no subject":      without("sub"),
		"signed-out user": withClaim("session_id", otherSessionID),
	}
	for name, mutate := range cases {
		a := newAppRig(t, appManifest())
		a.sessions.ended = map[string]bool{otherSessionID: true}
		if code, body := verify(t, a, signApp(t, appClaims(mutate))); code != http.StatusUnauthorized {
			t.Errorf("%s: status %d %v, want 401", name, code, body)
		}
	}
}

// A signature from another key is not a project token at all, so the gateway never admits it.
func TestVerifyRefusesATokenSignedWithAnotherKey(t *testing.T) {
	a := newAppRig(t, appManifest())
	forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, appClaims()).SignedString([]byte("not-the-project-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := verify(t, a, forged); code != http.StatusUnauthorized {
		t.Errorf("status %d %v, want 401", code, body)
	}
}

// A check that could not be answered is refused as unavailable, never admitted.
func TestVerifyRefusesWhenTheSessionCannotBeChecked(t *testing.T) {
	a := newAppRig(t, appManifest())
	a.sessions.err = errSessionStore
	if code, _ := verify(t, a, signApp(t, appClaims())); code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", code)
	}
}

// An API key token has no session: the check is skipped for it and only for it.
func TestVerifySkipsTheSessionCheckForAnAPIKeyToken(t *testing.T) {
	a := newAppRig(t, appManifest())
	token := signApp(t, appClaims(without("session_id"), withClaim("client_id", "api-key:k1")))
	code, body := verify(t, a, token)
	if code != http.StatusOK || body["client_id"] != "api-key:k1" {
		t.Fatalf("status %d %v", code, body)
	}
	if a.sessions.called() != 0 {
		t.Errorf("the session was checked for a token with none")
	}
}

// A token with no session that is not an API key is a user token with a stripped claim: refused.
func TestVerifyRefusesASessionlessTokenThatIsNotAnAPIKey(t *testing.T) {
	for name, clientID := range map[string]string{"an ordinary client": "client-1", "an empty key id": "api-key:"} {
		a := newAppRig(t, appManifest())
		token := signApp(t, appClaims(without("session_id"), withClaim("client_id", clientID)))
		if code, body := verify(t, a, token); code != http.StatusUnauthorized {
			t.Errorf("%s: status %d %v, want 401", name, code, body)
		}
	}
}

func TestTheAppRoutesAnswerAppMCPOffWhenItIsNotOn(t *testing.T) {
	off := appManifest()
	off.MCPApp.Enabled = false
	absent := appManifest()
	absent.MCPApp = nil
	for name, m := range map[string]*proxy.RouteManifest{"disabled": off, "absent": absent} {
		for _, target := range []string{"/app-mcp/auth/verify", "/app-mcp/models"} {
			a := newAppRig(t, m)
			rec := a.do(http.MethodGet, target, proven(signApp(t, appClaims()), testMCPKey, ""))
			if rec.Code != http.StatusNotFound || bodyOf(rec.Body.Bytes())["error"] != "app_mcp_off" {
				t.Errorf("%s %s: status %d %s, want 404 app_mcp_off", name, target, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestModelsAnswersWhatIsExposed(t *testing.T) {
	m := appManifest()
	m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Task": {Operations: []string{"create"}}}
	a := newAppRig(t, m)
	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	body := bodyOf(rec.Body.Bytes())
	if body["name"] != "Acme Tasks" || body["instructions"] != "Manage the signed-in user's tasks." {
		t.Errorf("name and instructions: %v", body)
	}
	if _, leaked := body["disabled_operations"]; leaked {
		t.Errorf("the runtime switch is reported: %v", body)
	}
	models, _ := body["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("models: %v", body["models"])
	}
	task, _ := models[0].(map[string]any)
	ops, _ := task["operations"].([]any)
	if task["table"] != "task" || len(ops) != 2 || ops[0] != "read" || ops[1] != "update" {
		t.Errorf("Task with create switched off: %v", task)
	}
}

func TestModelsDropsAModelWithNothingLeft(t *testing.T) {
	m := appManifest()
	m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Note": {All: true}}
	a := newAppRig(t, m)
	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	models, _ := bodyOf(rec.Body.Bytes())["models"].([]any)
	if len(models) != 1 {
		t.Errorf("models: %v, want only Task", models)
	}
}

func TestModelsRefusesABadToken(t *testing.T) {
	a := newAppRig(t, appManifest())
	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims(withClaim("iss", "https://evil.example"))), testMCPKey, ""))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", rec.Code)
	}
}

func TestVerifyTakesOnlyGET(t *testing.T) {
	a := newAppRig(t, appManifest())
	rec := a.do(http.MethodPost, "/app-mcp/auth/verify", proven(signApp(t, appClaims()), testMCPKey, "{}"))
	if rec.Code == http.StatusOK {
		t.Errorf("POST verify answered 200")
	}
}

func TestModelsAnswersTheProjectsOwnLimits(t *testing.T) {
	m := appManifest()
	m.MCPApp.Limits = &proxy.AppMCPLimits{PerUserInFlight: 3}
	a := newAppRig(t, m)
	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	limits, _ := bodyOf(rec.Body.Bytes())["limits"].(map[string]any)
	if limits["per_user_in_flight"] != float64(3) {
		t.Fatalf("limits = %v, want per_user_in_flight 3", limits)
	}
}
