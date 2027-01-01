package emailoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/mailsend"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// account records what it is asked to send and answers from a queue, then with delivered.
type account struct {
	answers []mailsend.Result
	sent    []mailsend.Message
	onSend  func()
}

func (a *account) Send(_ context.Context, m mailsend.Message) mailsend.Result {
	a.sent = append(a.sent, m)
	if a.onSend != nil {
		a.onSend()
	}
	if len(a.answers) == 0 {
		return mailsend.Result{Outcome: outbound.Delivered, ProviderID: fmt.Sprintf("id-%d", len(a.sent))}
	}
	answer := a.answers[0]
	a.answers = a.answers[1:]
	return answer
}

type designs struct {
	pool *pgxpool.Pool
	*emaildesigns.Store
	off, live error
	onLive    func()
}

func (d *designs) Pool() (*pgxpool.Pool, error) { return d.pool, d.off }

func (d *designs) Live(ctx context.Context, name string) (emaildesigns.Published, error) {
	if d.onLive != nil {
		d.onLive()
	}
	if d.live != nil {
		return emaildesigns.Published{}, d.live
	}
	return d.Store.Live(ctx, name)
}

type lease struct{ alive, released *bool }

func (l lease) Alive(context.Context) bool { return *l.alive }
func (l lease) Release(context.Context)    { *l.released = true }

type leader struct {
	lease schedules.Lease
	err   error
}

func (l leader) TryAcquire(context.Context) (schedules.Lease, error) { return l.lease, l.err }

func alwaysLeads() leader {
	alive, released := true, false
	return leader{lease: lease{&alive, &released}}
}

type rig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	designs  *designs
	account  *account
	manifest *proxy.RouteManifest
	now      time.Time
	svc      *Service
	lsn      int
}

func exec(t *testing.T, dsn, sql string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.Exec(context.Background(), sql)
	require.NoError(t, err, sql)
}

const roles = `do $$ declare r text; begin foreach r in array array['anon','authenticated','service_role'] loop
	if not exists (select 1 from pg_roles where rolname = r) then execute format('create role %I nologin', r); end if;
end loop; end $$`

// scratchDB is a database of its own with the schema the engine would have made.
func scratchDB(t *testing.T, env string) string {
	t.Helper()
	admin := os.Getenv(env)
	if admin == "" {
		t.Skipf("set %s (a superuser) to run this against Postgres", env)
	}
	name := fmt.Sprintf("st_outbox_%d", time.Now().UnixNano())
	exec(t, admin, "create database "+name)
	t.Cleanup(func() { exec(t, admin, "drop database if exists "+name+" with (force)") })
	u, err := url.Parse(admin)
	require.NoError(t, err)
	u.Path = "/" + name
	exec(t, u.String(), roles)
	exec(t, u.String(), "create schema email")
	return u.String()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return rigOn(t, scratchDB(t, "SUPATYPE_TEST_DSN"))
}

func rigOn(t *testing.T, dsn string) *rig {
	t.Helper()
	ctx := context.Background()
	thanks, owner := confirmed("", "create"), confirmed("", "create")
	owner.To = proxy.EmailTo{Env: "OWNER_EMAIL"}
	r := &rig{
		t: t, account: &account{}, now: time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC),
		manifest: &proxy.RouteManifest{Emails: proxy.Emails{"bookings": {"thanks": thanks}, "orders": {"newOrder": owner}}},
	}
	st, err := emaildesigns.OpenStore(ctx, dsn, emaildesigns.Rules{Declared: func(string) bool { return true }})
	require.NoError(t, err)
	t.Cleanup(st.Close)
	r.pool, err = pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(r.pool.Close)
	r.designs = &designs{pool: r.pool, Store: st}
	r.svc = r.start()
	r.publish("thanks", "Thank you {{name}}")
	r.publish("newOrder", "An order from {{name}}")
	return r
}

// start is a server starting on the same database.
func (r *rig) start() *Service {
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return r.manifest }, Designs: r.designs, Leader: alwaysLeads(),
		Secret: func(name string) (string, bool) { return "owner@mail.test", name == "OWNER_EMAIL" },
		Now:    func() time.Time { return r.now }, PerHour: 100,
		Jitter: func(d time.Duration) time.Duration { return d },
	})
	svc.UseAccount(Account{Sender: r.account})
	return svc
}

func (r *rig) publish(name, subject string) {
	r.t.Helper()
	ctx := context.Background()
	states, err := r.designs.States(ctx, name)
	require.NoError(r.t, err)
	design := json.RawMessage(fmt.Sprintf(`{"subject":%q,"settings":{},"blocks":[{"type":"text","data":{"text":"Total {{total}}"}}]}`, subject))
	_, err = r.designs.SaveDraft(ctx, name, states[name].DraftVersion, design, "")
	require.NoError(r.t, err)
	_, err = r.designs.Publish(ctx, name, 0, "")
	require.NoError(r.t, err)
}

func (r *rig) txn(table, row string) []changelog.WebhookTxn {
	r.lsn++
	return []changelog.WebhookTxn{{CommitLSN: fmt.Sprintf("0/%d", r.lsn), Changes: []changelog.WebhookChange{
		{Schema: "public", Table: table, Op: "insert", Key: []string{"id"}, Row: record(r.t, row)},
	}}}
}

func (r *rig) create(table, row string) {
	r.t.Helper()
	require.NoError(r.t, r.svc.Fold(context.Background(), r.txn(table, row)))
}

const ada = `{"id":1,"email":"ada@mail.test","name":"Ada","total":12.50}`

func (r *rig) step() {
	r.t.Helper()
	require.NoError(r.t, r.svc.Step(context.Background()))
}

// emails is everything in the queue, oldest first.
func (r *rig) emails() []Email {
	r.t.Helper()
	out, err := store{r.pool}.list(context.Background(), "order by seq")
	require.NoError(r.t, err)
	return out
}

func (r *rig) only() Email {
	r.t.Helper()
	all := r.emails()
	require.Len(r.t, all, 1)
	return all[0]
}

var errDown = errors.New("the database is down")
