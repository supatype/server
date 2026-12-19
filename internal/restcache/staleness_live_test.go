package restcache

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// These are the tests the response cache never had: a write that does not go through REST. The cache
// keeps whole GET answers and nothing cleared them early, so a psql UPDATE, a trigger or a function
// left the old answer being served until the TTL ran out.

// livePipeline is one table set, one cache and one upstream on the real database.
type livePipeline struct {
	h        http.Handler
	upstream *sqlUpstream
	tables   []string
}

func newPipeline(t *testing.T, fx *liveFixture, query func(*http.Request) string, tables ...string) *livePipeline {
	t.Helper()
	up := &sqlUpstream{pool: fx.pool, query: query}
	d := wireInvalidation(t, fx, liveDeps(fx, tables...))
	return &livePipeline{h: Middleware(d, up), upstream: up, tables: tables}
}

func (p *livePipeline) get(path string) func() (string, string) {
	return func() (string, string) { return liveGet(p.h, path) }
}

// waitLive returns once the cache will serve and store, which is once the feed is live. With no
// feed publishing it gives up quietly, and the caller's assertions say what the cache did.
func waitLive(t *testing.T, p *livePipeline, probePath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if status, _ := liveGet(p.h, probePath); status != "BYPASS" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the cache never went live although the feed was publishing")
}

func pathQuery(req *http.Request) string {
	return "select * from " + strings.TrimPrefix(req.URL.Path, "/") + " order by 1"
}

// The headline case. An UPDATE on a plain SQL connection must not leave the old answer being served.
func TestLiveAPsqlUpdateLeavesNoStaleAnswer(t *testing.T) {
	for _, publishing := range []bool{false, true} {
		name := map[bool]string{false: "no feed publishing", true: "feed publishing"}[publishing]
		t.Run(name, func(t *testing.T) {
			fx := liveEnv(t)
			company, probe := uniqueName("rcl_company"), uniqueName("rcl_probe")
			for _, table := range []string{company, probe} {
				fx.exec(t, "create table "+table+" (id int primary key, name text)")
				fx.exec(t, "insert into "+table+" values (1, 'before')")
				t.Cleanup(func() { fx.exec(t, "drop table if exists "+table) })
			}
			p := newPipeline(t, fx, pathQuery, company, probe)
			if publishing {
				ctx, stop := context.WithCancel(context.Background())
				t.Cleanup(stop)
				fx.pub.heartbeat(ctx)
				waitLive(t, p, "/"+probe)
			}
			get := p.get("/" + company)

			s1, b1 := get()
			s2, _ := get()
			fx.exec(t, "update "+company+" set name = 'after' where id = 1")
			if publishing {
				fx.pub.publish("public." + company)
			}
			s3, b3 := eventually(t, 3*time.Second, get, "after")

			if !strings.Contains(b3, "after") {
				t.Fatalf("a psql UPDATE left a stale answer: statuses %s, %s, %s; first body %s; body after the UPDATE %s",
					s1, s2, s3, b1, b3)
			}
			if publishing {
				if s1 != "MISS" || s2 != "HIT" || s3 != "MISS" {
					t.Errorf("statuses = %s, %s, %s; want MISS, HIT, MISS", s1, s2, s3)
				}
				if s4, b4 := get(); s4 != "HIT" || !strings.Contains(b4, "after") {
					t.Errorf("the answer after the write was not kept: %s %s", s4, b4)
				}
				return
			}
			if s1 != "BYPASS" || s2 != "BYPASS" || s3 != "BYPASS" {
				t.Errorf("with no feed the cache must bypass: statuses = %s, %s, %s", s1, s2, s3)
			}
		})
	}
}

