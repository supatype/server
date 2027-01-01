package connections

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	// DefaultRenewMargin is how long before expiry a key is renewed when the definition's renew block
	// names no margin of its own. The renewal pass runs every minute, so ten minutes leaves several
	// tries (with backoff) before the key actually stops working.
	DefaultRenewMargin = 10 * time.Minute

	// renewBatch is the most connections one integration renews in one pass; the rest wait for the
	// next minute. One tenant is renewed at a time, so this bounds how long a pass runs.
	renewBatch = 100

	// swapStaleAfter is how long a key swap marked attempted keeps its connection out of renewal. A
	// swap that has not finished by then is treated as abandoned.
	swapStaleAfter = 10 * time.Minute

	// backoffBase and backoffMax pace the retries of one connection after a failed renewal: one
	// minute, then doubling, never more than half an hour.
	backoffBase = time.Minute
	backoffMax  = 30 * time.Minute
	// backoffMaxShift keeps the doubling from overflowing before the cap applies.
	backoffMaxShift = 6
)

// renewOutcome is what one connection's renewal came to.
type renewOutcome int

const (
	outcomeSkipped  renewOutcome = iota // not due any more, locked by another replica, or waiting out a backoff
	outcomeRenewed                      // a new key is stored
	outcomeReauth                       // a final status marked the connection needs_reauth
	outcomeRetrying                     // failed for a reason that may clear; tried again after a backoff
)

// RenewReport counts what one RenewDue pass did, for logs and tests. It holds counts only.
type RenewReport struct {
	Renewed  int
	Reauth   int
	Retrying int
	Skipped  int
	// Swapped counts one-off key swaps that finished; SwapInterrupted counts connections whose swap was
	// interrupted or that need the owner, and so were not renewed.
	Swapped         int
	SwapInterrupted int
}

func (r *RenewReport) add(o renewOutcome) {
	switch o {
	case outcomeRenewed:
		r.Renewed++
	case outcomeReauth:
		r.Reauth++
	case outcomeRetrying:
		r.Retrying++
	default:
		r.Skipped++
	}
}

// merge adds another pass's counts to this one.
func (r *RenewReport) merge(o RenewReport) {
	r.Swapped += o.Swapped
	r.SwapInterrupted += o.SwapInterrupted
	r.Renewed += o.Renewed
	r.Reauth += o.Reauth
	r.Retrying += o.Retrying
	r.Skipped += o.Skipped
}

type retryState struct {
	fails int
	next  time.Time
}

// backoffTable remembers, in this process, when a failing connection may be tried again. It is not
// shared between replicas: the row lock keeps two from renewing at once, and a replica that takes
// over simply tries on its own schedule.
type backoffTable struct {
	mu   sync.Mutex
	next map[string]retryState
}

func (b *backoffTable) waiting(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.next[key]
	return ok && now.Before(st.next)
}

func (b *backoffTable) fail(key string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.next[key]
	st.fails++
	delay := backoffBase << min(st.fails-1, backoffMaxShift)
	if delay > backoffMax {
		delay = backoffMax
	}
	st.next = now.Add(delay)
	b.next[key] = st
}

func (b *backoffTable) clear(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.next, key)
}

func connKey(integration, tenant string) string { return integration + "\x00" + tenant }

func logFields(integration, tenant string, status int) logrus.Fields {
	return logrus.Fields{"component": "integrations", "integration": integration, "tenant": tenant, "status": status}
}

func renewMargin(r *spec.Renew) time.Duration {
	if r.BeforeSeconds > 0 {
		return time.Duration(r.BeforeSeconds) * time.Second
	}
	return DefaultRenewMargin
}

