package emailoutbox

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/mailsend"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
)

var busy = mailsend.Result{Outcome: outbound.Retry, Reason: "the mail provider is busy"}

func TestAChangeSendsOneEmailFromThePublishedDesign(t *testing.T) {
	r := newRig(t)
	change := r.txn("bookings", ada)
	require.NoError(t, r.svc.Fold(context.Background(), change))
	require.NoError(t, r.svc.Fold(context.Background(), change), "the change log reads a batch again after a crash")
	r.step()
	r.step()

	require.Len(t, r.account.sent, 1)
	sent := r.account.sent[0]
	assert.Equal(t, "ada@mail.test", sent.To)
	assert.Equal(t, "Thank you Ada", sent.Subject)
	assert.Contains(t, sent.HTML, "Total 12.50")
	assert.Contains(t, sent.Text, "Total 12.50")
	e := r.only()
	assert.Equal(t, StatusSent, e.Status)
	assert.Equal(t, r.now, *e.SentAt)
	assert.Equal(t, 1, *e.DesignVersion)
	assert.JSONEq(t, `{"id":1}`, string(e.Record))
}

func TestAServerThatStopsLosesNothing(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.svc = r.start() // Stopped after queueing and before sending.
	r.step()
	assert.Len(t, r.account.sent, 1)

	r.create("bookings", `{"id":2,"email":"bea@mail.test","name":"Bea","total":1}`)
	ctx, stop := context.WithCancel(context.Background())
	r.account.onSend = stop // Stopped while sending: what happened is still written down.
	r.account.answers = []mailsend.Result{busy}
	require.NoError(t, r.svc.Step(ctx))
	assert.Equal(t, StatusRetrying, r.emails()[1].Status)

	// Stopped so hard that it was not: the same email goes out under the same key.
	_, err := r.pool.Exec(context.Background(), `update email.deliveries set status = 'sending', next_attempt_at = null where seq = 2`)
	require.NoError(t, err)
	r.svc = r.start()
	r.now = r.now.Add(abandonedAfter - time.Second)
	r.step()
	require.Len(t, r.account.sent, 2, "the server before this one may still be sending it")
	r.now = r.now.Add(time.Second)
	r.step()
	require.Len(t, r.account.sent, 3)
	assert.Equal(t, r.account.sent[1], r.account.sent[2])
	assert.Equal(t, StatusSent, r.emails()[1].Status)
}

func TestARetrySendsTheSameEmailAndThenGivesUp(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	for range outbound.MaxAttempts {
		r.account.answers = append(r.account.answers, busy)
	}
	waits := []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}
	for i, wait := range waits {
		r.step()
		e := r.only()
		require.Equal(t, StatusRetrying, e.Status)
		require.Equal(t, r.now.Add(wait), *e.NextAttemptAt, "after attempt %d", i+1)
		r.now = r.now.Add(wait - time.Second)
		r.step()
		require.Len(t, r.account.sent, i+1, "nothing is sent before its time")
		r.now = r.now.Add(time.Second)
		r.publish("thanks", fmt.Sprintf("Changed %d", i))
	}
	r.step()
	e := r.only()
	assert.Equal(t, StatusFailed, e.Status)
	assert.Equal(t, busy.Reason, *e.Reason)
	require.Len(t, r.account.sent, outbound.MaxAttempts)
	for _, sent := range r.account.sent {
		assert.Equal(t, r.account.sent[0], sent, "a design published in between does not change an email being sent")
	}
	detail, err := r.svc.Get(context.Background(), e.ID)
	require.NoError(t, err)
	require.Len(t, detail.AttemptLog, outbound.MaxAttempts)
	assert.Equal(t, "retry", detail.AttemptLog[0].Outcome)
	assert.Equal(t, "failed", detail.AttemptLog[4].Outcome)
}

