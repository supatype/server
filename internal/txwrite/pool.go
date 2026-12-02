package txwrite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirupsen/logrus"
)

// LoginError is a connection whose login the path refuses: a superuser, a role that bypasses row
// rules, or one that cannot switch to the app role. Such a login would run the call with more
// authority than the caller has, or with no way to drop to it.
type LoginError struct {
	Login  string
	Reason string
}

func (e *LoginError) Error() string {
	return fmt.Sprintf("txwrite: login %q refused: %s", e.Login, e.Reason)
}

// connInfo is what is read once per connection and kept until it closes.
type connInfo struct {
	// roleSettings are the app role's own `ALTER ROLE ... SET` rows, in the order PostgREST applies them.
	roleSettings [][2]string
	hookActor    bool
}

var infos sync.Map // *pgx.Conn -> *connInfo

// The hook-actor function is found in the catalog, not by to_regprocedure: that needs USAGE on the auth
// schema, which the login itself (NOINHERIT) does not hold. Only the role it switches to does.
const loginCheckSQL = `SELECT r.rolname, r.rolsuper, r.rolbypassrls,
       pg_catalog.pg_has_role(current_user, '` + AppRole + `', 'SET'),
       EXISTS (SELECT 1 FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
                WHERE n.nspname = 'auth' AND p.proname = 'emit_hook_actor' AND p.pronargs = 0)
  FROM pg_catalog.pg_roles r WHERE r.rolname = current_user`

const roleSettingsSQL = `SELECT s.setconfig FROM pg_catalog.pg_db_role_setting s
 WHERE s.setrole = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = '` + AppRole + `')
   AND s.setdatabase IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()))
 ORDER BY s.setdatabase`

// CheckLogin is the AfterConnect check of design 3.6: not a superuser, not BYPASSRLS, and able to
// SET ROLE to the app role. It also reads the per-connection facts later calls use. A failing
// connection is closed by the pool and the caller sees a *LoginError.
func CheckLogin(ctx context.Context, conn *pgx.Conn) error {
	_, err := infoFor(ctx, conn)
	return err
}

func infoFor(ctx context.Context, conn *pgx.Conn) (*connInfo, error) {
	if v, ok := infos.Load(conn); ok {
		return v.(*connInfo), nil
	}
	var login string
	var super, bypass, canSet, actor bool
	// Simple protocol: these run once per connection, and nothing about them is worth a named statement.
	if err := conn.QueryRow(ctx, loginCheckSQL, pgx.QueryExecModeSimpleProtocol).Scan(&login, &super, &bypass, &canSet, &actor); err != nil {
		return nil, fmt.Errorf("txwrite: checking the data login: %w", err)
	}
	switch {
	case super:
		return nil, &LoginError{Login: login, Reason: "it is a superuser"}
	case bypass:
		return nil, &LoginError{Login: login, Reason: "it bypasses row level security"}
	case !canSet:
		return nil, &LoginError{Login: login, Reason: "it cannot SET ROLE " + AppRole}
	}
	info := &connInfo{hookActor: actor}
	settings, err := readRoleSettings(ctx, conn)
	if err != nil {
		return nil, err
	}
	info.roleSettings = settings
	if !actor {
		logrus.WithField("login", login).Warn("txwrite: auth.emit_hook_actor() is absent, so writes on this connection carry no actor marker for after hooks")
	}
	infos.Store(conn, info)
	return info, nil
}

func readRoleSettings(ctx context.Context, conn *pgx.Conn) ([][2]string, error) {
	rows, err := conn.Query(ctx, roleSettingsSQL, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, fmt.Errorf("txwrite: reading role settings: %w", err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var configs []string
		if err := rows.Scan(&configs); err != nil {
			return nil, fmt.Errorf("txwrite: reading role settings: %w", err)
		}
		for _, kv := range configs {
			if name, value, ok := strings.Cut(kv, "="); ok {
				out = append(out, [2]string{name, value})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("txwrite: reading role settings: %w", err)
	}
	return out, nil
}

func forget(conn *pgx.Conn) { infos.Delete(conn) }

// PoolConfig is the pool configuration of the path: the login check on every new connection and the
// per-connection facts dropped when it closes. A DSN carrying default_query_exec_mode=exec (a pooler
// in transaction mode in front) is honoured, since every statement here is also valid without named
// prepared statements.
func PoolConfig(dsn string, maxConns int32) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.AfterConnect = CheckLogin
	cfg.BeforeClose = forget
	return cfg, nil
}

// probeTimeout bounds the start-up check. A database that is merely slow to come up must not stop the
// process, so only a refused login ends the pool here; anything else leaves a lazy pool that checks
// each connection as it opens.
const probeTimeout = 3 * time.Second

// OpenPool opens the data pool. It returns a *LoginError, with no pool, when the login is not one the
// path may use, so the caller leaves the path off and logs why.
func OpenPool(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := PoolConfig(dsn, maxConns)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := pool.Acquire(probe)
	if err == nil {
		conn.Release()
		return pool, nil
	}
	var login *LoginError
	if errors.As(err, &login) {
		pool.Close()
		return nil, login
	}
	logrus.WithError(err).Warn("txwrite: the data database is not reachable yet, each connection is checked as it opens")
	return pool, nil
}