// RenewDue renews every stored key that expires within its renewal margin. Each integration with a
// renew block is looked at in turn, and each connection one at a time, under a row lock that another
// replica skips, so one key is never renewed twice at once.
//
// A status listed in the definition's finalStatus marks the connection needs_reauth. Any other
// failure (5xx, 429, a network error, an answer with no key) is retried after a backoff and never
// changes the connection: the tenant keeps working on its old key until that key really expires. Only a
// failure to list the due connections is returned; per-connection outcomes are logged as counts.
func (m *Manager) RenewDue(ctx context.Context) (RenewReport, error) {
	var report RenewReport
	set := m.set()
	if set == nil {
		return report, nil
	}
	names := slices.Sorted(maps.Keys(set.Integrations))
	var errs []error
	for _, name := range names {
		it := set.Integrations[name]
		if !passable(it) {
			continue
		}
		part, err := m.renewIntegration(ctx, it)
		report.merge(part)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return report, errors.Join(errs...)
}

// renewable says whether an integration has stored keys that can be renewed.
func renewable(it spec.Integration) bool {
	return it.Connection != nil && it.Connection.Renew != nil && it.Connection.Obtain != "static"
}

// ErrRenewalFailed is what RenewTenant returns when the renewal could not finish and will be tried
// again later. It carries no cause: that may name the outside service's reply.
var ErrRenewalFailed = errors.New("connections: renewal failed")

// RenewTenant renews one tenant's stored key now, the way the periodic pass would: under the same
// row lock, with the same backoff, and only when the key is within its renewal margin. A key that is
// not due, is being renewed by another replica, or is waiting out a backoff is left as stored and
// nil is returned, because the key still works. An integration with nothing to renew is also nil.
// ErrNeedsReauth means the renewal was refused for good; ErrRenewalFailed means it failed and will
// be retried.
func (m *Manager) RenewTenant(ctx context.Context, integration, tenant string) error {
	set := m.set()
	if set == nil {
		return nil
	}
	it, ok := set.Integration(integration)
	if !ok || !renewable(it) {
		return nil
	}
	switch m.renewOne(ctx, it, tenant) {
	case outcomeReauth:
		return ErrNeedsReauth
	case outcomeRetrying:
		return ErrRenewalFailed
	}
	return nil
}

func (m *Manager) renewIntegration(ctx context.Context, it spec.Integration) (RenewReport, error) {
	var report RenewReport
	refs, err := m.store.DueConnections(ctx, m.dueQuery(it))
	if err != nil {
		return report, fmt.Errorf("integration %s: %w", it.Name, err)
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			break
		}
		m.passOne(ctx, it, ref.Tenant, &report)
	}
	if report.Renewed+report.Reauth+report.Retrying+report.Swapped+report.SwapInterrupted > 0 {
		m.log.WithFields(logrus.Fields{
			"integration": it.Name, "renewed": report.Renewed, "needs_reauth": report.Reauth,
			"retrying": report.Retrying, "skipped": report.Skipped,
			"swapped": report.Swapped, "swap_interrupted": report.SwapInterrupted,
		}).Info("connection renewal pass")
	}
	return report, nil
}

// dueQuery is the list of connections one integration's pass looks at. An integration with no renew
// block has no expiry margin, so only swaps can make a connection due.
func (m *Manager) dueQuery(it spec.Integration) store.DueQuery {
	now := m.now()
	q := store.DueQuery{
		Integration:     it.Name,
		SwapStaleBefore: now.Add(-swapStaleAfter),
		Swap:            swappable(it),
		Limit:           renewBatch,
	}
	renew := it.Connection.Renew
	if renew == nil {
		return q
	}
	q.ExpiresBefore = now.Add(renewMargin(renew))
	if renew.KeepAliveSeconds > 0 {
		kept := now.Add(-time.Duration(renew.KeepAliveSeconds) * time.Second)
		q.KeptBefore = &kept
	}
	return q
}

// passOne runs one connection's turn in the pass: the swap first, then the renewal. A swap that was
// interrupted, or that found the connection needing the owner, ends the turn without a renewal.
func (m *Manager) passOne(ctx context.Context, it spec.Integration, tenant string, report *RenewReport) {
	switch m.swapStep(ctx, it, tenant) {
	case swapStopped:
		report.SwapInterrupted++
		return
	case swapRetrying:
		report.Retrying++
		return
	case swapContended:
		report.Skipped++
		return
	case swapDone:
		report.Swapped++
	}
	if renewable(it) {
		report.add(m.renewOne(ctx, it, tenant))
	}
}