func TestSendingAgainIsANewEmailFromTheNewDesign(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	_, err := r.svc.SendAgain(context.Background(), r.only().ID)
	assert.ErrorIs(t, err, ErrOnItsWay)
	r.step()
	r.publish("thanks", "Thanks again {{name}}")
	e, err := r.svc.SendAgain(context.Background(), r.only().ID)
	require.NoError(t, err)
	assert.Equal(t, StatusPending, e.Status)
	r.step()
	require.Len(t, r.account.sent, 2)
	assert.Equal(t, "Thanks again Ada", r.account.sent[1].Subject)
	assert.NotEqual(t, r.account.sent[0].IdempotencyKey, r.account.sent[1].IdempotencyKey)
	assert.Equal(t, 2, r.only().Attempts)
}

func TestWhatCannotBeSentFailsWithItsReason(t *testing.T) {
	cases := []struct {
		name, row, reason string
		change            func(*rig)
	}{
		{"no address", `{"id":1,"email":null}`, "the record has no address", nil},
		{"no published design", ada, "this email has no published design", func(r *rig) {
			r.manifest.Emails["bookings"]["thanks"], r.manifest.Emails["bookings"]["other"] = proxy.ModelEmail{}, confirmed("", "create")
		}},
		{"a design that uses something taken away", ada, "the design could not be drawn: unknown_merge_tag: name", func(r *rig) {
			r.manifest.Emails["bookings"]["thanks"] = proxy.ModelEmail{Events: []string{"create"}, To: proxy.EmailTo{Column: "email"}}
		}},
		{"refused by the account", ada, "no mail account is set up", func(r *rig) {
			r.account.answers = []mailsend.Result{{Outcome: outbound.Final, Reason: "no mail account is set up"}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			if c.change != nil {
				c.change(r)
			}
			r.create("bookings", c.row)
			r.step()
			e := r.only()
			assert.Equal(t, StatusFailed, e.Status)
			assert.Equal(t, c.reason, *e.Reason)
		})
	}
}

func TestALargeSaveHandedOverInPartsQueuesEveryEmail(t *testing.T) {
	r := newRig(t)
	part := r.txn("orders", `{"id":1}`)
	next := []changelog.WebhookTxn{{CommitLSN: part[0].CommitLSN, First: 1, Changes: part[0].Changes}}
	for _, txns := range [][]changelog.WebhookTxn{part, next, part, next} {
		require.NoError(t, r.svc.Fold(context.Background(), txns))
	}
	assert.Len(t, r.emails(), 2, "one for each change, and none for the parts read again")
}

func TestAnEmailTakenOutOfTheSchemaIsNotSent(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.manifest = &proxy.RouteManifest{}
	r.step()
	assert.Empty(t, r.account.sent)
	assert.Equal(t, "the project no longer declares this email", *r.only().Reason)
}

func TestAFixedAddressIsReadWhenTheEmailIsSent(t *testing.T) {
	r := newRig(t)
	r.create("orders", ada)
	r.step()
	require.Len(t, r.account.sent, 1)
	assert.Equal(t, "owner@mail.test", r.account.sent[0].To)
	assert.Equal(t, "owner@mail.test", *r.only().Recipient)

	r.manifest.Emails["orders"]["newOrder"] = proxy.ModelEmail{Events: []string{"create"}, To: proxy.EmailTo{Env: "NOT_SET"}}
	r.create("orders", ada)
	r.step()
	assert.Equal(t, "the variable NOT_SET, which holds the address, is not set", *r.emails()[1].Reason)
}

func TestOneAddressGetsAnEmailFiveTimesADay(t *testing.T) {
	r := newRig(t)
	for i := range ToOnePersonPerDay + 2 {
		address := "ada@mail.test"
		if i%2 == 0 {
			address = "Ada@Mail.test"
		}
		r.create("bookings", fmt.Sprintf(`{"id":%d,"email":%q}`, i, address))
		r.create("orders", ada)
	}
	r.step()
	held := 0
	for _, e := range r.emails() {
		if e.Status == StatusHeld {
			held++
			assert.Equal(t, "thanks", e.Name, "the owner chose the fixed address, so it has no such limit")
			assert.Equal(t, "this address already got this email as often as it may in a day, which is 5", *e.Reason)
		}
	}
	assert.Equal(t, 2, held)

	r.now = r.now.Add(time.Minute)
	last := r.emails()[12]
	_, err := r.svc.SendAgain(context.Background(), last.ID)
	require.NoError(t, err)
	r.step()
	assert.Equal(t, StatusSent, r.emails()[12].Status, "a person may send a held email")
}

func TestAnEmailMaySetItsOwnDailyNumber(t *testing.T) {
	r := newRig(t)
	for table, name := range map[string]string{"bookings": "thanks", "orders": "newOrder"} {
		email := r.manifest.Emails[table][name]
		email.PerAddressPerDay = 1
		r.manifest.Emails[table][name] = email
	}
	for range 2 {
		r.create("bookings", ada)
		r.create("orders", ada)
	}
	r.step()
	all := r.emails()
	assert.Equal(t, []string{StatusSent, StatusSent, StatusHeld, StatusHeld},
		[]string{all[0].Status, all[1].Status, all[2].Status, all[3].Status}, "a fixed address has a limit once its email sets one")

	r.now = r.now.Add(24 * time.Hour)
	r.create("bookings", ada)
	r.step()
	assert.Equal(t, StatusSent, r.emails()[4].Status, "a day later there is room again")
}

func (r *rig) statuses() []string {
	out := []string{}
	for _, e := range r.emails() {
		out = append(out, e.Status)
	}
	return out
}

func TestEmailsPastTheHourlyLimitGoOutAsTheHourFreesUp(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 2}
	start := r.now
	r.create("orders", `{"id":1}`)
	r.step()
	r.now = start.Add(10 * time.Minute)
	for id := 2; id <= 5; id++ {
		r.create("orders", fmt.Sprintf(`{"id":%d}`, id))
	}
	r.step()
	assert.Equal(t, []string{StatusSent, StatusSent, StatusWaiting, StatusWaiting, StatusWaiting}, r.statuses())
	waiting := r.emails()[2]
	assert.Equal(t, "the project reached its limit of 2 emails an hour. This one goes out by itself when there is room", *waiting.Reason)
	assert.Nil(t, waiting.FinishedAt)

	hour, err := r.svc.Hour(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Hour{Limit: 2, Sent: 2, Waiting: 3, RoomAt: ptr(start.Add(time.Hour))}, hour)

	r.now = start.Add(time.Hour - time.Second)
	r.step()
	require.Len(t, r.account.sent, 2, "no room yet")
	r.now = start.Add(time.Hour)
	r.create("orders", `{"id":6}`)
	r.step()
	assert.Equal(t, []string{StatusSent, StatusSent, StatusSent, StatusWaiting, StatusWaiting, StatusWaiting}, r.statuses(), "the oldest goes first")
	assert.Nil(t, r.emails()[2].Reason)

	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 50}
	r.step()
	assert.Len(t, r.account.sent, 6, "a higher limit lets the rest go at once")
	hour, err = r.svc.Hour(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Hour{Limit: 50, Sent: 5}, hour)
}

