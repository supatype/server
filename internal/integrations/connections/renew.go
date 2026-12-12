package connections

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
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
	names := make([]string, 0, len(set.Integrations))
	for name := range set.Integrations {
		names = append(names, name)
	}
	sort.Strings(names)
	var errs []error
	for _, name := range names {
		it := set.Integrations[name]
		if !renewable(it) {
			continue
		}
		part, err := m.renewIntegration(ctx, it)
		report.Renewed += part.Renewed
		report.Reauth += part.Reauth
		report.Retrying += part.Retrying
		report.Skipped += part.Skipped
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
	renew := it.Connection.Renew
	now := m.now()
	q := store.DueQuery{
		Integration:     it.Name,
		ExpiresBefore:   now.Add(renewMargin(renew)),
		SwapStaleBefore: now.Add(-swapStaleAfter),
		Limit:           renewBatch,
	}
	if renew.KeepAliveSeconds > 0 {
		kept := now.Add(-time.Duration(renew.KeepAliveSeconds) * time.Second)
		q.KeptBefore = &kept
	}
	refs, err := m.store.DueConnections(ctx, q)
	if err != nil {
		return report, fmt.Errorf("integration %s: %w", it.Name, err)
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			break
		}
		report.add(m.renewOne(ctx, it, ref.Tenant))
	}
	if report.Renewed+report.Reauth+report.Retrying > 0 {
		m.log.WithFields(logrus.Fields{
			"integration": it.Name, "renewed": report.Renewed, "needs_reauth": report.Reauth,
			"retrying": report.Retrying, "skipped": report.Skipped,
		}).Info("connection renewal pass")
	}
	return report, nil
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
			m.log.WithFields(logFields(it.Name, tenant, 0)).Warn("renewal could not lock the connection")
			return m.retryLater(id)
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
		m.log.WithFields(logFields(it.Name, tenant, 0)).Warn("renewal skipped: tenant does not match the tenantPattern")
		return m.retryLater(id)
	}
	renewal, err := m.renewalSecret(row)
	if errors.Is(err, errNoRenewalSecret) {
		return m.noRenewalSecret(ctx, lock, it.Name, tenant, id)
	}
	if err != nil {
		m.log.WithFields(logFields(it.Name, tenant, 0)).Warn("renewal secret could not be opened")
		return m.retryLater(id)
	}
	access, err := m.accessKey(row)
	if err != nil {
		m.log.WithFields(logFields(it.Name, tenant, 0)).Warn("renewal secret could not be opened")
		return m.retryLater(id)
	}
	status, body, err := m.sendRenewal(ctx, it, conn, tenant, renewSecrets{access: access, renewal: renewal})
	if err != nil {
		m.log.WithFields(logFields(it.Name, tenant, 0)).Warn("renewal could not reach the outside service")
		return m.retryLater(id)
	}
	if status < 200 || status > 299 {
		return m.renewRefused(ctx, lock, conn.Renew, it.Name, tenant, id, status)
	}
	got, err := parseIssued(body, conn.Response, m.now())
	if err != nil {
		m.log.WithFields(logFields(it.Name, tenant, status)).Warn("renewal answer carried no key")
		return m.retryLater(id)
	}
	if err := m.storeIssued(ctx, lock, got, nil); err != nil {
		m.log.WithFields(logFields(it.Name, tenant, status)).Warn("renewed key could not be stored")
		return m.retryLater(id)
	}
	m.backoff.clear(id)
	return outcomeRenewed
}

func (m *Manager) retryLater(id string) renewOutcome {
	m.backoff.fail(id, m.now())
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
func (m *Manager) noRenewalSecret(ctx context.Context, lock store.ConnectionLock, integration, tenant, id string) renewOutcome {
	row := lock.Row()
	if row.KeyExpiresAt == nil || row.KeyExpiresAt.After(m.now()) {
		m.log.WithFields(logFields(integration, tenant, 0)).Warn("renewal has no renewal secret to send")
		return m.retryLater(id)
	}
	return m.markNeedsReauth(ctx, lock, integration, tenant, id, 0)
}

// renewSecrets are the two stored values a renew form can use: {key} is the access key being
// replaced and {renewalKey} is the stored renewal key.
type renewSecrets struct {
	access  string
	renewal string
}

// accessKey opens the stored access key. A row with none, or one that cannot be opened now, is never
// treated as final.
func (m *Manager) accessKey(row *store.Connection) (string, error) {
	if row.KeySealed == nil || *row.KeySealed == "" {
		return "", ErrNoConnection
	}
	plain, err := m.cipher.Open(row.ID, PurposeKey, *row.KeySealed)
	if err != nil {
		return "", err
	}
	return string(plain), nil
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
func (m *Manager) renewRefused(ctx context.Context, lock store.ConnectionLock, renew *spec.Renew, integration, tenant, id string, status int) renewOutcome {
	if slices.Contains(renew.FinalStatus, status) {
		return m.markNeedsReauth(ctx, lock, integration, tenant, id, status)
	}
	m.log.WithFields(logFields(integration, tenant, status)).Warn("renewal was refused and will be retried")
	return m.retryLater(id)
}

func (m *Manager) markNeedsReauth(ctx context.Context, lock store.ConnectionLock, integration, tenant, id string, status int) renewOutcome {
	if err := lock.SetState(ctx, store.ConnectionNeedsReauth); err != nil {
		m.log.WithFields(logFields(integration, tenant, status)).Warn("could not mark the connection as needing the owner")
		return m.retryLater(id)
	}
	if err := lock.Commit(ctx); err != nil {
		m.log.WithFields(logFields(integration, tenant, status)).Warn("could not mark the connection as needing the owner")
		return m.retryLater(id)
	}
	m.backoff.clear(id)
	m.log.WithFields(logFields(integration, tenant, status)).Warn("connection needs the owner to connect again")
	return outcomeReauth
}

// storeIssued seals a new key against the locked row, writes it and commits. swap, when set, is the
// key swap bookkeeping to write with it.
func (m *Manager) storeIssued(ctx context.Context, lock store.ConnectionLock, got issued, swap *store.KeySwap) error {
	sealed, err := m.sealAll(lock.Row().ID, got.Key, got.Renewal)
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