// renewOne renews one connection and says how it went. It never returns an error: every failure is
// logged with the integration, tenant and status only, and ends as an outcome.
func (m *Manager) renewOne(ctx context.Context, it spec.Integration, tenant string) renewOutcome {
	conn := *it.Connection
	id := connKey(it.Name, tenant)
	if m.backoff.waiting(id, m.now()) {
		return outcomeSkipped
	}
	lock, err := m.store.LockConnection(ctx, it.Name, tenant, false)
	if err != nil {
		if !errors.Is(err, store.ErrConnectionLocked) && !errors.Is(err, store.ErrNoConnection) {
			return m.retryLater(it.Name, tenant, 0, "renewal could not lock the connection")
		}
		return outcomeSkipped
	}
	defer lock.Rollback(ctx)

	row := lock.Row()
	// The list was read before the lock: another replica may have renewed since, or the owner removed it.
	if !m.stillDue(row, conn.Renew) {
		return outcomeSkipped
	}
	if err := checkTenant(it, tenant); err != nil {
		return m.retryLater(it.Name, tenant, 0, "renewal skipped: tenant does not match the tenantPattern")
	}
	return m.renewLocked(ctx, lock, it, tenant)
}

// renewLocked sends the renewal for a due connection whose lock is held, and stores the key it returns.
func (m *Manager) renewLocked(ctx context.Context, lock store.ConnectionLock, it spec.Integration, tenant string) renewOutcome {
	conn := *it.Connection
	row := lock.Row()
	renewal, err := m.renewalSecret(row)
	if errors.Is(err, errNoRenewalSecret) {
		return m.noRenewalSecret(ctx, lock, it.Name, tenant)
	}
	if err != nil {
		return m.retryLater(it.Name, tenant, 0, "renewal secret could not be opened")
	}
	access, err := m.openKey(it.Name, row)
	if err != nil {
		return m.retryLater(it.Name, tenant, 0, "renewal secret could not be opened")
	}
	status, body, err := m.sendRenewal(ctx, it, conn, tenant, renewSecrets{access: access, renewal: renewal})
	if err != nil {
		return m.retryLater(it.Name, tenant, 0, "renewal could not reach the outside service")
	}
	if status < 200 || status > 299 {
		return m.renewRefused(ctx, lock, conn.Renew, it.Name, tenant, status)
	}
	got, err := parseIssued(body, conn.Response, m.now())
	if err != nil {
		return m.retryLater(it.Name, tenant, status, "renewal answer carried no key")
	}
	if err := m.storeIssued(ctx, lock, got, nil); err != nil {
		return m.retryLater(it.Name, tenant, status, "renewed key could not be stored")
	}
	m.backoff.clear(connKey(it.Name, tenant))
	return outcomeRenewed
}

// retryLater logs why a renewal failed, with the integration, tenant and status only, and backs the
// connection off so it is tried again later.
func (m *Manager) retryLater(integration, tenant string, status int, why string) renewOutcome {
	m.log.WithFields(logFields(integration, tenant, status)).Warn(why)
	m.backoff.fail(connKey(integration, tenant), m.now())
	return outcomeRetrying
}

// stillDue repeats, under the lock, the test the list made without it.
func (m *Manager) stillDue(row *store.Connection, renew *spec.Renew) bool {
	if row.State != store.ConnectionActive || row.KeyKind == "static" {
		return false
	}
	now := m.now()
	if sw := row.KeySwap; sw != nil && sw.State == store.KeySwapAttempted && sw.AttemptedAt.After(now.Add(-swapStaleAfter)) {
		return false
	}
	if row.KeyExpiresAt != nil && !row.KeyExpiresAt.After(now.Add(renewMargin(renew))) {
		return true
	}
	if renew.KeepAliveSeconds > 0 && row.LastRenewedAt != nil {
		return !row.LastRenewedAt.After(now.Add(-time.Duration(renew.KeepAliveSeconds) * time.Second))
	}
	return false
}

