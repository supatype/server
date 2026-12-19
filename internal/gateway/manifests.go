package gateway

// Which route manifest a request is answered from.
//
// A standalone deployment has one, read from a file and re-read when the file
// changes. A managed pod serving a single project merges that file with what
// the control plane published to the keyspace. A managed pod serving many projects
// resolves one per calling tenant instead.
//
// Answering from the wrong one sends a tenant's REST traffic to another
// tenant's schema, so the rules live here rather than inside the bootstrap,
// where nothing could reach them without a database and a keyspace.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/proxy"
)

// tenantHeader carries the calling project's ref on a managed deployment. The
// gateway trusts it only because the tenant HMAC middleware ran first.
const tenantHeader = "X-Supatype-Tenant"

// tenantManifests is the per-tenant lookup, a *keyspace.TenantManifestCache in a
// running server, and an interface here so the rules above can be tested
// without one.
type tenantManifests interface {
	Get(ctx context.Context, ref string) (*proxy.RouteManifest, error)
	Flush()
}

// mergeManifest folds what the control plane published over the file manifest.
type mergeManifest func(context.Context, *proxy.RouteManifest) (*proxy.RouteManifest, error)

type liveManifests struct {
	// file is the manifest as last read from disk; live is what requests are
	// answered from, which is the same value unless a merge produced another.
	file atomic.Value
	live atomic.Value

	// mu serialises installs, which come from the file watcher and the keyspace refresh, and guards
	// applied: a hash of the merged manifest last installed, nil when the next read must be applied
	// (before the first one, and after a merge error).
	mu      sync.Mutex
	applied []byte

	// Both nil in a standalone deployment.
	tenant tenantManifests
	merge  mergeManifest

	// onInstall, when set, is told of every manifest that becomes live, under mu. The site syncer
	// follows merged.Site through it. Nil when nothing follows installs.
	onInstall func(merged *proxy.RouteManifest)

	// installed are told, after onInstall and under mu, that a manifest became live. They must not wait
	// on anything: the row cache lifecycle asks for its work and returns.
	installed []func()

	// merged is set once a manifest has been installed. On a server that merges what the control plane
	// published, the file manifest alone is not the truth, so nothing acts on it until this is set.
	merged atomic.Bool
}

func newLiveManifests(file *proxy.RouteManifest) *liveManifests {
	l := &liveManifests{}
	l.file.Store(file)
	l.live.Store(file)
	return l
}

// File is the manifest as last read from disk, before any merge and without
// the per-tenant lookup: what the health probes are configured from.
func (l *liveManifests) File() *proxy.RouteManifest {
	return l.file.Load().(*proxy.RouteManifest)
}

// Base is what a per-tenant lookup starts from. It hands back a copy, because
// the cache stores what it is given and a tenant's overrides must not be
// written into the deployment's own manifest.
func (l *liveManifests) Base() *proxy.RouteManifest {
	return proxy.CloneRouteManifest(l.File())
}

// Reapply records a manifest read from the file and recomputes what requests
// are answered from.
func (l *liveManifests) Reapply(file *proxy.RouteManifest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.file.Store(file)
	merged, sum, ok := l.mergeLocked(file)
	if ok {
		l.installLocked(merged, sum)
	}
}

// refresh re-reads the keyspace for the file manifest already held and installs the result only when
// it differs from what was installed last, so a quiet keyspace costs a read and nothing else: no
// tenant cache flush and no new live manifest. The first read, and the first after a failed one, are
// always installed.
func (l *liveManifests) refresh() {
	l.mu.Lock()
	defer l.mu.Unlock()
	merged, sum, ok := l.mergeLocked(l.File())
	if !ok {
		return
	}
	if l.applied != nil && bytes.Equal(sum, l.applied) {
		return
	}
	l.installLocked(merged, sum)
}

// mergeLocked folds the keyspace over file and hashes the result. ok is false when the merge failed,
// in which case the previous live manifest is kept: a keyspace that is briefly away is not a reason to
// serve every tenant the file defaults, and the next good read is installed even if it looks the same.
func (l *liveManifests) mergeLocked(file *proxy.RouteManifest) (merged *proxy.RouteManifest, sum []byte, ok bool) {
	if l.merge == nil {
		return file, nil, true
	}
	merged, err := l.merge(context.Background(), file)
	if err != nil {
		l.applied = nil
		logrus.WithError(err).Warn("serve: keyspace manifest merge failed, keeping previous live manifest")
		return nil, nil, false
	}
	return merged, manifestHash(merged), true
}

func (l *liveManifests) installLocked(merged *proxy.RouteManifest, sum []byte) {
	if l.tenant != nil {
		l.tenant.Flush()
	}
	l.live.Store(merged)
	l.merged.Store(true)
	l.applied = sum
	if l.onInstall != nil {
		l.onInstall(merged)
	}
	for _, fn := range l.installed {
		fn()
	}
}

// manifestHash identifies a manifest by its content. A manifest that cannot be encoded has no hash,
// which makes every read of it count as changed.
func manifestHash(m *proxy.RouteManifest) []byte {
	return manifestHashWith(m, func(m *proxy.RouteManifest) ([]byte, error) { return json.Marshal(m) })
}

// manifestHashWith is manifestHash with the encoding passed in, so the one failure it handles can be
// provoked: a RouteManifest is strings, bools and string-keyed maps, which always encode.
func manifestHashWith(m *proxy.RouteManifest, encode func(*proxy.RouteManifest) ([]byte, error)) []byte {
	raw, err := encode(m)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

// ReloadFrom is what the file watcher calls: the manifest on disk changed, so
// recompute what requests are answered from.
func (l *liveManifests) ReloadFrom(file *proxy.RouteManifest) {
	l.Reapply(file)
	logrus.Info("serve: route manifest reloaded")
}

// Served is the manifest the deployment itself is answered from, for a background worker that has
// no request to name a tenant. It is a method rather than a closure at the call site so a unit test
// can call it: a closure there ran only when the worker's goroutine got far enough before shutdown.
func (l *liveManifests) Served() *proxy.RouteManifest {
	return l.For(nil)
}

// For resolves the manifest one request is answered from.
func (l *liveManifests) For(req *http.Request) *proxy.RouteManifest {
	if l.tenant != nil && req != nil {
		if ref := strings.TrimSpace(req.Header.Get(tenantHeader)); ref != "" {
			m, err := l.tenant.Get(req.Context(), ref)
			switch {
			case err != nil:
				logrus.WithError(err).WithField("tenant", ref).Debug("serve: tenant manifest from the keyspace failed")
			case m != nil:
				return m
			}
		}
	}
	return l.live.Load().(*proxy.RouteManifest)
}

// OnInstalled registers fn to run whenever a manifest becomes live. Call it before installs begin.
func (l *liveManifests) OnInstalled(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.installed = append(l.installed, fn)
}

// ReloadFile re-reads the manifest file and applies it, which is what an explicit request to reconcile
// needs: the file watcher can miss a change (a bind mount on Docker Desktop delivers no events), so
// the copy in memory may be older than the one on disk. A server that merges what the control plane
// published has the keyspace read again too. A file that does not exist reads as an empty manifest,
// as it does at boot.
func (l *liveManifests) ReloadFile(path string) error {
	file, err := proxy.Load(path)
	if err != nil {
		return err
	}
	l.Reapply(file)
	return nil
}

// Ready reports whether Served is the manifest to act on. A standalone server is ready at once, since
// the file is its truth. One that merges what the control plane published is ready after its first
// merged install: until then Served is the file alone, which may declare nothing.
func (l *liveManifests) Ready() bool { return l.merge == nil || l.merged.Load() }
