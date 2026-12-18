package restcache

// A real Postgres with pg_keyspace behind these tests, and a real RESP keyspace in front of the cache.
// They are skipped unless the environment names both:
//
//	SUPATYPE_TEST_ROWCACHE_DSN        a superuser DSN for a throwaway database
//	SUPATYPE_TEST_KEYSPACE_ADDR       its RESP listener (host:port)
//	SUPATYPE_TEST_KEYSPACE_USERNAME   the RESP login (default "supatype")
//	SUPATYPE_TEST_KEYSPACE_PASSWORD   its password
//
// What they prove is behaviour, not configuration: a write made on a plain SQL connection, which is
// the path psql, a trigger and a function all take, must not leave an old answer being served.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	vkgo "github.com/valkey-io/valkey-go"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/proxy"
)

const feedChannel = "supacache:table_changes"

type liveFixture struct {
	dsn, addr, user, password string
	pool                      *pgxpool.Pool
	cache                     keyspace.Client
	pub                       *publisher
}

func liveEnv(t *testing.T) *liveFixture {
	t.Helper()
	fx := &liveFixture{
		dsn:      os.Getenv("SUPATYPE_TEST_ROWCACHE_DSN"),
		addr:     os.Getenv("SUPATYPE_TEST_KEYSPACE_ADDR"),
		user:     os.Getenv("SUPATYPE_TEST_KEYSPACE_USERNAME"),
		password: os.Getenv("SUPATYPE_TEST_KEYSPACE_PASSWORD"),
	}
	if fx.dsn == "" || fx.addr == "" {
		t.Skip("SUPATYPE_TEST_ROWCACHE_DSN and SUPATYPE_TEST_KEYSPACE_ADDR are not set")
	}
	if fx.user == "" {
		fx.user = "supatype"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, fx.dsn)
	if err != nil {
		t.Fatalf("connecting to postgres: %v", err)
	}
	t.Cleanup(pool.Close)
	fx.pool = pool
	fx.cache = warmKeyspace(t, fx)
	fx.pub = newPublisher(t, fx)
	return fx
}

func (fx *liveFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := fx.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// dbName is the database the DSN names, which is what a feed message must say to be heard.
func (fx *liveFixture) dbName(t *testing.T) string {
	t.Helper()
	var name string
	if err := fx.pool.QueryRow(context.Background(), "select current_database()").Scan(&name); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	return name
}

// publisher plays the decode worker: it publishes contract messages on the feed channel over RESP.
type publisher struct {
	t     *testing.T
	vk    vkgo.Client
	db    string
	epoch string

	mu  sync.Mutex
	seq uint64
}

func newPublisher(t *testing.T, fx *liveFixture) *publisher {
	t.Helper()
	vk, err := vkgo.NewClient(vkgo.ClientOption{
		InitAddress:  []string{fx.addr},
		Username:     fx.user,
		Password:     fx.password,
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("publisher: %v", err)
	}
	t.Cleanup(vk.Close)
	return &publisher{t: t, vk: vk, db: fx.dbName(t), epoch: "9f2c4a1b7e3d5c60"}
}

type feedMessage struct {
	V          int      `json:"v"`
	DB         string   `json:"db"`
	Epoch      string   `json:"epoch"`
	Seq        uint64   `json:"seq"`
	IntervalMS int      `json:"interval_ms"`
	All        bool     `json:"all"`
	Tables     []string `json:"tables"`
}

// publish sends one drain pass naming tables. No tables is a heartbeat.
func (p *publisher) publish(tables ...string) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	if tables == nil {
		tables = []string{}
	}
	raw, err := json.Marshal(feedMessage{V: 1, DB: p.db, Epoch: p.epoch, Seq: p.seq, IntervalMS: 1000, Tables: tables})
	if err != nil {
		p.t.Fatalf("encoding a feed message: %v", err)
	}
	cmd := p.vk.B().Publish().Channel(feedChannel).Message(string(raw)).Build()
	if err := p.vk.Do(context.Background(), cmd).Error(); err != nil {
		p.t.Fatalf("PUBLISH: %v", err)
	}
}

// heartbeat keeps the feed live for the life of the test, as a worker's idle passes do.
func (p *publisher) heartbeat(ctx context.Context) {
	go func() {
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				p.publish()
			}
		}
	}()
}

// sqlUpstream answers a GET by running a query on the real database, the way PostgREST would, and
// counts how often it is reached.
type sqlUpstream struct {
	pool  *pgxpool.Pool
	query func(*http.Request) string
	mu    sync.Mutex
	calls int
}

func (u *sqlUpstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	var body string
	sql := "select coalesce(json_agg(q), '[]'::json)::text from (" + u.query(req) + ") q"
	if err := u.pool.QueryRow(req.Context(), sql).Scan(&body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// liveDeps is the cache deps for a database whose tables are all declared cacheable.
func liveDeps(fx *liveFixture, tables ...string) Deps {
	cfg := apiconfig.DefaultApiConfig()
	cfg.Rest.CacheMaxTTL = 300
	declared := map[string]proxy.TableCache{}
	scoped := map[string]bool{}
	yes := true
	for _, table := range tables {
		cfg.Rest.CacheTables[table] = apiconfig.RestTableCacheConfig{Enabled: true}
		declared[table] = proxy.TableCache{Enabled: &yes}
		scoped[table] = false
	}
	return Deps{
		Store:          staticStore{cfg: cfg},
		Cache:          fx.cache,
		Config:         &config.Config{Mode: "standalone", JWTSecret: "secret"},
		SchemaFor:      func(*http.Request) string { return "public" },
		MaxRowsFor:     func(*http.Request) string { return "" },
		IdentityScoped: func(context.Context) (map[string]bool, bool) { return scoped, true },
		Declared:       func(*http.Request) map[string]proxy.TableCache { return declared },
	}
}

// liveGet is one cached GET: the status header the cache reported and the body.
func liveGet(h http.Handler, path string) (status, body string) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Supatype-Cache", "max-age=120")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Header().Get(statusHeader), rec.Body.String()
}

// eventually polls get until its body contains want, which is how a write reaching a cache through a
// feed is observed: the staleness is bounded by one worker pass plus delivery, not zero.
func eventually(t *testing.T, within time.Duration, get func() (string, string), want string) (status, body string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		status, body = get()
		if strings.Contains(body, want) || time.Now().After(deadline) {
			return status, body
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// uniqueName keeps one test's tables apart from another's and from a previous run's.
func uniqueName(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano()%1_000_000_000)
}

// warmKeyspace connects and waits for the first command to be answered. The client gives every read
// 100ms, which a first connection through a container port mapping can overrun, and a few such
// failures open its circuit breaker for half a minute; a fresh client is the quick way past that.
func warmKeyspace(t *testing.T, fx *liveFixture) keyspace.Client {
	t.Helper()
	var last error
	for range 30 {
		c, err := keyspace.New(fx.addr, keyspace.Auth{Username: fx.user, Password: fx.password})
		if err != nil {
			last = err
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if _, err := c.GetBytes(context.Background(), "supatype-test:warmup"); err == nil {
			t.Cleanup(c.Close)
			return c
		} else {
			last = err
		}
		c.Close()
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the keyspace does not answer: %v", last)
	return nil
}
