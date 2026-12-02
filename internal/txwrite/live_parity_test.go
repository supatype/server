package txwrite

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const paritySchema = "txw_parity"

// seen is what the trigger records about the session a write ran in.
type seen struct {
	User       string          `json:"user"`
	SearchPath string          `json:"search_path"`
	Method     string          `json:"method"`
	Path       string          `json:"path"`
	Claims     json.RawMessage `json:"claims"`
	Headers    map[string]any  `json:"headers"`
	Cookies    string          `json:"cookies"`
	Flag       string          `json:"flag"`
}

// T8: the same write, through PostgREST and through Begin, runs in the same session: role,
// search_path, the request.* settings and a role setting of authenticated. request.headers is the one
// place they differ, and ours is exactly the documented set.
func TestLiveT8ParityWithPostgREST(t *testing.T) {
	rest := os.Getenv(envPostgREST)
	if rest == "" {
		t.Skip("set " + envPostgREST + " to compare with a real PostgREST")
	}
	l := newLive(t)
	l.exec(`create schema if not exists `+paritySchema,
		`drop table if exists `+paritySchema+`.parity`,
		`create table `+paritySchema+`.parity (id serial primary key, label text, seen jsonb)`,
		`create or replace function `+paritySchema+`.record() returns trigger language plpgsql as $$ begin
		   new.seen := jsonb_build_object('user', current_user, 'search_path', current_setting('search_path'),
		     'method', current_setting('request.method', true), 'path', current_setting('request.path', true),
		     'claims', current_setting('request.jwt.claims', true)::jsonb, 'headers', current_setting('request.headers', true)::jsonb,
		     'cookies', current_setting('request.cookies', true), 'flag', current_setting('work_mem'));
		   return new; end $$`,
		`create trigger record before insert on `+paritySchema+`.parity for each row execute function `+paritySchema+`.record()`,
		`grant usage on schema `+paritySchema+` to authenticated`,
		`grant insert, select on `+paritySchema+`.parity to authenticated`,
		`grant usage on all sequences in schema `+paritySchema+` to authenticated`,
		`alter role authenticated set work_mem = '5MB'`,
		`notify pgrst, 'reload schema'`)
	t.Cleanup(func() {
		l.exec(`alter role authenticated reset work_mem`, `drop table if exists `+paritySchema+`.parity`)
	})

	claims := jwt.MapClaims{"role": AppRole, "sub": alice, "exp": time.Now().Add(time.Hour).Unix()}
	viaREST := postViaPostgREST(t, l, rest, claims)
	viaTx := writeViaBegin(t, l, claims)

	if viaREST.User != viaTx.User || viaTx.User != AppRole {
		t.Errorf("current_user: rest %q, tx %q", viaREST.User, viaTx.User)
	}
	norm := func(s string) string { return strings.NewReplacer(`"`, "", " ", "").Replace(s) }
	if norm(viaREST.SearchPath) != norm(viaTx.SearchPath) {
		t.Errorf("search_path: rest %q, tx %q", viaREST.SearchPath, viaTx.SearchPath)
	}
	for name, pair := range map[string][2]string{
		"request.method":  {viaREST.Method, viaTx.Method},
		"request.path":    {viaREST.Path, viaTx.Path},
		"request.cookies": {viaREST.Cookies, viaTx.Cookies},
		"role setting":    {viaREST.Flag, viaTx.Flag},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: rest %q, tx %q", name, pair[0], pair[1])
		}
	}
	var a, b map[string]any
	_ = json.Unmarshal(viaREST.Claims, &a)
	_ = json.Unmarshal(viaTx.Claims, &b)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("request.jwt.claims: rest %v, tx %v", a, b)
	}
	var names []string
	for k := range viaTx.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "x-request-id,x-supatype-mcp-client,x-supatype-via"; got != want {
		t.Errorf("request.headers is exactly the documented set: got %s, want %s", got, want)
	}
	if _, ok := viaREST.Headers["authorization"]; !ok {
		t.Errorf("control: PostgREST's headers carry the request headers, got %v", viaREST.Headers)
	}
}

func postViaPostgREST(t *testing.T, l *live, base string, claims jwt.MapClaims) seen {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(jwtSecret))
	if err != nil {
		t.Fatal(err)
	}
	var lastErr string
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest(http.MethodPost, strings.TrimRight(base, "/")+"/parity", bytes.NewReader([]byte(`{"label":"rest"}`)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "return=minimal")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				// PostgREST reads role settings with its schema cache, so wait until it has the new one.
				if got := l.seen("rest"); got.Flag == "5MB" {
					return got
				}
				lastErr = "PostgREST has not loaded the role setting yet"
			}
			lastErr = resp.Status + " " + string(body)
		} else {
			lastErr = err.Error()
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("PostgREST never accepted the write: %s", lastErr)
	return seen{}
}

func writeViaBegin(t *testing.T, l *live, claims jwt.MapClaims) seen {
	t.Helper()
	ex := l.executor(l.pool(1), func(c *Config) { c.ExtraSearchPath = []string{"public"} })
	id := Identity{Claims: claims, ClientID: "client-1", RequestID: "req-1", Schema: paritySchema}
	tx, err := ex.Begin(context.Background(), id, BeginOptions{Method: "POST", Path: "/parity"})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	if _, err := tx.Pgx().Exec(context.Background(), `insert into parity (label) values ('tx')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	return l.seen("tx")
}

func (l *live) seen(label string) seen {
	l.t.Helper()
	var raw []byte
	if err := l.admin.QueryRow(context.Background(), `select seen from `+paritySchema+`.parity where label = $1 order by id desc limit 1`, label).Scan(&raw); err != nil {
		l.t.Fatal(err)
	}
	var out seen
	if err := json.Unmarshal(raw, &out); err != nil {
		l.t.Fatal(err)
	}
	return out
}
