package connections

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// Errors of a key swap.
var (
	// ErrSwapNotConfigured: the integration declares no swap request.
	ErrSwapNotConfigured = errors.New("connections: integration has no key swap settings")
	// ErrSwapInProgress: another swap of this connection started a moment ago and has not finished.
	ErrSwapInProgress = errors.New("connections: a key swap of this connection is in progress")
	// ErrSwapInterrupted: an earlier swap was sent and never recorded as finished, so the old key may
	// already be dead. It is not sent again; the connection is marked needs_reauth so the next
	// sign-in obtains a fresh pair of keys.
	ErrSwapInterrupted = errors.New("connections: an earlier key swap did not finish")
)

// SwapKey exchanges the stored key once, through the integration's swap request ({key} is the stored
// key), and stores the key it returns. It is a one-off: a connection whose swap is done is left alone
// and nil is returned.
//
// The swap can invalidate the old key at the outside service, so its start is written and committed
// before the request is sent. If the process dies between the send and the answer, the next call sees
// an attempt with no result, marks the connection needs_reauth and refuses (ErrSwapInterrupted)
// instead of sending a key that may no longer work. A refusal by the outside service is recorded as failed, and the swap may be tried again.
func (m *Manager) SwapKey(ctx context.Context, integration, tenant string) error {
	it, conn, err := m.integrationSpec(integration)
	if err != nil {
		return err
	}
	if conn.Swap == nil || conn.KeyURL == "" {
		return fmt.Errorf("%w: integration %s", ErrSwapNotConfigured, integration)
	}
	if err := checkTenant(it, tenant); err != nil {
		return err
	}
	target, err := spec.Expand(conn.KeyURL, map[string]string{spec.VarTenant: tenant})
	if err != nil {
		return fmt.Errorf("integration %s keyUrl: %w", integration, err)
	}
	current, done, err := m.beginSwap(ctx, integration, tenant)
	if err != nil || done {
		return err
	}
	form, err := m.fillForm(conn.Swap.Form, map[string]string{spec.VarTenant: tenant, spec.VarKey: current})
	if err != nil {
		return m.finishSwap(ctx, integration, tenant, store.KeySwapFailed, nil, fmt.Errorf("integration %s swap form: %w", integration, err))
	}
	return m.sendSwap(ctx, conn, integration, tenant, target, form)
}

// beginSwap reads the connection under the lock, decides whether a swap may go ahead, opens the
// current key and records the attempt before anything is sent. done is true when the swap was
// already completed earlier.
func (m *Manager) beginSwap(ctx context.Context, integration, tenant string) (key string, done bool, err error) {
	lock, err := m.store.LockConnection(ctx, integration, tenant, false)
	if err != nil {
		if errors.Is(err, store.ErrConnectionLocked) {
			return "", false, ErrSwapInProgress
		}
		return "", false, err
	}
	defer lock.Rollback(ctx)
	row := lock.Row()
	switch row.State {
	case store.ConnectionNeedsReauth:
		return "", false, ErrNeedsReauth
	case store.ConnectionRemoved:
		return "", false, ErrRemoved
	}
	if sw := row.KeySwap; sw != nil {
		switch sw.State {
		case store.KeySwapDone:
			return "", true, nil
		case store.KeySwapAttempted:
			if m.now().Sub(sw.AttemptedAt) < swapStaleAfter {
				return "", false, ErrSwapInProgress
			}
			return "", false, m.markSwapInterrupted(ctx, lock, integration, tenant)
		}
	}
	if row.KeySealed == nil || *row.KeySealed == "" {
		return "", false, ErrNoConnection
	}
	plain, err := m.cipher.Open(row.ID, PurposeKey, *row.KeySealed)
	if err != nil {
		return "", false, fmt.Errorf("integration %s connection %s: %w", integration, row.ID, err)
	}
	if err := lock.SetKeySwap(ctx, store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: m.now()}); err != nil {
		return "", false, err
	}
	if err := lock.Commit(ctx); err != nil {
		return "", false, err
	}
	return string(plain), false, nil
}