func TestTheHourlyLimitDoesNotStopARetryOrAPerson(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 1}
	r.account.answers = []mailsend.Result{busy}
	for id := 1; id <= 4; id++ {
		r.create("orders", fmt.Sprintf(`{"id":%d}`, id))
	}
	r.step()
	require.Equal(t, []string{StatusRetrying, StatusWaiting, StatusWaiting, StatusWaiting}, r.statuses())
	hour, err := r.svc.Hour(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Hour{Limit: 1, Retrying: 1, Waiting: 3}, hour)
	_, err = r.svc.SendAgain(context.Background(), r.emails()[3].ID)
	require.NoError(t, err)
	r.now = r.now.Add(30 * time.Second)
	r.step()
	assert.Equal(t, []string{StatusSent, StatusWaiting, StatusWaiting, StatusSent}, r.statuses())

	r.svc.UseAccount(Account{Off: "off"})
	r.step()
	assert.Equal(t, StatusRecorded, r.emails()[2].Status, "nothing waits for room on a server that sends nothing")
}

func TestAProviderThatIsDownDoesNotUndoTheLimits(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 3}
	r.account.answers = []mailsend.Result{busy, busy, busy, busy, busy}
	for id := 1; id <= 5; id++ {
		r.create("orders", fmt.Sprintf(`{"id":%d}`, id))
	}
	r.step()
	assert.Equal(t, []string{StatusRetrying, StatusRetrying, StatusRetrying, StatusWaiting, StatusWaiting}, r.statuses())
	r.account.answers = nil
	r.now = r.now.Add(30 * time.Second)
	r.step()
	assert.Equal(t, []string{StatusSent, StatusSent, StatusSent, StatusWaiting, StatusWaiting}, r.statuses())

	r = newRig(t)
	for range ToOnePersonPerDay + 1 {
		r.account.answers = append(r.account.answers, busy)
		r.create("bookings", ada)
	}
	r.step()
	assert.Len(t, r.account.sent, ToOnePersonPerDay)
	assert.Equal(t, StatusHeld, r.emails()[ToOnePersonPerDay].Status)
}

