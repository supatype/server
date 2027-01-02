package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/studioctx"
)

const hookPermissionSecret = "a-secret-long-enough-for-the-tests"

// hookPermissionDeps is a server whose schema lets only the service role write prices, or skips.
func hookPermissionDeps(t *testing.T) *Deps {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN to run the hook permission tests against Postgres")
	}
	cfg := &config.Config{SQLDatabaseURL: dsn, JWTSecret: hookPermissionSecret}
	resources, err := data.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })
	pool, err := resources.AdminPool()
	if err != nil {
		t.Fatal(err)
	}
	drop := `DROP TABLE IF EXISTS hook_prices; DROP TABLE IF EXISTS _supatype.schema_state`
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), drop) })
	if _, err := pool.Exec(context.Background(), `CREATE SCHEMA IF NOT EXISTS _supatype; `+drop+`;
		CREATE TABLE _supatype.schema_state (id INT PRIMARY KEY, ast_snapshot JSONB, admin_config JSONB);
		INSERT INTO _supatype.schema_state VALUES (1, '{"models":[{"name":"hook_prices","annotations":{"platform":{"access":{
			"create":{"type":"role","roles":["service_role"]},"update":{"type":"role","roles":["admin"]}}}}}]}', '{}');
		CREATE TABLE hook_prices (id int); ALTER TABLE hook_prices ENABLE ROW LEVEL SECURITY`); err != nil {
		t.Fatal(err)
	}
	return &Deps{Config: cfg, Resources: resources}
}

func hookedRequest(t *testing.T, secret string, claims jwt.MapClaims) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/hook_prices", nil)
	if claims == nil {
		return req
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestRefuseHookedWrite(t *testing.T) {
	refuse := refuseHookedWrite(hookPermissionDeps(t))
	user := jwt.MapClaims{"role": "authenticated", "sub": "u1"}
	admin := jwt.MapClaims{"role": "authenticated", "sub": "u2", "app_metadata": map[string]any{"role": "admin"}}
	studio := jwt.MapClaims{"role": "authenticated", "sub": "u3", studioctx.Claim: studioctx.LevelWrite}
	cases := []struct {
		name   string
		secret string
		claims jwt.MapClaims
		op     modelhooks.Operation
		status int
		code   string
	}{
		{"nobody", "", nil, modelhooks.OpInsert, http.StatusUnauthorized, "42501"},
		{"the public key", hookPermissionSecret, jwt.MapClaims{"role": "anon"}, modelhooks.OpInsert, http.StatusUnauthorized, "42501"},
		{"somebody signed in", hookPermissionSecret, user, modelhooks.OpInsert, http.StatusForbidden, "42501"},
		{"somebody without the role", hookPermissionSecret, user, modelhooks.OpUpdate, http.StatusForbidden, "42501"},
		{"somebody with the role", hookPermissionSecret, admin, modelhooks.OpUpdate, 0, ""},
		{"the service role", hookPermissionSecret, jwt.MapClaims{"role": "service_role"}, modelhooks.OpInsert, 0, ""},
		{"a role of the project's own", hookPermissionSecret, jwt.MapClaims{"role": "importer"}, modelhooks.OpInsert, 0, ""},
		{"a forged service role", "somebody-else's-secret-entirely", jwt.MapClaims{"role": "service_role"}, modelhooks.OpInsert, http.StatusUnauthorized, "PGRST301"},
		{"a Studio claim from outside Studio", hookPermissionSecret, studio, modelhooks.OpInsert, http.StatusForbidden, "42501"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRefusal(t, refuse(hookedRequest(t, tc.secret, tc.claims), "hook_prices", tc.op), tc.status, tc.code)
		})
	}
	t.Run("a Studio editor", func(t *testing.T) {
		req := hookedRequest(t, hookPermissionSecret, studio)
		assertRefusal(t, refuse(req.WithContext(studioctx.WithProxied(req.Context())), "hook_prices", modelhooks.OpInsert), 0, "")
	})
}

func assertRefusal(t *testing.T, got *modelhooks.Refusal, status int, code string) {
	t.Helper()
	if status == 0 {
		if got != nil {
			t.Fatalf("refused with %d %s, want it let through", got.Status, got.Body)
		}
		return
	}
	if got == nil {
		t.Fatalf("let through, want %d", status)
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatal(err)
	}
	if got.Status != status || body.Code != code || body.Message == "" {
		t.Errorf("refusal = %d %s, want %d %s with a message", got.Status, got.Body, status, code)
	}
}

// With nothing to tell by, every write is left to the database, as before.
func TestRefuseHookedWriteIsOffWithoutASecretOrADatabase(t *testing.T) {
	for name, d := range map[string]*Deps{
		"no secret":   {Config: &config.Config{}},
		"no database": {Config: &config.Config{JWTSecret: hookPermissionSecret}},
	} {
		if refuseHookedWrite(d) != nil {
			t.Errorf("%s: a check was made, want none", name)
		}
	}
}

func TestRuleCallerWithNoRoleIsAnonymous(t *testing.T) {
	if got := ruleCaller(nil).AppRole; got != "anon" {
		t.Errorf("role = %q, want anon", got)
	}
}

// The check is no use unless the gateway's hooks are given it.
func TestTheGatewayGivesItsHooksTheWriteCheck(t *testing.T) {
	refuse := newHookOptions(hookPermissionDeps(t)).Refuse
	if refuse == nil {
		t.Fatal("the hooks have no write check")
	}
	assertRefusal(t, refuse(hookedRequest(t, "", nil), "hook_prices", modelhooks.OpInsert), http.StatusUnauthorized, "42501")
}
