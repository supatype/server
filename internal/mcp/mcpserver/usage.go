package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
)

// UsageFlushInterval is how often counts are posted.
const UsageFlushInterval = 60 * time.Second

// usagePostTimeout bounds one post of counts.
const usagePostTimeout = 10 * time.Second

// UsageCounter counts tool calls per project.
//
// The rule: every tools/call that reaches a tool handler counts once for the
// verified project, whatever it ends as (ok, error, denied or throttled),
// because each one made this service do work for that project. A request the
// gateway did not verify never reaches a handler, so it is never counted, and
// neither is a call to a tool the caller's role does not show.
type UsageCounter interface {
	Count(t Tenant)
}

// Surface is which MCP a call was made on: the Studio MCP at /mcp or the app MCP at /mcp/v1. Usage
// and audit carry it, so a developer sees what their users' agents cost apart from their own.
type Surface string

// The surfaces. SurfacePlatform is the platform MCP's account tools, which touch no project and are
// audited but never counted.
const (
	SurfaceStudio   Surface = "studio"
	SurfaceApp      Surface = "app"
	SurfacePlatform Surface = "platform"
)

// SurfaceCounter counts a call on a named surface. UsageCounter.Count is the Studio surface.
type SurfaceCounter interface {
	CountSurface(t Tenant, s Surface)
}

// usageKey is one counted series: a project's calls on one surface.
type usageKey struct {
	tenant  Tenant
	surface Surface
}

// usageBatch is the body of one post, as the control plane takes it. A batch
// keeps its id across retries, and the control plane treats a repeated id as
// already counted, so a post whose answer was lost is never counted twice.
type usageBatch struct {
	BatchID string       `json:"batch_id"`
	Counts  []usageCount `json:"counts"`
}

type usageCount struct {
	Tenant  string `json:"tenant"`
	Surface string `json:"surface"`
	Calls   int64  `json:"calls"`
}

// UsageReporter counts tool calls in memory and posts them to the control
// plane. Memory stays bounded however long the control plane is down: counts
// are one number per verified project, and at most one batch waits to be
// retried while new calls add to the next one.
type UsageReporter struct {
	url, token string
	client     *http.Client
	log        logrus.FieldLogger

	flushMu sync.Mutex // one flush at a time
	mu      sync.Mutex
	counts  map[usageKey]int64
	pending *usageBatch
}

// NewUsageReporter posts to url with token. An empty url only logs the counts.
func NewUsageReporter(url, token string, log logrus.FieldLogger) *UsageReporter {
	return &UsageReporter{
		url: url, token: token, log: log,
		client: &http.Client{Timeout: usagePostTimeout},
		counts: map[usageKey]int64{},
	}
}

// Count adds one Studio call for the project.
func (u *UsageReporter) Count(t Tenant) { u.CountSurface(t, SurfaceStudio) }

// CountSurface adds one call for the project on the surface.
func (u *UsageReporter) CountSurface(t Tenant, s Surface) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.counts[usageKey{tenant: t, surface: s}]++
}

// Run flushes every interval until ctx ends. The caller flushes once more on
// shutdown.
func (u *UsageReporter) Run(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := u.Flush(ctx); err != nil {
				u.log.WithError(err).Warn("mcp: usage not posted, kept for the next flush")
			}
		}
	}
}

// Flush posts the batch waiting for a retry, if any, and then everything
// counted since. A batch that fails stays for the next flush, unchanged.
func (u *UsageReporter) Flush(ctx context.Context) error {
	u.flushMu.Lock()
	defer u.flushMu.Unlock()
	for range 2 {
		batch, err := u.nextBatch()
		if err != nil || batch == nil {
			return err
		}
		if err := u.send(ctx, batch); err != nil {
			return err
		}
		u.mu.Lock()
		u.pending = nil
		u.mu.Unlock()
	}
	return nil
}

// nextBatch is the batch waiting for a retry or, when none is, a new batch of
// the counts so far with a fresh id. Nil means there is nothing to post.
func (u *UsageReporter) nextBatch() (*usageBatch, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pending != nil {
		return u.pending, nil
	}
	if len(u.counts) == 0 {
		return nil, nil
	}
	id, err := newBatchID()
	if err != nil {
		return nil, fmt.Errorf("make a usage batch id: %w", err)
	}
	u.pending = &usageBatch{BatchID: id.String(), Counts: drain(u.counts)}
	u.counts = map[usageKey]int64{}
	return u.pending, nil
}

// newBatchID makes the id a batch carries so the control plane can drop a replay. It is a
// variable so a test can make the random source fail.
var newBatchID = uuid.NewV4

func drain(counts map[usageKey]int64) []usageCount {
	out := make([]usageCount, 0, len(counts))
	for k, n := range counts {
		out = append(out, usageCount{Tenant: string(k.tenant), Surface: string(k.surface), Calls: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tenant != out[j].Tenant {
			return out[i].Tenant < out[j].Tenant
		}
		return out[i].Surface < out[j].Surface
	})
	return out
}

// send posts one batch, or logs it when there is nowhere to post.
func (u *UsageReporter) send(ctx context.Context, b *usageBatch) error {
	if u.url == "" {
		u.log.WithField("counts", b.Counts).Info("mcp: tool calls (no usage URL set)")
		return nil
	}
	// A batch is strings and integers, which always marshal.
	body, _ := json.Marshal(b)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build the usage post: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+u.token)
	resp, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("post usage: %w", err)
	}
	// Only the status matters: a body that fails to close leaves nothing to undo.
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("post usage: the control plane answered %d", resp.StatusCode)
	}
	return nil
}
