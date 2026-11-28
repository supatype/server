package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPUpstreamSendsTheRequestAsTheCaller(t *testing.T) {
	var got struct {
		method, uri, body string
		header            http.Header
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.uri, got.body, got.header = r.Method, r.RequestURI, string(b), r.Header.Clone()
		w.Header().Set("Content-Range", "0-0/1")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	up := HTTPUpstream{}
	resp, err := up.Do(context.Background(), UpstreamRequest{
		Gateway: srv.URL + "/", Token: "tok-1", ActingMode: "studio", Method: http.MethodPost,
		Path: "/studio/proxy/rest/v1/posts?select=a%2Cb&limit=5", Body: []byte(`{"a":1}`),
		Header: http.Header{"Prefer": {"return=representation"}, "Content-Profile": {"supatype"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusCreated || string(resp.Body) != `{"ok":true}` || resp.Header.Get("Content-Range") != "0-0/1" {
		t.Fatalf("resp = %+v", resp)
	}
	if got.method != "POST" || got.uri != "/studio/proxy/rest/v1/posts?select=a%2Cb&limit=5" || got.body != `{"a":1}` {
		t.Fatalf("server saw %s %s %q", got.method, got.uri, got.body)
	}
	want := map[string]string{
		"Authorization": "Bearer tok-1", "X-Supatype-Acting-Mode": "studio",
		"Prefer": "return=representation", "Content-Profile": "supatype", "Content-Type": "application/json",
	}
	for k, v := range want {
		if got.header.Get(k) != v {
			t.Errorf("header %s = %q, want %q", k, got.header.Get(k), v)
		}
	}
}

func TestHTTPUpstreamOmitsActingModeWhenNone(t *testing.T) {
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { header = r.Header.Clone() }))
	defer srv.Close()
	_, err := HTTPUpstream{}.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Token: "t", Method: http.MethodGet, Path: "/x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := header["X-Supatype-Acting-Mode"]; has {
		t.Fatal("no acting mode was asked for, so none may be sent")
	}
	if header.Get("Content-Type") != "" {
		t.Fatalf("a request with no body has Content-Type %q", header.Get("Content-Type"))
	}
}

func TestHTTPUpstreamCapsTheResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	defer srv.Close()
	up := HTTPUpstream{MaxBody: 50}
	if _, err := up.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Method: http.MethodGet, Path: "/"}); err == nil {
		t.Fatal("a response over the cap must be an error")
	}
	up.MaxBody = 100
	if _, err := up.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Method: http.MethodGet, Path: "/"}); err != nil {
		t.Fatalf("a response exactly at the cap is fine: %v", err)
	}
}

func TestHTTPUpstreamTimesOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	up := HTTPUpstream{Timeout: 50 * time.Millisecond}
	if _, err := up.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Method: http.MethodGet, Path: "/"}); err == nil {
		t.Fatal("a gateway that never answers must time out")
	}
}

func TestHTTPUpstreamErrorNeverNamesTheToken(t *testing.T) {
	up := HTTPUpstream{}
	_, err := up.Do(context.Background(), UpstreamRequest{Gateway: "http://127.0.0.1:1", Token: "secret-token-value", Method: http.MethodGet, Path: "/x"})
	if err == nil || strings.Contains(err.Error(), "secret-token-value") {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPUpstreamForwardsTheTenantHeadersAndKeepsThemOnTop(t *testing.T) {
	var header http.Header
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		header, host = r.Header.Clone(), r.Host
	}))
	defer srv.Close()
	_, err := HTTPUpstream{}.Do(context.Background(), UpstreamRequest{
		Gateway: srv.URL, TenantHeaders: kongHeaders(testTenant), Token: "t", ActingMode: "studio",
		Method: http.MethodGet, Path: "/x",
		Header: http.Header{
			"X-Supatype-Tenant": {"proj2"}, "X-Supatype-Tenant-Sig": {"forged"},
			"Authorization": {"Bearer other"}, "X-Supatype-Acting-Mode": {"elevated"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"X-Supatype-Tenant": "proj1", "X-Supatype-Tenant-Sig": kongSig(testTenant), "X-Supatype-Project": "proj1",
		"Authorization": "Bearer t", "X-Supatype-Acting-Mode": "studio",
	}
	for k, v := range want {
		if got := header.Values(k); len(got) != 1 || got[0] != v {
			t.Errorf("header %s = %v, want only %q", k, got, v)
		}
	}
	if host != strings.TrimPrefix(srv.URL, "http://") {
		t.Errorf("host = %q, want the gateway's own", host)
	}
}

func TestHTTPUpstreamNeedsAGateway(t *testing.T) {
	if _, err := (HTTPUpstream{}).Do(context.Background(), UpstreamRequest{Method: http.MethodGet, Path: "/x"}); !errors.Is(err, errNoGateway) {
		t.Fatalf("err = %v, want errNoGateway", err)
	}
}
