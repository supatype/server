package txwrite

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

// A write transaction must not name READ WRITE: that overrides the login's
// default_transaction_read_only, which is how Supatype Cloud makes a project read-only, and the
// write would go through. Seen against a real server: with the login read-only, a transaction
// begun READ WRITE still inserted.
func TestAWriteTransactionLeavesItsAccessModeToTheLogin(t *testing.T) {
	if got := accessMode(BeginOptions{}); got != "" {
		t.Fatalf("a write transaction names access mode %q, want none so the login's default applies", got)
	}
}

func TestAReadTransactionIsReadOnly(t *testing.T) {
	if got := accessMode(BeginOptions{ReadOnly: true}); got != pgx.ReadOnly {
		t.Fatalf("a read transaction names access mode %q, want %q", got, pgx.ReadOnly)
	}
}
