package tablefeed

import (
	"fmt"
	"testing"
	"time"
)

// clock is a time the test moves.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestFeed() (*Feed, *clock) {
	c := &clock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	return NewFeed("postgres", c.now), c
}

func msg(db, epoch string, seq uint64, interval int, all bool, tables ...string) string {
	if tables == nil {
		tables = []string{}
	}
	quoted := ""
	for i, t := range tables {
		if i > 0 {
			quoted += ","
		}
		quoted += fmt.Sprintf("%q", t)
	}
	return fmt.Sprintf(`{"v":1,"db":%q,"epoch":%q,"seq":%d,"interval_ms":%d,"all":%t,"tables":[%s]}`,
		db, epoch, seq, interval, all, quoted)
}

func part(t *testing.T, f *Feed, tables ...string) string {
	t.Helper()
	p, ok := f.Part(tables, false)
	if !ok {
		t.Fatalf("the feed is not live, want a part")
	}
	return p
}

func TestAFeedIsNotLiveUntilAMessageForItsDatabaseArrives(t *testing.T) {
	f, _ := newTestFeed()
	if f.Live() {
		t.Fatal("live before anything was heard")
	}
	f.Subscribed()
	if f.Live() {
		t.Fatal("live on a subscription alone: a message published before it was missed")
	}
	f.Message(msg("other", "e1", 1, 1000, false))
	if f.Live() {
		t.Fatal("live on a message for another database")
	}
	f.Message(msg("postgres", "e1", 1, 1000, false))
	if !f.Live() {
		t.Fatal("not live after a message for this database")
	}
}

func TestAFeedGoesDownAfterThreeIntervalsOrFiveSeconds(t *testing.T) {
	cases := []struct {
		name     string
		interval int
		alive    time.Duration
		down     time.Duration
	}{
		{"a short interval waits the five second floor", 1000, 5 * time.Second, 5*time.Second + time.Millisecond},
		{"a long interval waits three of them", 4000, 12 * time.Second, 12*time.Second + time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, clk := newTestFeed()
			f.Subscribed()
			f.Message(msg("postgres", "e1", 1, c.interval, false))
			clk.advance(c.alive)
			if !f.Live() {
				t.Errorf("down after %v, want live until %v", c.alive, c.down)
			}
			clk.advance(c.down - c.alive)
			if f.Live() {
				t.Errorf("still live after %v", c.down)
			}
			if _, ok := f.Part(nil, false); ok {
				t.Error("a part was given while the feed was down")
			}
			f.Message(msg("postgres", "e1", 2, c.interval, false))
			if !f.Live() {
				t.Error("a new message did not bring the feed back")
			}
		})
	}
}

func TestAWriteToATableChangesOnlyThatTablesPart(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	company, jobs := part(t, f, "public.company"), part(t, f, "public.job_post")

	f.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if part(t, f, "public.company") == company {
		t.Error("a write to company did not change its part")
	}
	if part(t, f, "public.job_post") != jobs {
		t.Error("a write to company changed job_post's part")
	}
}

func TestAnAnswerReadingTwoTablesChangesWithEither(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	both := []string{"public.company", "public.job_post"}
	before, _ := f.Part(both, false)
	f.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	afterCompany, _ := f.Part(both, false)
	f.Message(msg("postgres", "e1", 3, 1000, false, "public.job_post"))
	afterJob, _ := f.Part(both, false)
	if before == afterCompany || afterCompany == afterJob {
		t.Errorf("parts did not move with each write: %q %q %q", before, afterCompany, afterJob)
	}
}

func TestAHeartbeatChangesNothing(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("postgres", "e1", 2, 1000, false))
	if part(t, f, "public.company") != before {
		t.Error("a pass that changed nothing changed a part")
	}
}

func TestASkippedSequenceNumberMovesEveryPart(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("postgres", "e1", 3, 1000, false))
	if part(t, f, "public.company") == before {
		t.Error("a gap in the sequence did not move the generation")
	}
}

func TestANewEpochMovesEveryPart(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("postgres", "e2", 1, 1000, false))
	if part(t, f, "public.company") == before {
		t.Error("a new epoch did not move the generation")
	}
}

func TestAnAllMessageMovesEveryPart(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("postgres", "e1", 2, 1000, true))
	if part(t, f, "public.company") == before {
		t.Error("an all message did not move the generation")
	}
}

func TestAMessageForAnotherDatabaseChangesNothing(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Message(msg("other", "zz", 9, 1000, true, "public.company"))
	if part(t, f, "public.company") != before {
		t.Error("another database's message moved this one's parts")
	}
}

func TestResubscribingMovesEveryPartAndWaitsForAMessage(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	f.Subscribed()
	if f.Live() {
		t.Fatal("live straight after resubscribing")
	}
	// The next message has a sequence number that means nothing against the old subscription.
	f.Message(msg("postgres", "e1", 40, 1000, false))
	if after := part(t, f, "public.company"); after == before {
		t.Error("a resubscription did not move the generation")
	}
}

func TestAnUnreadableMessageIsTreatedAsALostOne(t *testing.T) {
	for _, raw := range []string{`not json`, `{"v":2,"db":"postgres","epoch":"e1","seq":2}`} {
		f, _ := newTestFeed()
		f.Subscribed()
		f.Message(msg("postgres", "e1", 1, 1000, false))
		before := part(t, f, "public.company")
		f.Message(raw)
		if part(t, f, "public.company") == before {
			t.Errorf("%q left every answer standing", raw)
		}
	}
}

func TestATableNameIsReadTheWayPostgresWritesIt(t *testing.T) {
	cases := map[string]string{
		`public.company`:     "public.company",
		`public."user"`:      "public.user",
		`"My Schema"."a""b"`: `My Schema.a"b`,
		`app.job_post`:       "app.job_post",
	}
	for in, want := range cases {
		got, ok := ParseQualified(in)
		if !ok || got != want {
			t.Errorf("ParseQualified(%s) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{``, `company`, `a.b.c`, `public.`, `.t`, `"unterminated.t`} {
		if got, ok := ParseQualified(in); ok {
			t.Errorf("ParseQualified(%q) = %q, want it refused", in, got)
		}
	}
}

func TestAQuotedTableInAMessageMatchesTheBareName(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.user")
	f.Message(msg("postgres", "e1", 2, 1000, false, `public."user"`))
	if part(t, f, "public.user") == before {
		t.Error("a write to a quoted name did not reach the bare one")
	}
}

func TestAnAnswerThatDependsOnEverythingMovesWithAnyWrite(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before, _ := f.Part(nil, true)
	f.Message(msg("postgres", "e1", 2, 1000, false, "public.unrelated"))
	after, _ := f.Part(nil, true)
	if before == after {
		t.Error("a write somewhere did not move the part of an answer that depends on everything")
	}
}
