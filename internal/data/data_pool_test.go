package data

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/testutil"
	"github.com/supatype/server/internal/txwrite"
)

func TestDataPoolIsOffWithoutItsOwnDSN(t *testing.T) {
	// The admin DSN must not stand in: it is an owner or superuser login.
	r, err := Open(context.Background(), &config.Config{SQLDatabaseURL: "postgres://admin:x@127.0.0.1:1/none", DataPoolMaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := r.DataPool(); !errors.Is(err, ErrNoDataPool) {
		t.Fatalf("DataPool: want ErrNoDataPool, got %v", err)
	}
	var nilRes *Resources
	if _, err := nilRes.DataPool(); !errors.Is(err, ErrNoDataPool) {
		t.Fatalf("nil Resources: want ErrNoDataPool, got %v", err)
	}
}

func TestDataPoolOpensOnItsOwnDSNWithTheConfiguredSize(t *testing.T) {
	r, err := Open(context.Background(), &config.Config{DataDatabaseURL: "postgres://authenticator:x@127.0.0.1:1/none", DataPoolMaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := r.DataPool()
	if err != nil || pool == nil {
		t.Fatalf("DataPool = %v, %v", pool, err)
	}
	if got := pool.Config().MaxConns; got != 2 {
		t.Errorf("MaxConns = %d, want 2", got)
	}
	if got := pool.Config().ConnConfig.User; got != "authenticator" {
		t.Errorf("connects as %q", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.DataPool(); !errors.Is(err, ErrNoDataPool) {
		t.Errorf("after Close: want ErrNoDataPool, got %v", err)
	}
}

// A login the path refuses leaves the path off and the process up.
func TestARefusedDataLoginLeavesThePathOffAndTheProcessUp(t *testing.T) {
	original := openDataPool
	t.Cleanup(func() { openDataPool = original })
	openDataPool = func(context.Context, string, int32) (*pgxpool.Pool, error) {
		return nil, &txwrite.LoginError{Login: "postgres", Reason: "it is a superuser"}
	}
	r, err := Open(context.Background(), &config.Config{DataDatabaseURL: "postgres://postgres:x@127.0.0.1:1/none", DataPoolMaxConns: 4})
	if err != nil {
		t.Fatalf("a refused data login must not stop the process: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := r.DataPool(); !errors.Is(err, ErrNoDataPool) {
		t.Fatalf("want ErrNoDataPool, got %v", err)
	}
}

func TestAnUnparseableDataDSNStopsStart(t *testing.T) {
	if _, err := Open(context.Background(), &config.Config{DataDatabaseURL: "postgres://%zz", DataPoolMaxConns: 4}); err == nil {
		t.Fatal("a malformed DSN is a configuration mistake")
	}
}

func TestReleaseIdleClosesTheDataPoolsIdleConnections(t *testing.T) {
	cfg, err := conf.LoadGlobalKeepingEnv("../../hack/test.env")
	if err != nil {
		t.Fatal(err)
	}
	original := openDataPool
	t.Cleanup(func() { openDataPool = original })
	openDataPool = func(ctx context.Context, dsn string, _ int32) (*pgxpool.Pool, error) { return pgxpool.New(ctx, dsn) }
	r, err := Open(context.Background(), &config.Config{DataDatabaseURL: cfg.DB.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool, err := r.DataPool()
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := pool.Stat().TotalConns(); got != 1 {
		t.Fatalf("a used connection should stay open, got %d", got)
	}

	r.ReleaseIdle()

	testutil.Eventually(t, "the idle connection to close", func() bool { return pool.Stat().TotalConns() == 0 })
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("a request that is still draining must be answered: %v", err)
	}
}

func TestReleaseIdleWithoutADataPool(t *testing.T) {
	var none *Resources
	none.ReleaseIdle()
	(&Resources{}).ReleaseIdle()
}
