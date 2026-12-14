package serverdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

var errQueryRefused = errors.New("query refused")

// refusingConnector hands out connections that open fine and refuse every query.
type refusingConnector struct{}

func (refusingConnector) Connect(context.Context) (driver.Conn, error) { return refusingConn{}, nil }
func (refusingConnector) Driver() driver.Driver                        { return refusingDriver{} }

type refusingDriver struct{}

func (refusingDriver) Open(string) (driver.Conn, error) { return refusingConn{}, nil }

type refusingConn struct{}

func (refusingConn) Prepare(string) (driver.Stmt, error) { return nil, errQueryRefused }
func (refusingConn) Close() error                        { return nil }
func (refusingConn) Begin() (driver.Tx, error)           { return nil, errQueryRefused }
func (refusingConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, errQueryRefused
}

func TestTakingTheLockFailsWhenTheDatabaseRefusesTheQuery(t *testing.T) {
	db := sql.OpenDB(refusingConnector{})
	defer db.Close()
	lock, acquired, err := TryAdvisoryLock(context.Background(), db, "serverdb_refused")
	if !errors.Is(err, errQueryRefused) || acquired || lock != nil {
		t.Errorf("want the query error and no lock, got lock=%v acquired=%v err=%v", lock, acquired, err)
	}
}

func TestTakingTheLockFailsWhenThePoolHasNoConnection(t *testing.T) {
	db := sql.OpenDB(refusingConnector{})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	lock, acquired, err := TryAdvisoryLock(context.Background(), db, "serverdb_closed")
	if err == nil || acquired || lock != nil {
		t.Errorf("want an error and no lock, got lock=%v acquired=%v err=%v", lock, acquired, err)
	}
}

func TestALockHeldBySomeoneElseIsNotTakenAndIsNotAnError(t *testing.T) {
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN to run the advisory lock test against Postgres")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	name := fmt.Sprintf("serverdb_test_held_%d", time.Now().UnixNano())

	first, acquired, err := TryAdvisoryLock(ctx, db, name)
	if err != nil || !acquired {
		t.Fatalf("want the first lock, got acquired=%v err=%v", acquired, err)
	}
	second, acquired, err := TryAdvisoryLock(ctx, db, name)
	if err != nil || acquired || second != nil {
		t.Errorf("want no second lock and no error, got lock=%v acquired=%v err=%v", second, acquired, err)
	}
	if _, err := first.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if first.Alive(ctx) {
		t.Error("a released lock reports its connection alive")
	}
}
