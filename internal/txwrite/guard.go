package txwrite

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// resolveNoRow explains a write that gave no row back. A plain read in the same transaction that
// cannot see a row matching match means the row is not there for this caller (404). One that can see
// it means the table's UPDATE or DELETE policy, or the lock's, refused it (403), because a row hidden
// from a write is not hidden from a read (design finding 3). path names the row of the request.
func resolveNoRow(ctx context.Context, tx pgx.Tx, t Table, match map[string]string, path string) error {
	sql, args := visibleSQL(t, match)
	var one int
	err := tx.QueryRow(ctx, sql, args...).Scan(&one)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errNotFound(path)
	case err != nil:
		return err
	}
	return errForbidden(path)
}

// LockGuard is a Plan.Guard that locks the row match names, as the caller, with SELECT ... FOR UPDATE.
// The caller's UPDATE policy therefore has to pass for the row, which is how a nested update checks
// the parent before it touches a child. A row the caller cannot see answers 404 not_found and one it
// can see but not lock answers 403 forbidden, both with an empty path (the call as a whole is at
// fault, not a row of it). Every column of match has to be a column of t.Columns.
func LockGuard(t Table, match map[string]string) func(ctx context.Context, tx pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		if err := checkMatch(t, match); err != nil {
			return err
		}
		sql, args := lockRowSQL(t, match)
		var one int
		err := tx.QueryRow(ctx, sql, args...).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return resolveNoRow(ctx, tx, t, match, "")
		}
		return err
	}
}

// checkMatch refuses a match that names nothing, or a column the table does not have, before any SQL
// is built from it.
func checkMatch(t Table, match map[string]string) error {
	if len(match) == 0 {
		return errInvalidInput("the guard names no row")
	}
	for name := range match {
		if _, ok := t.Columns[name]; !ok {
			return errInvalidInput(fmt.Sprintf("the guard matches on %q, which the table does not have", name))
		}
	}
	return nil
}
