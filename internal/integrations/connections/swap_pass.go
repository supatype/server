package connections

import (
	"context"
	"errors"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// swapOutcome is what the renewal pass's swap step did for one connection.
type swapOutcome int

const (
	swapNone      swapOutcome = iota // not due for a swap, or one is in flight; renewal goes on
	swapDone                         // the stored key was exchanged
	swapStopped                      // the swap was interrupted or the connection needs the owner; renewal is skipped
	swapRetrying                     // the swap failed for a reason that may clear; tried again after a backoff
	swapContended                    // another replica or call holds the row; renewal is skipped this pass
)

// swappable says whether an integration can have its stored key swapped by the renewal pass.
func swappable(it spec.Integration) bool {
	c := it.Connection
	return c != nil && c.Swap != nil && c.KeyURL != "" && c.Obtain != "static"
}

// passable says whether the renewal pass has anything to do for an integration's connections.
func passable(it spec.Integration) bool {
	return renewable(it) || swappable(it)
}

// swapDue is the rule for when the renewal pass swaps a stored key. The connection must be active,
// not static, and its swap not done. Then it is due when either
//   - its key never expires (an imported long-lived key) and no swap is in flight, or
//   - a swap is recorded as attempted and has gone stale, so it is marked interrupted.
//
// A fresh attempt is left alone. A failed swap on a key that expires is not retried by the pass.
func swapDue(row *store.Connection, now time.Time) bool {
	if row.State != store.ConnectionActive || row.KeyKind == "static" {
		return false
	}
	sw := row.KeySwap
	if sw == nil {
		return row.KeyExpiresAt == nil
	}
	switch sw.State {
	case store.KeySwapAttempted:
		return !sw.AttemptedAt.After(now.Add(-swapStaleAfter))
	case store.KeySwapFailed:
		return row.KeyExpiresAt == nil
	}
	return false
}

// swapStep runs the one-off swap for a connection when it is due. It never returns an error: the
// outcome says whether renewal should go on.
func (m *Manager) swapStep(ctx context.Context, it spec.Integration, tenant string) swapOutcome {
	if !swappable(it) {
		return swapNone
	}
	id := connKey(it.Name, tenant)
	if m.backoff.waiting(id, m.now()) {
		return swapContended
	}
	due, err := m.swapIsDue(ctx, it.Name, tenant)
	if err != nil {
		return m.swapFailed(it.Name, tenant, err)
	}
	if !due {
		return swapNone
	}
	err = m.SwapKey(ctx, it.Name, tenant)
	switch {
	case err == nil:
		return swapDone
	case errors.Is(err, ErrSwapInterrupted), errors.Is(err, ErrNeedsReauth):
		return swapStopped
	case errors.Is(err, ErrSwapInProgress):
		return swapContended
	}
	return m.swapFailed(it.Name, tenant, err)
}

// swapIsDue reads the connection under a short lock and applies swapDue. A row held by another
// replica is not due; a missing row is not due either.
func (m *Manager) swapIsDue(ctx context.Context, integration, tenant string) (bool, error) {
	lock, err := m.store.LockConnection(ctx, integration, tenant, false)
	if errors.Is(err, store.ErrConnectionLocked) || errors.Is(err, store.ErrNoConnection) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Rollback(ctx)
	return swapDue(lock.Row(), m.now()), nil
}

// swapFailed logs a swap that could not finish, with the integration and tenant only, and backs the
// connection off so the pass tries again later.
func (m *Manager) swapFailed(integration, tenant string, err error) swapOutcome {
	var se *StatusError
	status := 0
	if errors.As(err, &se) {
		status = se.Status
	}
	m.log.WithFields(logFields(integration, tenant, status)).Warn("key swap in the renewal pass did not finish and will be retried")
	m.backoff.fail(connKey(integration, tenant), m.now())
	return swapRetrying
}
