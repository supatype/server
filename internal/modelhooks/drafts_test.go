package modelhooks

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

func draftsAgainst(t *testing.T, status int, body string) (*PostgRESTDrafts, func() *http.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen *http.Request
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Clone(r.Context())
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(rest.Close)
	loader := NewPostgRESTDrafts(
		func(*http.Request) string { return rest.URL + "/" },
		func(*http.Request) string { return "app" },
		nil,
	)
	return loader, func() *http.Request { mu.Lock(); defer mu.Unlock(); return seen }
}

func callerRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/rpc/publish", nil)
	req.Header.Set("Authorization", "Bearer caller-token")
	return req
}

func TestDraftsReadsTheNewestSnapshotAsTheCaller(t *testing.T) {
	loader, seen := draftsAgainst(t, 200, `[{"data":{"title":"Draft"}}]`)

	data, err := loader.Load(callerRequest(), "posts", RecordRef{ID: "p1"}, nil)

	if err != nil || string(data) != `{"title":"Draft"}` {
		t.Fatalf("got %s, %v", data, err)
	}
	got := seen()
	if got.URL.Path != "/posts_versions" {
		t.Fatalf("path = %q", got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("record_id") != "eq.p1" || q.Get("order") != "version.desc" || q.Get("limit") != "1" || q.Get("select") != "data" {
		t.Fatalf("query = %v", q)
	}
	if q.Has("version") {
		t.Fatal("asked for a specific version when none was named")
	}
	if got.Header.Get("Authorization") != "Bearer caller-token" || got.Header.Get("Accept-Profile") != "app" {
		t.Fatalf("headers = %v", got.Header)
	}
}

func TestDraftsReadsTheNamedVersion(t *testing.T) {
	loader, seen := draftsAgainst(t, 200, `[{"data":{"title":"v2"}}]`)
	v := 2

	if _, err := loader.Load(callerRequest(), "posts", RecordRef{ID: "p1"}, &v); err != nil {
		t.Fatal(err)
	}
	if got := seen().URL.Query().Get("version"); got != "eq.2" {
		t.Fatalf("version filter = %q", got)
	}
}

func TestDraftsEscapesWhatTheCallerTyped(t *testing.T) {
	loader, seen := draftsAgainst(t, 200, `[]`)

	_, _ = loader.Load(callerRequest(), "posts", RecordRef{ID: `a&select=*,b"`}, nil)

	q, err := url.ParseQuery(seen().URL.RawQuery)
	if err != nil || q.Get("record_id") != `eq.a&select=*,b"` || q.Get("select") != "data" {
		t.Fatalf("query = %v, err = %v", q, err)
	}
}

func TestDraftsNoRowsMeansNoDraft(t *testing.T) {
	loader, _ := draftsAgainst(t, 200, `[]`)

	if _, err := loader.Load(callerRequest(), "posts", RecordRef{ID: "p1"}, nil); !errors.Is(err, ErrNoDraft) {
		t.Fatalf("err = %v, want ErrNoDraft", err)
	}
}

func TestDraftsAFailedReadIsNotNoDraft(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
	}{{"server error", `{"message":"boom"}`, 500}, {"not json", `<html>`, 200}} {
		t.Run(c.name, func(t *testing.T) {
			loader, _ := draftsAgainst(t, c.status, c.body)
			_, err := loader.Load(callerRequest(), "posts", RecordRef{ID: "p1"}, nil)
			if err == nil || errors.Is(err, ErrNoDraft) {
				t.Fatalf("err = %v, want a read failure that is not ErrNoDraft", err)
			}
		})
	}
}