// A table embedded through select= is part of the answer, so a write to it must clear it.
func TestLiveAWriteToAnEmbeddedTableLeavesNoStaleAnswer(t *testing.T) {
	fx := liveEnv(t)
	company, post, probe := uniqueName("rcl_co"), uniqueName("rcl_jp"), uniqueName("rcl_probe")
	fx.exec(t, "create table "+company+" (id int primary key, name text)")
	fx.exec(t, "create table "+post+" (id int primary key, title text, "+company+"_id int references "+company+"(id))")
	fx.exec(t, "create table "+probe+" (id int primary key)")
	fx.exec(t, "insert into "+company+" values (1, 'Acme')")
	fx.exec(t, "insert into "+post+" values (1, 'Engineer', 1)")
	t.Cleanup(func() {
		fx.exec(t, "drop table if exists "+post)
		fx.exec(t, "drop table if exists "+company)
		fx.exec(t, "drop table if exists "+probe)
	})
	query := func(req *http.Request) string {
		if strings.HasPrefix(req.URL.Path, "/"+post) {
			return "select p.id, p.title, c.name as company from " + post + " p join " + company + " c on c.id = p." + company + "_id"
		}
		return pathQuery(req)
	}
	p := newPipeline(t, fx, query, company, post, probe)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	fx.pub.heartbeat(ctx)
	waitLive(t, p, "/"+probe)
	get := p.get("/" + post + "?select=*," + company + "(*)")

	s1, _ := get()
	s2, _ := get()
	fx.exec(t, "update "+company+" set name = 'Globex' where id = 1")
	fx.pub.publish("public." + company)
	s3, b3 := eventually(t, 3*time.Second, get, "Globex")

	if !strings.Contains(b3, "Globex") {
		t.Fatalf("a write to the embedded table left a stale answer: statuses %s, %s, %s; body %s", s1, s2, s3, b3)
	}
	if s1 != "MISS" || s2 != "HIT" || s3 != "MISS" {
		t.Errorf("statuses = %s, %s, %s; want MISS, HIT, MISS", s1, s2, s3)
	}
	// A change to a table the answer does not read must not throw it away.
	fx.pub.publish("public." + probe)
	time.Sleep(400 * time.Millisecond)
	if s5, _ := get(); s5 != "HIT" {
		t.Errorf("a write to an unrelated table cleared the answer: status %s", s5)
	}
}

// A row policy that reads another table makes that table part of the answer.
func TestLiveAWriteToATableAPolicyReadsLeavesNoStaleAnswer(t *testing.T) {
	fx := liveEnv(t)
	item, flag, probe := uniqueName("rcl_item"), uniqueName("rcl_flag"), uniqueName("rcl_probe")
	fx.exec(t, "create table "+flag+" (id int primary key, on_ boolean)")
	fx.exec(t, "create table "+item+" (id int primary key, name text)")
	fx.exec(t, "create table "+probe+" (id int primary key)")
	fx.exec(t, "insert into "+flag+" values (1, true)")
	fx.exec(t, "insert into "+item+" values (1, 'visible')")
	fx.exec(t, "alter table "+item+" enable row level security")
	fx.exec(t, "create policy p on "+item+" using (exists (select 1 from "+flag+" where on_))")
	t.Cleanup(func() {
		fx.exec(t, "drop table if exists "+item)
		fx.exec(t, "drop table if exists "+flag)
		fx.exec(t, "drop table if exists "+probe)
	})
	query := func(req *http.Request) string {
		if req.URL.Path == "/"+item {
			return "select name from " + item + " where exists (select 1 from " + flag + " where on_)"
		}
		return pathQuery(req)
	}
	p := newPipeline(t, fx, query, item, flag, probe)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	fx.pub.heartbeat(ctx)
	waitLive(t, p, "/"+probe)
	get := p.get("/" + item)

	s1, b1 := get()
	s2, _ := get()
	if !strings.Contains(b1, "visible") {
		t.Fatalf("the first answer should show the row: %s", b1)
	}
	fx.exec(t, "update "+flag+" set on_ = false where id = 1")
	fx.pub.publish("public." + flag)
	s3, b3 := eventually(t, 3*time.Second, get, "[]")

	if strings.Contains(b3, "visible") {
		t.Fatalf("a write to a table the policy reads left a stale answer: statuses %s, %s, %s; body %s", s1, s2, s3, b3)
	}
	if s1 != "MISS" || s2 != "HIT" || s3 != "MISS" {
		t.Errorf("statuses = %s, %s, %s; want MISS, HIT, MISS", s1, s2, s3)
	}
}

