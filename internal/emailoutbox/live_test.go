package emailoutbox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
)

// TestLiveAWriteInPostgresSendsItsEmail goes from a real change log to the mail account. It needs a
// Postgres with logical decoding and wal2json, such as the supatype/postgres image CI runs.
func TestLiveAWriteInPostgresSendsItsEmail(t *testing.T) {
	dsn := scratchDB(t, "SUPATYPE_SECSQL_DSN")
	const slot = "supatype_emails_test"
	dropSlot := `select pg_drop_replication_slot(slot_name) from pg_replication_slots where slot_name = '` + slot + `' and not active`
	exec(t, dsn, dropSlot)
	t.Cleanup(func() { exec(t, dsn, dropSlot) })
	exec(t, dsn, `create table public.live_bookings (id bigint primary key, email text, name text, total numeric(10,2), status text, notes text);
		alter table public.live_bookings replica identity full; alter table public.live_bookings alter notes set storage external`)

	r := rigOn(t, dsn)
	email := confirmed(`{"status":"confirmed","total":{"gt":12,"lt":13},"name":{"empty":false}}`, "create", "update")
	email.Details["notes"] = "notes"
	r.manifest.Emails = proxy.Emails{"live_bookings": {"thanks": email}}
	r.publish("thanks", "Thank you {{name}}")

	ctx, stop := context.WithCancel(context.Background())
	listener := changelog.New(changelog.Config{
		DSN: dsn, Slot: slot, Poll: 50 * time.Millisecond, Emails: r.svc.Watching, FoldEmails: r.svc.Fold, EmailsReady: r.svc.Ready,
		// The column with a read rule is one the email was allowed to use, so it must still arrive.
		Shapes: func() modelhooks.ShapeFunc {
			return func(string) (modelhooks.TableShape, bool) {
				return modelhooks.TableShape{RestrictedColumns: []string{"name"}}, true
			}
		},
	})
	done := make(chan struct{})
	go func() { listener.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	require.Eventually(t, func() bool { return listener.Status().Role == "reader" }, 20*time.Second, 20*time.Millisecond)

	exec(t, dsn, `insert into public.live_bookings values (9007199254740993, 'ada@mail.test', 'Ada', 12.50, 'new', repeat('n', 9000))`)
	exec(t, dsn, `begin; select pg_logical_emit_message(true, 'supatype.hooks', 'skip');
		insert into public.live_bookings values (2, 'imported@mail.test', 'Imported', 12.50, 'confirmed', ''); commit`)
	exec(t, dsn, `update public.live_bookings set status = 'confirmed' where id = 9007199254740993`)
	exec(t, dsn, `update public.live_bookings set name = 'Ada L' where id = 9007199254740993`)
	exec(t, dsn, `insert into public.live_bookings values (3, 'last@mail.test', 'Last', 12.50, 'confirmed', '')`)

	require.Eventually(t, func() bool { return len(r.emails()) >= 2 }, 20*time.Second, 50*time.Millisecond)
	r.step()
	require.Len(t, r.account.sent, 2, "one when it became confirmed, one for the last record, and none for the import")
	assert.Equal(t, "ada@mail.test", r.account.sent[0].To)
	assert.Equal(t, "Thank you Ada", r.account.sent[0].Subject)
	assert.Contains(t, r.account.sent[0].HTML, "Total 12.50")
	assert.Equal(t, "last@mail.test", r.account.sent[1].To)
	first := r.emails()[0]
	assert.Len(t, first.details["notes"], 9000, "a large value the update did not touch")
	assert.JSONEq(t, `{"id":9007199254740993}`, string(first.Record))
}
