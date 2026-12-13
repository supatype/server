package txwrite

import (
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	conflictDetail  = `{"code":"version_conflict","table":"interface","key":"7","expected":"1.0.1","current":"1.0.2"}`
	immutableDetail = `{"code":"immutable_column","table":"interface","column":"organization_id"}`
	inheritDetail   = `{"code":"inherit_mismatch","table":"interface_field","column":"organization_id"}`
)

// The DETAIL code decides, whatever the SQLSTATE: the engine's PostgREST pin may not honour PT codes, and
// the other two rules share 42501 with a plain permission refusal.
func TestWriteRulesAreDecidedByTheDetailCodeNotTheSQLState(t *testing.T) {
	for name, tc := range map[string]struct {
		pg     pgconn.PgError
		status int
		code   string
		column string
	}{
		"a stale save at PT409":         {pgconn.PgError{Code: "PT409", Message: "version_conflict", Detail: conflictDetail}, 409, CodeVersionConflict, ""},
		"a stale save at another state": {pgconn.PgError{Code: "P0001", Message: "version_conflict", Detail: conflictDetail}, 409, CodeVersionConflict, ""},
		"a fixed column":                {pgconn.PgError{Code: "42501", Message: "column cannot be changed", Detail: immutableDetail}, 403, CodeImmutableColumn, "organization_id"},
		"a tenant that does not match":  {pgconn.PgError{Code: "42501", Message: "must match", Detail: inheritDetail}, 403, CodeInheritMismatch, "organization_id"},
		"a fixed column at a odd state": {pgconn.PgError{Code: "P0001", Message: "m", Detail: immutableDetail}, 403, CodeImmutableColumn, "organization_id"},
	} {
		t.Run(name, func(t *testing.T) {
			e := MapError(&tc.pg, "7", "")
			if e.Status != tc.status || e.Code != tc.code || e.Column != tc.column {
				t.Fatalf("answer = %+v, want %d %s on %q", e, tc.status, tc.code, tc.column)
			}
		})
	}
}

func TestAPlainPermissionRefusalStaysForbidden(t *testing.T) {
	for _, detail := range []string{"", "not json", `{"code":"something_else"}`, `{"code":"version_conflict"`} {
		e := MapError(&pgconn.PgError{Code: "42501", Message: "permission denied", Detail: detail}, "", "")
		if e.Status != http.StatusForbidden || e.Code != CodeForbidden {
			t.Errorf("detail %q: %+v, want 403 forbidden", detail, e)
		}
	}
}

func TestAVersionConflictNamesBothVersions(t *testing.T) {
	e := MapError(&pgconn.PgError{Code: "PT409", Message: "version_conflict", Detail: conflictDetail}, "", "")
	body := e.RuleBody()
	want := map[string]string{
		"code": "version_conflict", "message": "The record changed since it was read.",
		"expected_version": "1.0.1", "current_version": "1.0.2",
	}
	if len(body) != len(want) {
		t.Fatalf("body = %v, want %v", body, want)
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %q, want %q", k, body[k], v)
		}
	}
}

func TestAFixedColumnAnswerRepeatsTheDatabasesMessage(t *testing.T) {
	e := MapError(&pgconn.PgError{Code: "42501", Message: `column "organization_id" of "public.interface" cannot be changed after the row is created`, Detail: immutableDetail}, "", "")
	body := e.RuleBody()
	if body["code"] != CodeImmutableColumn || body["column"] != "organization_id" || body["message"] != `column "organization_id" of "public.interface" cannot be changed after the row is created` {
		t.Errorf("body = %v", body)
	}
	if _, has := body["expected_version"]; has {
		t.Errorf("a column answer names no version: %v", body)
	}
}

func TestSetLocalIsOneStatementOfSetConfigs(t *testing.T) {
	if got := settingsSQL(2); got != "SELECT pg_catalog.set_config($1, $2, true), pg_catalog.set_config($3, $4, true)" {
		t.Errorf("sql = %s", got)
	}
}

// An agent's write says so in request.headers; a signed-in user's write through a REST-shaped route does
// not, as a REST write carries no such header, so a policy or hook cannot mistake it for an agent's.
func TestRequestHeadersNameTheAppMCPOnlyForItsCallers(t *testing.T) {
	if got := requestHeaders(Identity{ClientID: "c1"}); got["x-supatype-via"] != "mcp" || got["x-supatype-mcp-client"] != "c1" {
		t.Errorf("an MCP caller's headers = %v, want via mcp and its client", got)
	}
	if got := requestHeaders(Identity{Direct: true, RequestID: "r1"}); got["x-supatype-via"] != "" || got["x-request-id"] != "r1" {
		t.Errorf("a direct caller's headers = %v, want no via and the request id", got)
	}
	if _, has := requestHeaders(Identity{Direct: true})["x-supatype-via"]; has {
		t.Error("a direct caller carries x-supatype-via")
	}
}

const (
	notReadableDetail = `{"code":"record_not_visible","table":"interface","key":"7"}`
	noParentDetail    = `{"code":"parent_not_visible","table":"interface_field","column":"interface_id"}`
)

// A writer who cannot read the record, or the parent an inherited column comes from, is refused 403 with a
// body that names the key or the link column, whatever the SQLSTATE.
func TestVisibilityRefusalsAreForbiddenAndNameTheKeyOrTheColumn(t *testing.T) {
	for name, tc := range map[string]struct {
		pg   pgconn.PgError
		code string
		body map[string]string
	}{
		"a record the writer cannot read": {pgconn.PgError{Code: "42501", Message: "record 7 does not exist or cannot be read", Detail: notReadableDetail},
			CodeRecordNotVisible, map[string]string{"code": CodeRecordNotVisible, "message": "record 7 does not exist or cannot be read", "key": "7"}},
		"a parent the writer cannot see": {pgconn.PgError{Code: "42501", Message: "names a row that cannot be read", Detail: noParentDetail},
			CodeParentNotVisible, map[string]string{"code": CodeParentNotVisible, "message": "names a row that cannot be read", "column": "interface_id"}},
		"a parent at another state": {pgconn.PgError{Code: "P0001", Message: "m", Detail: noParentDetail},
			CodeParentNotVisible, map[string]string{"code": CodeParentNotVisible, "message": "m", "column": "interface_id"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := MapError(&tc.pg, "", "")
			if e.Status != http.StatusForbidden || e.Code != tc.code || !e.IsRule() {
				t.Fatalf("answer = %+v, want 403 %s", e, tc.code)
			}
			body := e.RuleBody()
			if len(body) != len(tc.body) {
				t.Fatalf("body = %v, want %v", body, tc.body)
			}
			for k, v := range tc.body {
				if body[k] != v {
					t.Errorf("%s = %q, want %q", k, body[k], v)
				}
			}
		})
	}
}