// PostgREST joins through a junction table that select= never names, so a write to the junction alone
// changes the answer.
func TestLiveAWriteToAJunctionTableLeavesNoStaleAnswer(t *testing.T) {
	fx := liveEnv(t)
	post, tag, junction, probe := uniqueName("rcl_post"), uniqueName("rcl_tag"), uniqueName("rcl_pt"), uniqueName("rcl_probe")
	fx.exec(t, "create table "+post+" (id int primary key)")
	fx.exec(t, "create table "+tag+" (id int primary key, name text)")
	fx.exec(t, "create table "+junction+" (post_id int references "+post+"(id), tag_id int references "+tag+"(id), primary key (post_id, tag_id))")
	fx.exec(t, "create table "+probe+" (id int primary key)")
	fx.exec(t, "insert into "+post+" values (1)")
	fx.exec(t, "insert into "+tag+" values (1, 'red'), (2, 'blue')")
	fx.exec(t, "insert into "+junction+" values (1, 1)")
	t.Cleanup(func() {
		for _, tbl := range []string{junction, post, tag, probe} {
			fx.exec(t, "drop table if exists "+tbl)
		}
	})
	query := func(req *http.Request) string {
		if strings.HasPrefix(req.URL.Path, "/"+post) {
			return "select p.id, (select json_agg(t.name) from " + junction + " j join " + tag + " t on t.id = j.tag_id where j.post_id = p.id) as tags from " + post + " p"
		}
		return pathQuery(req)
	}
	p := newPipeline(t, fx, query, post, tag, probe)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	fx.pub.heartbeat(ctx)
	waitLive(t, p, "/"+probe)
	get := p.get("/" + post + "?select=*," + tag + "(*)")

	s1, _ := get()
	s2, _ := get()
	fx.exec(t, "insert into "+junction+" values (1, 2)")
	fx.pub.publish("public." + junction)
	s3, b3 := eventually(t, 3*time.Second, get, "blue")

	if !strings.Contains(b3, "blue") {
		t.Fatalf("a write to the junction table left a stale answer: statuses %s, %s, %s; body %s", s1, s2, s3, b3)
	}
}

// A select item that is not a column is a computed field, a function of the row that can read anything.
func TestLiveAComputedFieldIsNotCachedOnTheStrengthOfItsOwnTable(t *testing.T) {
	fx := liveEnv(t)
	person, other, probe := uniqueName("rcl_person"), uniqueName("rcl_other"), uniqueName("rcl_probe")
	fx.exec(t, "create table "+person+" (id int primary key)")
	fx.exec(t, "create table "+other+" (id int primary key, name text)")
	fx.exec(t, "create table "+probe+" (id int primary key)")
	fx.exec(t, "insert into "+person+" values (1)")
	fx.exec(t, "insert into "+other+" values (1, 'before')")
	fn := uniqueName("full_name")
	fx.exec(t, "create function public."+fn+"(r "+person+") returns text language sql stable as $$ select name from "+other+" where id = 1 $$")
	t.Cleanup(func() {
		fx.exec(t, "drop function if exists public."+fn+"("+person+")")
		for _, tbl := range []string{person, other, probe} {
			fx.exec(t, "drop table if exists "+tbl)
		}
	})
	query := func(req *http.Request) string {
		if req.URL.Path == "/"+person {
			return "select id, (select name from " + other + " where id = 1) as " + fn + " from " + person
		}
		return pathQuery(req)
	}
	p := newPipeline(t, fx, query, person, other, probe)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	fx.pub.heartbeat(ctx)
	waitLive(t, p, "/"+probe)
	get := p.get("/" + person + "?select=id," + fn)

	s1, _ := get()
	s2, _ := get()
	fx.exec(t, "update "+other+" set name = 'after' where id = 1")
	fx.pub.publish("public." + other)
	s3, b3 := eventually(t, 3*time.Second, get, "after")

	if !strings.Contains(b3, "after") {
		t.Fatalf("a computed field read another table and its write left a stale answer: statuses %s, %s, %s; body %s", s1, s2, s3, b3)
	}
}
