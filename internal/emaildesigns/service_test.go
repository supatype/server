package emaildesigns

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

type live struct {
	held atomic.Pointer[proxy.RouteManifest]
}

func (l *live) declare(names ...string) { l.held.Store(declaring(names...)) }

func running(t *testing.T, dsn string, manifest *live) *Service {
	t.Helper()
	svc := New(Deps{Manifest: manifest.held.Load, DSN: dsn, Tick: 5 * time.Millisecond, Retry: 20 * time.Millisecond})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		svc.Close()
	})
	return svc
}

func call(svc *Service, method, target, body string, headers ...string) (int, string) {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func listStatus(svc *Service) int {
	code, _ := call(svc, http.MethodGet, "/designs", "")
	return code
}

func TestItIsOffUntilEmailsAreDeclaredAndOpensWhileRunning(t *testing.T) {
	dsn := emailDB(t)
	manifest := &live{}
	manifest.declare()
	svc := running(t, dsn, manifest)
	time.Sleep(50 * time.Millisecond)
	code, body := call(svc, http.MethodGet, "/designs", "")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "declares no emails") {
		t.Fatalf("with no emails: %d %s", code, body)
	}
	if svc.opened() != nil {
		t.Fatal("the store was opened with no emails declared")
	}
	if _, err := svc.Live(ctx, "confirmed"); !errors.Is(err, ErrOff) {
		t.Fatalf("Live while off = %v", err)
	}
	manifest.declare("confirmed")
	eventually(t, "the store to open", func() bool { return listStatus(svc) == http.StatusOK })
	if _, err := svc.Live(ctx, "confirmed"); !errors.Is(err, ErrNotPublished) {
		t.Fatalf("Live while on = %v", err)
	}
	manifest.declare()
	if code := listStatus(svc); code != http.StatusServiceUnavailable {
		t.Fatalf("after removing emails: %d", code)
	}
}

func TestItRetriesWhileTheSchemaIsMissing(t *testing.T) {
	dsn := scratchDB(t)
	manifest := &live{}
	manifest.declare("confirmed")
	svc := running(t, dsn, manifest)
	eventually(t, "the missing schema to be named", func() bool {
		code, body := call(svc, http.MethodGet, "/designs", "")
		return code == http.StatusServiceUnavailable && strings.Contains(body, "not in the database yet")
	})
	execOn(t, dsn, "create schema email")
	eventually(t, "the store to open", func() bool { return listStatus(svc) == http.StatusOK })
}

func TestWithoutADatabaseItSaysSo(t *testing.T) {
	manifest := &live{}
	manifest.declare("confirmed")
	svc := running(t, "", manifest)
	eventually(t, "the reason", func() bool {
		code, body := call(svc, http.MethodGet, "/designs", "")
		return code == http.StatusServiceUnavailable && strings.Contains(body, "no database connection")
	})
}

const testActor = "22222222-2222-4222-8222-222222222222"

// expecter calls the API as actor and checks the status and parts of the answer.
func expecter(t *testing.T, svc *Service) func(method, target, body string, status int, contains ...string) {
	return func(method, target, body string, status int, contains ...string) {
		t.Helper()
		code, got := call(svc, method, target, body, studioauth.StudioActorHeader, testActor)
		if code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, target, code, got, status)
		}
		for _, want := range contains {
			if !strings.Contains(got, want) {
				t.Fatalf("%s %s = %s, want %s", method, target, got, want)
			}
		}
		t.Logf("%s %s -> %d %s", method, target, code, strings.TrimSpace(got))
	}
}

func TestTheAPI(t *testing.T) {
	manifest := &live{}
	manifest.declare("confirmed", "reminder")
	svc := running(t, emailDB(t), manifest)
	eventually(t, "the store", func() bool { return listStatus(svc) == http.StatusOK })
	expect := expecter(t, svc)
	checksSaving(expect)
	checksPublishing(expect)
	checksHistory(expect)

	manifest.declare("reminder")
	expect("GET", "/designs", "", 200, `"name":"confirmed","declared":false,"model":"","table":"","events":[],"details":[],"draftVersion":2,"liveVersion":1`)
	expect("GET", "/designs/confirmed", "", 200, `"declared":false`)
	expect("POST", "/designs/confirmed/publish", "", 422)
}

type expectFunc = func(method, target, body string, status int, contains ...string)

