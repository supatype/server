package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func webhookChangeSet() proxy.Webhooks {
	return proxy.Webhooks{"posts": {"postEvents": {Model: "Post", Events: []string{"create"}}}}
}

func TestWatchedWebhookChecksSchemaAndTable(t *testing.T) {
	hooks := webhookChangeSet()
	if !watchedWebhook(hooks, "public", "public", "posts") {
		t.Error("a declared table in the manifest schema must be watched")
	}
	if watchedWebhook(hooks, "other", "public", "posts") {
		t.Error("a table in another schema must not be watched")
	}
	if watchedWebhook(hooks, "public", "public", "comments") {
		t.Error("an undeclared table must not be watched")
	}
}

func TestWebhookFoldsKeepsOnlyWatchedChangesInCommitOrder(t *testing.T) {
	hooks := webhookChangeSet()
	txns := []*Txn{
		{CommitLSN: "0/10", skipSeen: true, Changes: []Change{{Schema: "public", Table: "posts", Op: "insert"}}},
		{CommitLSN: "0/20", Changes: []Change{{Schema: "public", Table: "comments", Op: "insert"}}},
		{CommitLSN: "0/30", Changes: []Change{
			{Schema: "public", Table: "posts", Op: "update", Row: map[string]json.RawMessage{"id": json.RawMessage(`1`), "title": json.RawMessage(`"new"`)}, Old: map[string]json.RawMessage{"id": json.RawMessage(`1`), "title": json.RawMessage(`"old"`)}, Key: []string{"id"}},
			{Schema: "other", Table: "posts", Op: "insert"},
			{Schema: "public", Table: "posts", Op: "delete", Old: map[string]json.RawMessage{"id": json.RawMessage(`2`)}},
		}},
	}
	got := webhookFolds(txns, hooks, "public")
	if len(got) != 1 {
		t.Fatalf("folded %d transactions, want only the watched one: %+v", len(got), got)
	}
	if got[0].CommitLSN != "0/30" || len(got[0].Changes) != 2 {
		t.Fatalf("folded transaction = %+v", got[0])
	}
	first := got[0].Changes[0]
	if first.Op != "update" || string(first.Row["title"]) != `"new"` || string(first.Old["title"]) != `"old"` || len(first.Key) != 1 || first.Key[0] != "id" {
		t.Errorf("update change = %+v", first)
	}
	if second := got[0].Changes[1]; second.Op != "delete" || string(second.Old["id"]) != `2` || second.Row != nil {
		t.Errorf("delete change = %+v", second)
	}
	if none := webhookFolds(txns[:2], hooks, "public"); len(none) != 0 {
		t.Errorf("unwatched and skipped transactions folded: %+v", none)
	}
}

func TestFoldWebhooksSkipsWhenUnconfiguredOrEmpty(t *testing.T) {
	txns := []*Txn{{CommitLSN: "0/10", Changes: []Change{{Schema: "public", Table: "posts", Op: "insert"}}}}
	hooks := webhookChangeSet()
	called := false
	noFold := New(Config{})
	if err := noFold.foldWebhooks(context.Background(), txns, hooks, "public"); err != nil || called {
		t.Fatalf("no fold configured: err %v", err)
	}
	emptyHooks := New(Config{FoldWebhooks: func(context.Context, []WebhookTxn) error { called = true; return nil }})
	if err := emptyHooks.foldWebhooks(context.Background(), txns, nil, "public"); err != nil || called {
		t.Fatalf("no webhooks configured: err %v", err)
	}
	unmatched := New(Config{FoldWebhooks: func(context.Context, []WebhookTxn) error { called = true; return nil }})
	if err := unmatched.foldWebhooks(context.Background(), txns, proxy.Webhooks{"comments": {"c": {}}}, "public"); err != nil || called {
		t.Fatalf("unmatched tables: err %v", err)
	}
}

func TestFoldWebhooksHandsTheBatchOver(t *testing.T) {
	txns := []*Txn{{CommitLSN: "0/40", Changes: []Change{{Schema: "public", Table: "posts", Op: "insert", Row: map[string]json.RawMessage{"id": json.RawMessage(`1`)}}}}}
	var batches [][]WebhookTxn
	l := New(Config{FoldWebhooks: func(_ context.Context, batch []WebhookTxn) error {
		batches = append(batches, batch)
		return nil
	}})
	if err := l.foldWebhooks(context.Background(), txns, webhookChangeSet(), "public"); err != nil {
		t.Fatal(err)
	}
	if len(batches) != 1 || len(batches[0]) != 1 || batches[0][0].CommitLSN != "0/40" || len(batches[0][0].Changes) != 1 {
		t.Fatalf("batches = %+v", batches)
	}
	want := errors.New("the webhook store is not open yet")
	failing := New(Config{FoldWebhooks: func(context.Context, []WebhookTxn) error { return want }})
	if err := failing.foldWebhooks(context.Background(), txns, webhookChangeSet(), "public"); !errors.Is(err, want) {
		t.Fatalf("fold error = %v, want %v", err, want)
	}
}

func TestWebhooksMapAndWantedFollowTheConfig(t *testing.T) {
	if got := New(Config{}).webhooksMap(); got != nil {
		t.Errorf("no Webhooks func returned %+v, want nil", got)
	}
	hooks := webhookChangeSet()
	withHooks := New(Config{Webhooks: func() proxy.Webhooks { return hooks }})
	if got := withHooks.webhooksMap(); len(got) != 1 || got["posts"]["postEvents"].Model != "Post" {
		t.Errorf("webhooksMap = %+v", got)
	}
	if withHooks.wanted() {
		t.Error("webhook tables alone without FoldWebhooks must not want a slot")
	}

	var ready bool
	l := New(Config{
		Webhooks:      func() proxy.Webhooks { return hooks },
		FoldWebhooks:  func(context.Context, []WebhookTxn) error { return nil },
		WebhooksReady: func() bool { return ready },
	})
	if l.wanted() {
		t.Error("webhooks that are not ready must not want a slot")
	}
	ready = true
	if !l.wanted() {
		t.Error("ready webhooks must want a slot")
	}
}
