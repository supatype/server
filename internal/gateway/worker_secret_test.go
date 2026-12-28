package gateway

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/workerauth"
)

const testWorkerSecret = "the-project-worker-secret"

// secretWorker records the signature header each request reached it with, by path.
func secretWorker(t *testing.T) (string, func(string) []string) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string][]string{}
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Values(workerauth.Header)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	t.Cleanup(worker.Close)
	return worker.URL, func(path string) []string {
		mu.Lock()
		defer mu.Unlock()
		values, hit := seen[path]
		if !hit {
			t.Fatalf("the worker was not called at %s; it was called at %v", path, seen)
		}
		return values
	}
}

// signedFor is the header this server would send with a GET of url.
func signedFor(t *testing.T, url string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerauth.Sign(req, testWorkerSecret)
	return req.Header.Get(workerauth.Header)
}

func publicFunctions(workerURL string) http.Handler {
	cfg := &config.Config{FunctionsWorkerURL: workerURL, WorkerSecret: testWorkerSecret}
	return functionsInvocationProxy(cfg, func(*http.Request) *proxy.RouteManifest { return nil }, false)
}

// A public call is the caller's: it goes on without the header, whatever they put in it.
func TestPublicFunctionCallCarriesNoWorkerSecret(t *testing.T) {
	workerURL, secretAt := secretWorker(t)
	for _, sent := range []string{"", "a-guess", signedFor(t, workerURL+"/hello")} {
		req := httptest.NewRequest(http.MethodPost, "/hello", nil)
		if sent != "" {
			req.Header.Set(workerauth.Header, sent)
		}
		rec := httptest.NewRecorder()
		publicFunctions(workerURL).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if got := secretAt("/hello"); len(got) != 0 {
			t.Errorf("caller sent %q, the worker was given %v", sent, got)
		}
	}
}

// An upgrade is spliced to the worker rather than proxied, and loses the header the same way.
func TestUpgradeCarriesNoWorkerSecret(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	got := make(chan []string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if req, err := http.ReadRequest(bufio.NewReader(conn)); err == nil {
			got <- req.Header.Values(workerauth.Header)
		}
	}()
	gateway := httptest.NewServer(publicFunctions((&url.URL{Scheme: "http", Host: listener.Addr().String()}).String()))
	t.Cleanup(gateway.Close)
	req, _ := http.NewRequest(http.MethodGet, gateway.URL+"/socket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set(workerauth.Header, "a-guess")
	if res, err := (&http.Client{Timeout: 2 * time.Second}).Do(req); err == nil {
		_ = res.Body.Close()
	}
	select {
	case values := <-got:
		if len(values) != 0 {
			t.Errorf("the upgrade reached the worker with %v", values)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the upgrade never reached the worker")
	}
}

// The function list and the log tail are this server's own calls, and are signed.
func TestFunctionListAndLogTailAreSigned(t *testing.T) {
	workerURL, secretAt := secretWorker(t)
	d := adminDeps(&config.Config{WorkerSecret: testWorkerSecret}, &proxy.RouteManifest{FunctionsWorkerURL: workerURL})

	for path, upstream := range map[string]string{"/list": "/functions/v1/_functions", "/logs/tail": "/functions/v1/_logs"} {
		rec := adminGet(t, d, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body %s", path, rec.Code, rec.Body.String())
		}
		if got := strings.Join(secretAt(upstream), ","); !strings.HasPrefix(got, "v1.") || strings.Contains(got, testWorkerSecret) {
			t.Errorf("%s: the worker was given %q", upstream, got)
		}
	}
}

// A queue handler is probed on the worker's own route, which answers only a signed call. The call to
// the function itself reaches the project's code, so it carries nothing.
func TestQueueProbeIsSignedAndTheHandlerCallIsNot(t *testing.T) {
	workerURL, secretAt := secretWorker(t)
	cfg := &config.Config{FunctionsWorkerURL: workerURL, WorkerSecret: testWorkerSecret}
	invoker := scheduleInvoker(cfg, func() *proxy.RouteManifest { return nil }, false)

	_ = invoker.Probe(t.Context(), "send-email") // This worker lists no functions, so the answer is an error.
	probe := functionInvokeURL(mustURL(t, workerURL), "_functions")
	if sent := secretAt(mustURL(t, probe).Path); len(sent) != 1 || !strings.HasPrefix(sent[0], "v1.") {
		t.Errorf("the probe carried %q, want one signature", sent)
	}

	_, _ = invoker.InvokeBatch(t.Context(), schedules.BatchCall{
		Job: "queue:email", Function: "send-email", Timeout: time.Second,
	})
	call := functionInvokeURL(mustURL(t, workerURL), "send-email")
	if sent := secretAt(mustURL(t, call).Path); len(sent) != 0 {
		t.Errorf("the handler call carried %q, want nothing", sent)
	}
}
