package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
)

func webhookChangeSet() proxy.Webhooks {
	return proxy.Webhooks{"posts": {"postEvents": {Model: "Post", Events: []string{"create"}}}}
}

func TestWatchedTableChecksSchemaAndTable(t *testing.T) {
	hooks := webhookChangeSet()
	if !watchedTable(hooks, "public", "public", "posts") {
		t.Error("a declared table in the manifest schema must be watched")
	}
	if watchedTable(hooks, "other", "public", "posts") {
		t.Error("a table in another schema must not be watched")
	}
	if watchedTable(hooks, "public", "public", "comments") {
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

func TestFoldWebhooksStripsRestrictedColumnsUnlessOptedIn(t *testing.T) {
	hooks := webhookChangeSet()
	row := func(secret, title string) map[string]json.RawMessage {
		return map[string]json.RawMessage{
			"id": json.RawMessage(`1`), "title": json.RawMessage(`"` + title + `"`), "secret": json.RawMessage(`"` + secret + `"`),
		}
	}
	fold := func(t *testing.T, op string, columns map[string]string) []WebhookChange {
		t.Helper()
		txns := []*Txn{{CommitLSN: "0/50", Changes: []Change{
			{Schema: "public", Table: "posts", Op: op, Row: row("new", "new"), Old: row("old", "old")},
		}}}
		var got [][]WebhookTxn
		l := New(Config{
			Shapes: func() modelhooks.ShapeFunc {
				return func(table string) (modelhooks.TableShape, bool) {
					if table != "posts" {
						return modelhooks.TableShape{}, false
					}
					return modelhooks.TableShape{RestrictedColumns: []string{"secret"}, Columns: columns}, true
				}
			},
			FoldWebhooks: func(_ context.Context, batch []WebhookTxn) error {
				got = append(got, batch)
				return nil
			},
		})
		if err := l.foldWebhooks(context.Background(), txns, hooks, "public"); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || len(got[0]) != 1 || len(got[0][0].Changes) != 1 {
			t.Fatalf("folded = %+v, want one change", got)
		}
		return got[0][0].Changes
	}

	update := fold(t, "update", nil)[0]
	if _, has := update.Row["secret"]; has {
		t.Errorf("record kept the restricted column: %v", update.Row)
	}
	if _, has := update.Old["secret"]; has {
		t.Errorf("old record kept the restricted column: %v", update.Old)
	}
	if string(update.Row["title"]) != `"new"` || string(update.Old["title"]) != `"old"` {
		t.Errorf("ordinary columns changed: %v %v", update.Row, update.Old)
	}

	opted := fold(t, "update", map[string]string{modelhooks.EventAfterChange: modelhooks.ColumnsAll})[0]
	if string(opted.Row["secret"]) != `"new"` || string(opted.Old["secret"]) != `"old"` {
		t.Errorf("opted-in update lost the restricted column: %v %v", opted.Row, opted.Old)
	}

	del := fold(t, "delete", map[string]string{modelhooks.EventAfterChange: modelhooks.ColumnsAll})[0]
	if _, has := del.Old["secret"]; has {
		t.Errorf("delete kept the restricted column under the wrong event's opt-in: %v", del.Old)
	}
	delOpted := fold(t, "delete", map[string]string{modelhooks.EventAfterDelete: modelhooks.ColumnsAll})[0]
	if string(delOpted.Old["secret"]) != `"old"` {
		t.Errorf("opted-in delete lost the restricted column: %v", delOpted.Old)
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

// The push checked which columns an email may use, so unlike a webhook its change arrives whole.
func TestFoldEmailsHandsOverWatchedChangesWhole(t *testing.T) {
	emails := proxy.Emails{"posts": {"published": {Model: "Post"}}}
	row := map[string]json.RawMessage{"id": json.RawMessage(`1`), "secret": json.RawMessage(`"s"`)}
	txns := []*Txn{
		{CommitLSN: "0/10", skipSeen: true, Changes: []Change{{Schema: "public", Table: "posts", Op: "insert", Row: row}}},
		{CommitLSN: "0/20", Changes: []Change{
			{Schema: "public", Table: "comments", Op: "insert", Row: row},
			{Schema: "public", Table: "posts", Op: "insert", Row: row},
			{Schema: "other", Table: "posts", Op: "insert", Row: row},
		}},
	}
	var got []WebhookTxn
	failure := errors.New("the queue is starting")
	l := New(Config{
		Emails: func() proxy.Emails { return emails },
		Shapes: func() modelhooks.ShapeFunc {
			return func(string) (modelhooks.TableShape, bool) {
				return modelhooks.TableShape{RestrictedColumns: []string{"secret"}}, true
			}
		},
		FoldEmails: func(_ context.Context, batch []WebhookTxn) error { got = append(got, batch...); return failure },
	})
	if err := l.foldEmails(context.Background(), txns, l.emailsMap(), "public"); !errors.Is(err, failure) {
		t.Fatalf("err = %v, want the queue's, so that the slot stays where it is", err)
	}
	if len(got) != 1 || len(got[0].Changes) != 1 || string(got[0].Changes[0].Row["secret"]) != `"s"` {
		t.Fatalf("folded = %+v, want the one watched change with every column", got)
	}
	if err := l.foldEmails(context.Background(), txns[:1], emails, "public"); err != nil {
		t.Errorf("a batch with nothing to fold: %v", err)
	}
	if none := New(Config{}); none.emailsMap() != nil || none.foldEmails(context.Background(), txns, emails, "public") != nil {
		t.Error("a listener with no email queue folded")
	}
}

func TestEmailsMakeTheListenerWantASlotOnceTheyCanBeQueued(t *testing.T) {
	ready := false
	l := New(Config{
		Emails:      func() proxy.Emails { return proxy.Emails{"posts": {}} },
		FoldEmails:  func(context.Context, []WebhookTxn) error { return nil },
		EmailsReady: func() bool { return ready },
	})
	if l.wanted() {
		t.Error("a slot is wanted before the queue can take anything")
	}
	if ready = true; !l.wanted() {
		t.Error("no slot is wanted although emails can be queued")
	}
}