// markSwapInterrupted records, under the lock already held, that a swap was sent and never finished.
// The old key may be dead and nothing is sent again, so the connection is marked needs_reauth and the
// next sign-in obtains a fresh pair of keys. It always returns an error: ErrSwapInterrupted, joined
// with the store's error when the mark could not be written.
func (m *Manager) markSwapInterrupted(ctx context.Context, lock store.ConnectionLock, integration, tenant string) error {
	err := lock.SetState(ctx, store.ConnectionNeedsReauth)
	if err == nil {
		err = lock.Commit(ctx)
	}
	if err != nil {
		m.log.WithFields(logFields(integration, tenant, 0)).Error("interrupted key swap could not be marked as needing the owner")
		return errors.Join(ErrSwapInterrupted, err)
	}
	m.backoff.clear(connKey(integration, tenant))
	m.log.WithFields(logFields(integration, tenant, 0)).Warn("key swap was interrupted; connection needs the owner to connect again")
	return ErrSwapInterrupted
}

// sendSwap sends the swap and records what came of it. A transport failure leaves the attempt marked
// as it is: whether the request arrived is not known.
func (m *Manager) sendSwap(ctx context.Context, conn spec.Connection, integration, tenant, target string, form url.Values) error {
	status, body, err := m.postForm(ctx, target, form)
	if err != nil {
		m.log.WithFields(logFields(integration, tenant, 0)).Error("key swap was sent and no answer arrived")
		return err
	}
	if status < 200 || status > 299 {
		m.log.WithFields(logFields(integration, tenant, status)).Warn("key swap was refused")
		return m.finishSwap(ctx, integration, tenant, store.KeySwapFailed, nil, &StatusError{Integration: integration, Status: status})
	}
	got, err := parseIssued(body, conn.Response, m.now())
	if err != nil {
		m.log.WithFields(logFields(integration, tenant, status)).Error("key swap was accepted and its answer carried no key")
		return fmt.Errorf("integration %s: %w", integration, err)
	}
	return m.finishSwap(ctx, integration, tenant, store.KeySwapDone, &got, nil)
}

// finishSwap takes the lock again, waiting for it, and writes the result: the new key when there is
// one, else the failed mark. cause, when set, is returned after the write.
func (m *Manager) finishSwap(ctx context.Context, integration, tenant, state string, got *issued, cause error) error {
	lock, err := m.store.LockConnection(ctx, integration, tenant, true)
	if err != nil {
		m.log.WithFields(logFields(integration, tenant, 0)).Error("key swap result could not be recorded")
		return errors.Join(cause, err)
	}
	defer lock.Rollback(ctx)
	swap := store.KeySwap{State: state, AttemptedAt: m.now()}
	if got != nil {
		err = m.storeIssued(ctx, lock, *got, &swap)
	} else if err = lock.SetKeySwap(ctx, swap); err == nil {
		err = lock.Commit(ctx)
	}
	if err != nil {
		m.log.WithFields(logFields(integration, tenant, 0)).Error("key swap result could not be recorded")
		return errors.Join(cause, err)
	}
	m.backoff.clear(connKey(integration, tenant))
	return cause
}

// Remove marks a tenant's connection removed and clears both sealed columns, as an uninstall topic
// asks. The row stays, so the tenant's data can still be erased by its own request. A tenant with no
// connection is already as removed as it can be, and is not an error. It does not read the
// integration's definition, so it still works for an integration that left the manifest.
func (m *Manager) Remove(ctx context.Context, integration, tenant string) error {
	lock, err := m.store.LockConnection(ctx, integration, tenant, true)
	if errors.Is(err, store.ErrNoConnection) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Rollback(ctx)
	if err := lock.Remove(ctx); err != nil {
		return err
	}
	if err := lock.Commit(ctx); err != nil {
		return err
	}
	m.backoff.clear(connKey(integration, tenant))
	m.log.WithFields(logFields(integration, tenant, 0)).Info("connection removed")
	return nil
}
