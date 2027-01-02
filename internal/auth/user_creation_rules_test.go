package auth

import (
	"net/http"
	"net/url"
)

// An administrator's password meets the same strength rules as a user's.
func (ts *ConfirmationTestSuite) TestAdminCreateChecksPasswordStrength() {
	ts.Config.Password.MinLength = 12
	code, out := ts.admin(http.MethodPost, "/admin/users", map[string]interface{}{"email": pendingEmail, "password": "short"})
	ts.Equal(http.StatusUnprocessableEntity, code, "%v", out)
	ts.Equal("weak_password", out["error_code"])

	// no password still makes an account, with a generated one
	code, out = ts.admin(http.MethodPost, "/admin/users", map[string]interface{}{"email": pendingEmail})
	ts.Equal(http.StatusOK, code, "%v", out)
}

// The after-user-created hook runs when a provider sign-in creates the account,
// and not when that account signs in again.
func (ts *ExternalTestSuite) TestAfterUserCreatedHookRunsOnce() {
	server := ts.stubProvider()
	defer server.Close()
	db := ts.API.db
	defer func() {
		ts.NoError(db.RawQuery("drop function if exists auth.count_created_user(jsonb)").Exec())
		ts.NoError(db.RawQuery("drop table if exists auth.created_hook_calls").Exec())
	}()
	for _, statement := range []string{
		"create table if not exists auth.created_hook_calls (id serial primary key)",
		`create or replace function auth.count_created_user(event jsonb) returns jsonb language plpgsql as
		 $$ begin insert into auth.created_hook_calls default values; return '{}'::jsonb; end $$`,
	} {
		ts.Require().NoError(db.RawQuery(statement).Exec())
	}
	hook := &ts.Config.Hook.AfterUserCreated
	previous := *hook
	defer func() { *hook = previous }()
	hook.Enabled, hook.URI = true, "pg-functions://postgres/auth/count_created_user"
	ts.Require().NoError(hook.PopulateExtensibilityPoint())

	for range 2 {
		start, err := url.Parse(performAuthorizationRequest(ts, "github", "").Header().Get("Location"))
		ts.Require().NoError(err)
		ts.providerCallback("first", start.Query().Get("state"))
	}

	var calls struct {
		Count int `db:"count"`
	}
	ts.Require().NoError(db.RawQuery("select count(*) as count from auth.created_hook_calls").First(&calls))
	ts.Equal(1, calls.Count)
}
