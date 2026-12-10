package studiomembers

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
)

// The schema engine's remove_user_studio_membership raises this SQLSTATE for
// the last Studio admin, wrapped by whatever driver layer ran the call.
func TestIsLastAdminError(t *testing.T) {
	last := &pgconn.PgError{Code: "ST409"}
	assert.True(t, IsLastAdminError(last))
	assert.True(t, IsLastAdminError(fmt.Errorf("remove: %w", last)))
	assert.False(t, IsLastAdminError(&pgconn.PgError{Code: "42501"}))
	assert.False(t, IsLastAdminError(errors.New("ST409")))
	assert.False(t, IsLastAdminError(nil))
}