func TestARetryTakesOnePlaceUntilItFails(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 2}
	r.account.answers = []mailsend.Result{busy}
	r.create("orders", `{"id":1}`)
	r.step()
	r.now = r.now.Add(30 * time.Second)
	r.create("orders", `{"id":2}`)
	r.step()
	assert.Equal(t, []string{StatusSent, StatusSent}, r.statuses(), "a retry that goes out takes no second place")

	r.now = r.now.Add(time.Hour)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 1}
	r.account.answers = []mailsend.Result{busy, {Outcome: outbound.Final, Reason: "refused"}}
	r.create("orders", `{"id":3}`)
	r.step()
	r.now = r.now.Add(30 * time.Second)
	r.create("orders", `{"id":4}`)
	r.step()
	assert.Equal(t, []string{StatusFailed, StatusSent}, r.statuses()[2:], "one that fails gives its place back")
}

func TestManyEmailsAPersonSendsAllGoPastTheWaitingOnes(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 1}
	for id := range 2*batch + 2 {
		r.create("orders", fmt.Sprintf(`{"id":%d}`, id))
	}
	r.step()
	for _, e := range r.emails()[batch+1:] {
		_, err := r.svc.SendAgain(context.Background(), e.ID)
		require.NoError(t, err)
	}
	r.step()
	r.step()
	assert.Len(t, r.account.sent, 1+batch+1)
	assert.Equal(t, StatusWaiting, r.emails()[1].Status)
}

func TestARetryDelaysWhenThereIsRoomAgain(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 3}
	start := r.now
	r.create("orders", `{"id":1}`)
	r.step()
	r.now = start.Add(10 * time.Minute)
	r.create("orders", `{"id":2}`)
	r.step()
	r.account.answers = []mailsend.Result{busy}
	r.create("orders", `{"id":3}`)
	r.step()
	hour, err := r.svc.Hour(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Hour{Limit: 3, Sent: 2, Retrying: 1, RoomAt: ptr(start.Add(time.Hour))}, hour)
}

func TestAnEmailThatWaitedLongIsKeptAfterItIsSent(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = &proxy.RouteLimits{EmailsPerHour: 1}
	r.create("orders", `{"id":1}`)
	r.create("orders", `{"id":2}`)
	r.step()
	r.now = r.now.AddDate(0, 0, defaultRetention+1)
	r.step()
	r.now = r.now.Add(2 * time.Minute)
	r.step()
	assert.Equal(t, StatusSent, r.only().Status, "the limits count it for a day")
}