var errNoRenewalSecret = errors.New("connections: connection holds no renewal secret")

// renewalSecret opens the stored renewal secret. errNoRenewalSecret means the row holds none; any
// other error means it holds one that cannot be opened now (a missing encryption key), which is
// never treated as final.
func (m *Manager) renewalSecret(row *store.Connection) (string, error) {
	if row.RenewalSealed == nil || *row.RenewalSealed == "" {
		return "", errNoRenewalSecret
	}
	plain, err := m.cipher.Open(row.ID, PurposeRenewal, *row.RenewalSealed)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// noRenewalSecret handles a due connection that holds no renewal secret at all. While its key still
// works there is nothing to do but wait; once the key has expired nothing can renew it, and the owner
// has to connect again.
func (m *Manager) noRenewalSecret(ctx context.Context, lock store.ConnectionLock, integration, tenant string) renewOutcome {
	row := lock.Row()
	if row.KeyExpiresAt == nil || row.KeyExpiresAt.After(m.now()) {
		return m.retryLater(integration, tenant, 0, "renewal has no renewal secret to send")
	}
	return m.markNeedsReauth(ctx, lock, integration, tenant, 0)
}

// renewSecrets are the two stored values a renew form can use: {key} is the access key being
// replaced and {renewalKey} is the stored renewal key.
type renewSecrets struct {
	access  string
	renewal string
}

func (m *Manager) sendRenewal(ctx context.Context, it spec.Integration, conn spec.Connection, tenant string, sec renewSecrets) (int, []byte, error) {
	if conn.KeyURL == "" {
		return 0, nil, fmt.Errorf("integration %s renews through keyUrl and has none", it.Name)
	}
	target, err := spec.Expand(conn.KeyURL, map[string]string{spec.VarTenant: tenant})
	if err != nil {
		return 0, nil, err
	}
	form, err := m.fillForm(conn.Renew.Form, map[string]string{
		spec.VarTenant: tenant, spec.VarKey: sec.access, spec.VarRenewalKey: sec.renewal,
	})
	if err != nil {
		return 0, nil, err
	}
	return m.postForm(ctx, target, form)
}

// renewRefused applies the definition's rule to a refusal: a listed status is final, nothing else is.
func (m *Manager) renewRefused(ctx context.Context, lock store.ConnectionLock, renew *spec.Renew, integration, tenant string, status int) renewOutcome {
	if slices.Contains(renew.FinalStatus, status) {
		return m.markNeedsReauth(ctx, lock, integration, tenant, status)
	}
	return m.retryLater(integration, tenant, status, "renewal was refused and will be retried")
}

func (m *Manager) markNeedsReauth(ctx context.Context, lock store.ConnectionLock, integration, tenant string, status int) renewOutcome {
	err := lock.SetState(ctx, store.ConnectionNeedsReauth)
	if err == nil {
		err = lock.Commit(ctx)
	}
	if err != nil {
		return m.retryLater(integration, tenant, status, "could not mark the connection as needing the owner")
	}
	m.backoff.clear(connKey(integration, tenant))
	m.log.WithFields(logFields(integration, tenant, status)).Warn("connection needs the owner to connect again")
	return outcomeReauth
}

// storeIssued seals a new key against the locked row, writes it and commits. swap, when set, is the
// key swap bookkeeping to write with it.
func (m *Manager) storeIssued(ctx context.Context, lock store.ConnectionLock, got issued, swap *store.KeySwap) error {
	sealed, err := m.sealAll(lock.Row().ID, SaveRequest{Key: got.Key, Renewal: got.Renewal})
	if err != nil {
		return err
	}
	if err := lock.Update(ctx, store.ConnectionUpdate{
		Sealed: sealed, KeyExpiresAt: got.ExpiresAt, RenewalExpiresAt: got.RenewalExpiresAt,
		Scopes: got.Scopes, KeySwap: swap,
	}); err != nil {
		return err
	}
	return lock.Commit(ctx)
}
