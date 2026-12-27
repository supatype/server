package changelog

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// The SQLSTATEs and the allowlist message were measured on supatype/postgres:latest (2026-11-03).
func TestUnsupportedReasons(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: "55000", Message: `logical decoding requires "wal_level" >= "logical"`}, "wal_level is not logical"},
		{&pgconn.PgError{Code: "58P01", Message: `could not access file "wal2json"`}, "the wal2json output plugin is not installed"},
		{&pgconn.PgError{Code: "42501", Message: "permission denied to use replication slots"}, "the database role may not use replication slots"},
		{&pgconn.PgError{Code: "42501", Message: `library "wal2json" may not be used as an output plugin`}, "wal2json is not in output_plugin_libraries"},
		{&pgconn.PgError{Code: "55000", Message: `logical decoding requires wal_level >= logical`}, "wal_level is not logical"},
		{&pgconn.PgError{Code: "55000", Message: `replication slots can only be used if wal_level >= replica`}, "wal_level is not logical"},
		{fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "55000", Message: `logical decoding requires wal_level >= logical`}), "wal_level is not logical"},
		// An invalidated slot is replaced, so none of the ways Postgres refuses one is permanent.
		{&pgconn.PgError{Code: "55000", Message: `can no longer access replication slot "supatype_hooks"`}, ""},
		{&pgconn.PgError{Code: "55000", Message: `can no longer get changes from replication slot "supatype_hooks"`}, ""},
		{&pgconn.PgError{Code: "55000", Message: `replication slot "supatype_hooks" cannot be advanced`}, ""},
		{&pgconn.PgError{Code: "58P01", Message: `requested WAL segment 000000010000000000000001 has already been removed`}, ""},
		{&pgconn.PgError{Code: "08006", Message: "connection failure"}, ""},
		{errors.New("dial tcp: refused"), ""},
	}
	for _, tc := range cases {
		if got := unsupportedReason(tc.err); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
	var unsupported *UnsupportedError
	if !errors.As(classify(cases[0].err), &unsupported) {
		t.Error("an unsupported database must classify as UnsupportedError")
	}
	if errors.As(classify(errors.New("dial tcp: refused")), &unsupported) {
		t.Error("a lost connection is transient, not unsupported")
	}
}
