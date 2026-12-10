package models

import (
	"fmt"

	"github.com/gobuffalo/pop/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/studiomembers"
)

// studioRemovalTables and studioRemovalFunction are the schema engine's
// `_supatype.studio_members`, `_supatype.studio_audit` and
// `_supatype.remove_user_studio_membership`, as its bootstrap creates them.
// The function is the engine's, so a change there is made here too.
const studioRemovalTables = `
	CREATE SCHEMA _supatype;
	CREATE TABLE _supatype.studio_members (
		id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id          UUID UNIQUE,
		platform_user_id UUID UNIQUE,
		role             TEXT NOT NULL,
		CONSTRAINT studio_members_one_identity
			CHECK (num_nonnulls(user_id, platform_user_id) = 1)
	);
	CREATE TABLE _supatype.studio_audit (
		id         BIGSERIAL PRIMARY KEY,
		actor_id   UUID,
		target_id  UUID,
		action     TEXT NOT NULL,
		role       TEXT,
		detail     JSONB,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);`

const studioRemovalFunction = `
	CREATE OR REPLACE FUNCTION _supatype.remove_user_studio_membership(p_user_id uuid, p_actor_id uuid)
	RETURNS void
	LANGUAGE plpgsql
	SECURITY DEFINER
	SET search_path = pg_catalog, _supatype
	AS $fn$
	DECLARE
		target_is_admin boolean;
		admin_count     bigint;
		removed         record;
		has_audit       boolean;
	BEGIN
		IF to_regclass('_supatype.studio_members') IS NULL THEN
			RETURN;
		END IF;
		has_audit := to_regclass('_supatype.studio_audit') IS NOT NULL;
		SELECT COALESCE(bool_or(user_id = p_user_id OR platform_user_id = p_user_id), false), count(*)
		  INTO target_is_admin, admin_count
		  FROM (SELECT user_id, platform_user_id FROM _supatype.studio_members
		         WHERE role = 'admin' ORDER BY id FOR UPDATE) AS admins;
		IF target_is_admin AND admin_count <= 1 THEN
			RAISE EXCEPTION 'this is the last Studio admin; promote someone else to admin first'
				USING ERRCODE = 'ST409';
		END IF;
		FOR removed IN
			DELETE FROM _supatype.studio_members WHERE user_id = p_user_id RETURNING role
		LOOP
			IF has_audit THEN
				INSERT INTO _supatype.studio_audit (actor_id, target_id, action, role)
				VALUES (p_actor_id, p_user_id, 'user_deleted', nullif(btrim(removed.role), ''));
			END IF;
		END LOOP;
	END
	$fn$;
	REVOKE ALL ON FUNCTION _supatype.remove_user_studio_membership(uuid, uuid) FROM PUBLIC;`

// restrictedRole mirrors Cloud's auth login role: no inheritance, and nothing
// in `_supatype` beyond what the engine's bootstrap grants it.
const restrictedRole = "udel_restricted_role"

// withStudioRemovalFixture builds the engine's tables, with the removal
// function when `withFunction`, and a restricted role holding the function's
// grants, and drops them with the test. Anything left by an earlier run goes
// first.
func (ts *UserTestSuite) withStudioRemovalFixture(withFunction bool) {
	ts.dropStudioRemovalFixture()
	ts.T().Cleanup(ts.dropStudioRemovalFixture)
	require.NoError(ts.T(), ts.db.RawQuery(studioRemovalTables).Exec())
	require.NoError(ts.T(), ts.db.RawQuery(fmt.Sprintf(
		`CREATE ROLE %s NOINHERIT NOLOGIN; GRANT %s TO CURRENT_USER`, restrictedRole, restrictedRole)).Exec())
	if withFunction {
		require.NoError(ts.T(), ts.db.RawQuery(studioRemovalFunction).Exec())
		require.NoError(ts.T(), ts.db.RawQuery(fmt.Sprintf(
			`GRANT USAGE ON SCHEMA _supatype TO %s;
			 GRANT EXECUTE ON FUNCTION _supatype.remove_user_studio_membership(uuid, uuid) TO %s`,
			restrictedRole, restrictedRole)).Exec())
	}
}

