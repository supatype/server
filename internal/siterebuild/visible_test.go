package siterebuild

import (
	"context"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// D8: a future visibleAt on a watched table schedules one rebuild at that moment. The clock here is the
// real one, since the column is compared with the database's own now().
func TestAFutureVisibleAtProducesOneScheduledRowAtThatTime(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `create table public.posts (id int primary key, published_at timestamptz);
		insert into public.posts values (1, now() - interval '1 day'), (2, now() + interval '2 seconds'), (3, now() + interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	r.manifest.SiteRebuild["posts"] = proxy.TableSiteRebuild{Model: "Post", Sites: proxy.AllSites(), VisibleAt: "published_at"}
	r.svc = New(Deps{Manifest: func() *proxy.RouteManifest { return r.manifest }, Sender: r.sender, Leader: fakeLeader{}})
	r.svc.Attach(r.store)

	r.svc.Step(ctx)
	state, err := r.store.LoadState(ctx)
	if err != nil || state.NextVisibleAt == nil {
		t.Fatalf("next visible not recorded: %+v %v", state, err)
	}
	if d := time.Until(*state.NextVisibleAt); d < 0 || d > 3*time.Second {
		t.Errorf("next visible in %v, want about 2s (the hour-away row is later, the past one is not future)", d)
	}
	if n := r.rows(StatusPending); n != 0 {
		t.Fatalf("a row opened before its time: %d", n)
	}
	time.Sleep(2500 * time.Millisecond)
	r.svc.Step(ctx)
	r.svc.Step(ctx)
	row := r.row(`status = 'pending'`)
	if row == nil || row.Reason != ReasonScheduled || row.Scheduled != 1 {
		t.Fatalf("row = %+v", row)
	}
	if n := r.rows(StatusPending); n != 1 {
		t.Errorf("%d pending rows, want one", n)
	}
	state, _ = r.store.LoadState(ctx)
	if state.NextVisibleAt == nil || time.Until(*state.NextVisibleAt) < 50*time.Minute {
		t.Errorf("after the moment, the next one should be the hour-away row: %+v", state.NextVisibleAt)
	}
}

func TestNextVisibleIsNilWhenNothingIsInTheFuture(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `create table public.posts (id int primary key, published_at timestamptz);
		insert into public.posts values (1, now() - interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	watched := map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", Sites: proxy.AllSites(), VisibleAt: "published_at"}}
	if at, err := r.store.NextVisible(ctx, "public", watched); err != nil || at != nil {
		t.Errorf("got %v %v", at, err)
	}
}

// The names come from the manifest and are quoted, never spliced into the query.
func TestNextVisibleQuotesTheNamesItIsGiven(t *testing.T) {
	r := newRig(t)
	watched := map[string]proxy.TableSiteRebuild{"posts; drop table integrations.site_rebuilds; --": {Model: "Post", Sites: proxy.AllSites(), VisibleAt: "published_at"}}
	if _, err := r.store.NextVisible(context.Background(), "public", watched); err == nil {
		t.Error("a table named by an attacker should simply not exist")
	}
	if n := r.rows(StatusPending); n != 0 {
		t.Error("unexpected")
	}
}
