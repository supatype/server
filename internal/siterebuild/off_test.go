package siterebuild

import (
	"context"
	"errors"
	"testing"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

func offService() *Service {
	return New(Deps{Manifest: func() *proxy.RouteManifest { return githubManifest() }})
}

func someTxn() []changelog.FoldTxn {
	return []changelog.FoldTxn{{CommitLSN: "0/10", Tables: posts(1)}}
}

func TestAServiceStillStartingHoldsTheSlotAndWatchesTheTables(t *testing.T) {
	s := offService()
	if err := s.Fold(context.Background(), someTxn()); !errors.Is(err, ErrNotReady) {
		t.Errorf("a service still starting should hold the slot with ErrNotReady, got %v", err)
	}
	if len(s.Watching()) == 0 {
		t.Error("a service still starting should keep naming its tables so a drained slot waits for it")
	}
	if s.Ready() {
		t.Error("a service with no store is not ready")
	}
}

func TestAServiceThatIsOffForGoodNeverBlocksTheSlot(t *testing.T) {
	for _, reason := range []string{"no database DSN", "per-tenant manifests: x", "cannot open the tables: schema integrations does not exist"} {
		s := offService()
		s.off(reason)
		if err := s.Fold(context.Background(), someTxn()); err != nil {
			t.Errorf("%q: Fold must not fail while the service is off, it would pin the slot and fill the disk: %v", reason, err)
		}
		if got := s.Watching(); len(got) != 0 {
			t.Errorf("%q: an off service must name no tables, got %v", reason, got)
		}
		if s.Ready() {
			t.Errorf("%q: not ready", reason)
		}
	}
}

func TestOpenPendingRetriesOnceWhenTheRowMovedOnBetweenTheInsertAndTheRecheck(t *testing.T) {
	r := newRig(t)
	r.fold(posts(1))
	first := r.row(`status = 'pending'`)
	moved := false
	afterPendingInsert = func() {
		if moved {
			return
		}
		moved = true
		if err := r.store.StartSending(context.Background(), first.ID); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { afterPendingInsert = nil })
	if err := r.svc.Fold(context.Background(), []changelog.FoldTxn{{CommitLSN: "0/F0000", Tables: posts(2)}}); err != nil {
		t.Fatalf("a fold that lost the race to StartSending must open a fresh pending row, got %v", err)
	}
	next := r.row(`status = 'pending'`)
	if next == nil || next.ID == first.ID || next.Changes["Post"].Insert != 2 {
		t.Errorf("want a new pending row holding the 2 inserts, got %+v", next)
	}
}
