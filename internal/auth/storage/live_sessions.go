package storage

import (
	"fmt"

	"github.com/gobuffalo/pop/v6"
	"github.com/lib/pq"
)

// grantLiveSessionsSQL lets realtime's login run live_sessions, when both exist. USAGE on the
// schema is granted only by a role that may pass it on: elsewhere it belongs to whoever owns the
// schema, and whoever makes the login grants it.
const grantLiveSessionsSQL = `DO $$
DECLARE
  ns text := %s;
  routine text := pg_catalog.format('%%I.live_sessions(uuid[])', ns);
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'supatype_realtime_admin')
     OR pg_catalog.to_regprocedure(routine) IS NULL THEN
    RETURN;
  END IF;
  IF pg_catalog.has_schema_privilege(ns, 'usage with grant option') THEN
    EXECUTE pg_catalog.format('GRANT USAGE ON SCHEMA %%I TO supatype_realtime_admin', ns);
  END IF;
  EXECUTE pg_catalog.format('GRANT EXECUTE ON FUNCTION %%s TO supatype_realtime_admin', routine);
END $$`

// GrantLiveSessions repeats the grant the live_sessions migration makes. A migration runs once,
// so a realtime login made after it would otherwise never get the grant.
func GrantLiveSessions(db *pop.Connection, ns string) error {
	if err := db.RawQuery(fmt.Sprintf(grantLiveSessionsSQL, pq.QuoteLiteral(ns))).Exec(); err != nil {
		return fmt.Errorf("granting live_sessions to realtime: %w", err)
	}
	return nil
}