func TestAPersonWhoSendsItMeanwhileIsNotOverruled(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	_, err := r.pool.Exec(context.Background(), `update email.deliveries set status = 'waiting'`)
	require.NoError(t, err)
	r.designs.onLive = func() {
		r.designs.onLive = nil
		_, err := r.svc.SendAgain(context.Background(), r.only().ID)
		require.NoError(t, err)
	}
	r.step()
	assert.Empty(t, r.account.sent)
	assert.Equal(t, StatusPending, r.only().Status)
	r.step()
	require.Len(t, r.account.sent, 1)
	assert.Equal(t, r.only().ID+":2", r.account.sent[0].IdempotencyKey)
}

func TestAServerThatLosesTheLockStopsSending(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.create("bookings", ada)
	alive, released := true, false
	r.svc.election.Leader = leader{lease: lease{&alive, &released}}
	r.account.onSend = func() { alive, r.svc.election.Leader = false, leader{} }
	r.step()
	assert.Len(t, r.account.sent, 1)
	assert.Equal(t, []string{StatusSent, StatusPending}, r.statuses())
}

func TestNoHourlyLimitMeansAnyNumber(t *testing.T) {
	r := newRig(t)
	r.svc.deps.PerHour = 0
	r.create("orders", ada)
	r.step()
	assert.Len(t, r.account.sent, 1)
	hour, err := r.svc.Hour(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Hour{Sent: 1}, hour)
}

func ptr[T any](v T) *T { return &v }

func TestAServerThatMayNotSendRecordsTheEmail(t *testing.T) {
	r := newRig(t)
	r.svc.UseAccount(Account{Off: "local work does not send email"})
	r.create("bookings", ada)
	r.create("bookings", `{"id":2}`)
	r.step()
	assert.Empty(t, r.account.sent)
	all := r.emails()
	assert.Equal(t, StatusRecorded, all[0].Status)
	assert.Equal(t, "Thank you Ada", *all[0].Subject)
	assert.Equal(t, "local work does not send email", *all[0].Reason)
	assert.Nil(t, all[0].SentAt)
	assert.Equal(t, "local work does not send email. It could not have been sent: the record has no address", *all[1].Reason)
	assert.NotEmpty(t, New(Deps{}).currentAccount().Off, "nothing is sent before an account is given")
}

func TestADatabaseThatCannotBeReadUsesNoAttempt(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.designs.live = errDown
	for range outbound.MaxAttempts + 1 {
		assert.ErrorIs(t, r.svc.Step(context.Background()), errDown)
	}
	r.svc.UseAccount(Account{Off: "off"})
	assert.ErrorIs(t, r.svc.Step(context.Background()), errDown)
	r.svc.UseAccount(Account{Sender: r.account})
	r.designs.live = nil
	r.step()
	assert.Len(t, r.account.sent, 1)
	assert.Equal(t, 1, r.only().Attempts)
}

func TestAnEmailThatStopsTheServerEachTimeIsGivenUp(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	_, err := r.pool.Exec(context.Background(), `update email.deliveries set status = 'sending', attempts = 5, cycle_attempts = 5`)
	require.NoError(t, err)
	r.step()
	assert.Empty(t, r.account.sent)
	assert.Equal(t, StatusFailed, r.only().Status)
}

func TestOldEmailsAreDeletedAndUnsentOnesAreNot(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.step()
	r.create("bookings", ada)
	r.account.answers = []mailsend.Result{busy}
	r.step()
	r.manifest.Limits = &proxy.RouteLimits{EmailDeliveryRetentionDays: 2}
	r.now = r.now.AddDate(0, 0, 1)
	_, err := r.pool.Exec(context.Background(), `update email.deliveries set next_attempt_at = '2099-01-01' where status = 'retrying'`)
	require.NoError(t, err)
	r.step()
	assert.Len(t, r.emails(), 2)
	r.now = r.now.AddDate(0, 0, 2)
	r.step()
	assert.Equal(t, StatusRetrying, r.only().Status)

	kept := New(Deps{RetentionDays: 400, Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{} }, Now: func() time.Time { return r.now }})
	require.NoError(t, kept.prune(context.Background(), store{r.pool}))
}

