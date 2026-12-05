package txwrite

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A write the database refuses as read-only is the plan limit refusal on a Cloud server. Anywhere else
// it stays what it was, an internal error, because the server cannot say why the database is read-only.
func TestAReadOnlyWriteIsThePlanLimitRefusalOnlyWhenManaged(t *testing.T) {
	err := fmt.Errorf("insert: %w", &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"})

	got := New(Config{Managed: true}).mapErr(err, "k", nil)
	if got.Status != http.StatusForbidden || got.Code != "database_limit_reached" {
		t.Errorf("managed: %d %s, want 403 database_limit_reached", got.Status, got.Code)
	}
	if got.Message == "" {
		t.Error("managed: the refusal says nothing about why")
	}

	own := New(Config{}).mapErr(err, "k", nil)
	if own.Status != http.StatusInternalServerError || own.Code != CodeInternal {
		t.Errorf("self-hosted: %d %s, want 500 %s", own.Status, own.Code, CodeInternal)
	}
}