func checksSaving(expect expectFunc) {
	saveBody := `{"baseVersion":0,"design":` + string(design("one")) + `}`

	expect("GET", "/designs", "", 200, `"name":"confirmed","declared":true,"model":"Booking","table":"bookings","events":["create"],"details":["date","name"],"draftVersion":0,"liveVersion":null`)
	expect("GET", "/designs/confirmed", "", 200, `"draft":null,"live":null`)
	expect("GET", "/designs/nobody", "", 404, `"error"`)
	expect("PUT", "/designs/confirmed/draft", saveBody, 200, `"version":1`, `"createdBy":"`+testActor+`"`)
	expect("PUT", "/designs/confirmed/draft", saveBody, 409, `"latestVersion":1`)
	expect("PUT", "/designs/nobody/draft", saveBody, 422, "declares no email")
	expect("PUT", "/designs/confirmed/draft", `{"baseVersion":1,"design":{"subject":1}}`, 422, "invalid design")
	expect("PUT", "/designs/confirmed/draft", `{"design":`+string(design("x"))+`}`, 400, "bad request: baseVersion")
	expect("PUT", "/designs/confirmed/draft", `{"baseVersion":1}`, 422, "invalid design: it is missing")
	expect("PUT", "/designs/confirmed/draft", `{"baseVersion":1,"nope":1}`, 400, "nope")
	expect("PUT", "/designs/confirmed/draft", `{`, 400)
	expect("PUT", "/designs/confirmed/draft", saveBody+`{}`, 400)
	expect("PUT", "/designs/confirmed/draft", `{"baseVersion":1,"design":"`+strings.Repeat("a", maxBodyBytes)+`"}`, 413)
}

func checksPublishing(expect expectFunc) {
	expect("POST", "/designs/confirmed/publish", "", 200, `"live":{"version":1`, `"publishedBy":"`+testActor+`"`)
	expect("POST", "/designs/confirmed/publish", `{"version":1}`, 200, `"version":1`)
	expect("POST", "/designs/confirmed/publish", `{"version":7}`, 404)
	expect("POST", "/designs/confirmed/publish", `{"versions":1}`, 400)
	expect("POST", "/designs/confirmed/publish", `{"version":0}`, 400)
	expect("POST", "/designs/reminder/publish", "", 404)
}

func checksHistory(expect expectFunc) {
	expect("POST", "/designs/confirmed/versions/1/restore", "", 200, `"version":2`, `"restoredFrom":1`)
	expect("POST", "/designs/confirmed/versions/x/restore", "", 404)
	expect("POST", "/designs/confirmed/versions/1/restore", `{"a":1}`, 400)
	expect("GET", "/designs/confirmed/versions", "", 200, `"versions":[{"version":2`)
	expect("GET", "/designs/confirmed/versions?limit=1&before=2", "", 200, `"versions":[{"version":1`)
	expect("GET", "/designs/confirmed/versions/1", "", 200, `"design":`, `"live":true`)
	expect("GET", "/designs/confirmed/versions/9", "", 404)
	expect("GET", "/designs/reminder/versions", "", 200, `"versions":[]`)
	expect("GET", "/designs/nobody/versions", "", 404)
	expect("GET", "/designs/confirmed", "", 200, `"unpublished":true`)
	expect("GET", "/designs", "", 200)
}

func TestACreatorThatIsNotAUserIDIsNotRecorded(t *testing.T) {
	manifest := &live{}
	manifest.declare("confirmed")
	svc := running(t, emailDB(t), manifest)
	eventually(t, "the store", func() bool { return listStatus(svc) == http.StatusOK })
	code, body := call(svc, "PUT", "/designs/confirmed/draft",
		`{"baseVersion":0,"design":`+string(design("one"))+`}`, studioauth.StudioActorHeader, "<script>")
	var out struct{ Version Version }
	if err := json.Unmarshal([]byte(body), &out); code != 200 || err != nil || out.Version.CreatedBy != nil {
		t.Fatalf("%d %s %v", code, body, err)
	}
}

// The send queue finishes what is in it after the last email is taken out of the schema.
func TestTheQueuesDatabaseStaysOpenWhenNoEmailIsDeclaredAnyMore(t *testing.T) {
	manifest := &live{}
	svc := running(t, emailDB(t), manifest)
	if _, err := svc.Pool(); !errors.Is(err, ErrOff) {
		t.Fatalf("before any email is declared: err = %v, want ErrOff", err)
	}
	manifest.declare("confirmed")
	eventually(t, "the database to open", func() bool { pool, err := svc.Pool(); return err == nil && pool != nil })
	manifest.declare()
	if _, err := svc.List(context.Background()); !errors.Is(err, ErrOff) {
		t.Errorf("designs with no email declared: err = %v, want ErrOff", err)
	}
	if _, err := svc.Pool(); err != nil {
		t.Errorf("the queue lost its database: %v", err)
	}
}

func TestAServiceThatHasNotStartedSaysSo(t *testing.T) {
	_, err := New(Deps{DSN: "postgres://localhost:1/none"}).Pool()
	if !errors.Is(err, ErrOff) || !errors.Is(err, ErrStarting) {
		t.Errorf("err = %v, want both ErrOff and ErrStarting", err)
	}
	if _, err := New(Deps{}).Pool(); !errors.Is(err, ErrOff) || errors.Is(err, ErrStarting) {
		t.Errorf("with no database: err = %v, want ErrOff alone, since waiting will not help", err)
	}
}