func TestTheChangeLogWaitsForTheStoreAndNotForever(t *testing.T) {
	r := newRig(t)
	starting := fmt.Errorf("%w: %w", emaildesigns.ErrOff, emaildesigns.ErrStarting)
	r.designs.off = starting
	assert.False(t, r.svc.Ready())
	assert.ErrorIs(t, r.svc.Fold(context.Background(), r.txn("bookings", ada)), emaildesigns.ErrStarting)
	assert.NoError(t, r.svc.Step(context.Background()))
	r.designs.off = emaildesigns.ErrOff
	assert.NoError(t, r.svc.Fold(context.Background(), r.txn("bookings", ada)))
	r.designs.off = nil
	assert.True(t, r.svc.Ready())
	assert.NoError(t, r.svc.Fold(context.Background(), r.txn("comments", ada)))
	assert.Empty(t, r.emails())
	r.pool.Close()
	assert.Error(t, r.svc.Fold(context.Background(), r.txn("bookings", ada)), "a batch that was not queued is read again")
	assert.Error(t, r.svc.Step(context.Background()))
}

func TestOnlyTheLeaderSends(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.svc.election.Leader = leader{}
	r.step()
	r.svc.election.Leader = leader{err: errDown}
	assert.ErrorIs(t, r.svc.Step(context.Background()), errDown)
	assert.Empty(t, r.account.sent)
}

func TestRunSendsUntilItIsStopped(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.svc.deps.Tick = 5 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	r.account.onSend = func() { time.AfterFunc(20*time.Millisecond, stop) }
	done := make(chan struct{})
	go func() { r.svc.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not stop")
	}
	assert.Len(t, r.account.sent, 1)
	New(Deps{}).Run(context.Background()) // No leader to ask, so it returns.
}

func TestAnEmailWhoseEndCannotBeWrittenIsStillBeingSent(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	_, err := r.pool.Exec(context.Background(), "alter table email.delivery_attempts rename to gone")
	require.NoError(t, err)
	assert.ErrorContains(t, r.svc.Step(context.Background()), "record the attempt")
	e := r.only()
	assert.Equal(t, StatusSending, e.Status, "its end and its attempt are written together or not at all")
	_, err = r.svc.Get(context.Background(), e.ID)
	assert.ErrorContains(t, err, "attempts")
}

// A failure must never read as "none", which would let an email past a limit.
func TestEveryReadAndWriteSaysThatTheDatabaseIsGone(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	e, st, ctx := r.only(), store{r.pool}, context.Background()
	r.pool.Close()
	for doing, call := range map[string]func() error{
		"claim":                func() error { return st.claim(ctx, &e, r.now) },
		"keep the drawn email": func() error { return st.keep(ctx, &e) },
		"read the drawn email": func() error { return st.written(ctx, &e) },
		"wait":                 func() error { return st.wait(ctx, "full") },
		"read the hour":        func() error { _, err := st.nthNewestSent(ctx, r.now, 1); return err },
		"list":                 func() error { _, err := st.due(ctx, r.now, 1, false); return err },
		"count":                func() error { _, err := st.usedBy(ctx, r.now, e.Name, "ada@mail.test"); return err },
		"prune":                func() error { return st.prune(ctx, r.now) },
	} {
		assert.ErrorContains(t, call(), "emailoutbox: "+doing+": ")
	}
	_, err := r.svc.Hour(ctx)
	assert.ErrorContains(t, err, "emailoutbox: count: ")
}