func (ts *UserTestSuite) dropStudioRemovalFixture() {
	require.NoError(ts.T(), ts.db.RawQuery(fmt.Sprintf(
		`DROP SCHEMA IF EXISTS _supatype CASCADE; DROP ROLE IF EXISTS %s`, restrictedRole)).Exec())
}

// asRestrictedRole runs `fn` in a transaction that has switched to the
// restricted role, as the auth transaction is on Cloud, and rolls it back.
func (ts *UserTestSuite) asRestrictedRole(fn func(tx *pop.Connection) error) error {
	tx, err := ts.db.Connection.NewTransaction()
	require.NoError(ts.T(), err)
	defer func() { _ = tx.TX.Rollback() }()
	require.NoError(ts.T(), tx.RawQuery(`SET LOCAL ROLE `+restrictedRole).Exec())
	return fn(tx)
}

func (ts *UserTestSuite) newStudioMember(email, role string) *User {
	u, err := NewUser("", email, "test", ts.config.JWT.Aud, nil)
	require.NoError(ts.T(), err)
	require.NoError(ts.T(), ts.db.Create(u))
	require.NoError(ts.T(), ts.db.RawQuery(
		`INSERT INTO _supatype.studio_members (user_id, role) VALUES (?, ?)`, u.ID, role).Exec())
	return u
}

// The regression: the login role on Cloud cannot look the engine's tables up,
// so the direct SQL failed with "permission denied for schema _supatype" and a
// user delete answered 500. Through the engine's function it goes through, and
// the removal is audited with its actor.
func (ts *UserTestSuite) TestDeleteStudioMembershipThroughTheEngineFunctionAsARestrictedRole() {
	ts.withStudioRemovalFixture(true)
	ts.newStudioMember("keeps@example.com", "admin")
	u := ts.newStudioMember("goes@example.com", "editor")
	actor := ts.newStudioMember("actor@example.com", "viewer")

	require.NoError(ts.T(), ts.asRestrictedRole(func(tx *pop.Connection) error {
		if err := u.deleteStudioMembership(tx, actor.ID.String()); err != nil {
			return err
		}
		var row struct {
			Members int    `db:"members"`
			Entry   string `db:"entry"`
		}
		// Read back as the owner, inside the same transaction.
		require.NoError(ts.T(), tx.RawQuery(`RESET ROLE`).Exec())
		require.NoError(ts.T(), tx.RawQuery(`
			SELECT (SELECT count(*) FROM _supatype.studio_members WHERE user_id = ?) AS members,
			       (SELECT action || ':' || role || ':' || actor_id::text
			          FROM _supatype.studio_audit WHERE target_id = ?) AS entry`, u.ID, u.ID).First(&row))
		assert.Equal(ts.T(), 0, row.Members)
		assert.Equal(ts.T(), "user_deleted:editor:"+actor.ID.String(), row.Entry)
		return nil
	}))
}

func (ts *UserTestSuite) TestDeleteStudioMembershipRefusesTheLastAdminThroughTheEngineFunction() {
	ts.withStudioRemovalFixture(true)
	admin := ts.newStudioMember("only-admin@example.com", "admin")

	err := ts.asRestrictedRole(func(tx *pop.Connection) error {
		return admin.deleteStudioMembership(tx, "")
	})
	require.Error(ts.T(), err)
	assert.ErrorIs(ts.T(), err, studiomembers.ErrLastAdmin)
	assert.Contains(ts.T(), err.Error(), fmt.Sprintf("cannot delete user %s", admin.ID))
}

// The same restricted role, with no engine function (a project not yet pushed
// with the engine that adds it), cannot do the direct removal: that is today's
// failure, kept for the path a privileged role still takes.
func (ts *UserTestSuite) TestDeleteStudioMembershipWithoutTheFunctionNeedsTableRights() {
	ts.withStudioRemovalFixture(false)
	u := ts.newStudioMember("goes@example.com", "editor")

	err := ts.asRestrictedRole(func(tx *pop.Connection) error {
		return u.deleteStudioMembership(tx, "")
	})
	require.Error(ts.T(), err)
	assert.Contains(ts.T(), err.Error(), "permission denied for schema _supatype")

	// As the owner, the direct path still works and audits.
	tx, terr := ts.db.Connection.NewTransaction()
	require.NoError(ts.T(), terr)
	defer func() { _ = tx.TX.Rollback() }()
	require.NoError(ts.T(), u.deleteStudioMembership(tx, ""))
}
