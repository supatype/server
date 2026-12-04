package gateway

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

// deadlineRig is a dev-mode gateway whose functions worker is handler, with the manifest limits
// given as the JSON the control plane writes.
func deadlineRig(t *testing.T, worker http.Handler, limitsJSON string) *rig {
	r, _ := deadlineRigWithManifest(t, worker, limitsJSON)
	return r
}

// deadlineRigWithManifest also returns the manifest the gateway reads, which a test may replace
// in place between requests.
func deadlineRigWithManifest(t *testing.T, worker http.Handler, limitsJSON string) (*rig, *proxy.RouteManifest) {
	t.Helper()
	srv := httptest.NewServer(worker)
	t.Cleanup(srv.Close)
	manifest, err := proxy.ParseRouteManifestJSON([]byte(`{"schema":"public","services":{"functions":{"enabled":true}}` + limitsJSON + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return newRigWith(t, "dev", manifest, nil, func(cfg *config.Config) { cfg.FunctionsWorkerURL = srv.URL }), manifest
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type %q, body %q", ct, rec.Body.String())
	}
	var b errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return b
}

func TestFunctionsProxyAnswers504WhenHeadersMissTheFirstByteDeadline(t *testing.T) {
	r := deadlineRig(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(time.Second)
	}), `,"limits":{"functions_first_byte_ms":100}`)

	start := time.Now()
	rec := r.do(http.MethodGet, "/functions/v1/slow", nil)
	elapsed := time.Since(start)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body %q)", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec).Code; got != "function_timeout" {
		t.Fatalf("code = %q, want function_timeout", got)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("answered after %v, want about 100ms", elapsed)
	}
}

func TestFunctionsProxyReadsTheDeadlineOnEveryRequest(t *testing.T) {
	r, manifest := deadlineRigWithManifest(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}), `,"limits":{"functions_first_byte_ms":100}`)
	if rec := r.do(http.MethodGet, "/functions/v1/slow", nil); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("with a 100ms deadline status = %d, want 504", rec.Code)
	}
	raised, err := proxy.ParseRouteManifestJSON([]byte(`{"schema":"public","services":{"functions":{"enabled":true}},"limits":{"functions_first_byte_ms":5000}}`))
	if err != nil {
		t.Fatal(err)
	}
	*manifest = *raised
	if rec := r.do(http.MethodGet, "/functions/v1/slow", nil); rec.Code != http.StatusOK {
		t.Fatalf("after raising the deadline status = %d, want 200", rec.Code)
	}
}

func TestFunctionsProxyWithoutLimitsKeepsToday(t *testing.T) {
	r := deadlineRig(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}), ``)
	rec := r.do(http.MethodGet, "/functions/v1/slow", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
}

func TestFunctionsProxyCutsAStreamThatRunsPastTheWholeCallDeadline(t *testing.T) {
	r := deadlineRig(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for i := 0; i < 50; i++ {
			if _, err := w.Write([]byte("data: tick\n\n")); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-req.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}), `,"limits":{"functions_timeout_ms":400,"functions_first_byte_ms":5000}`)
	front := httptest.NewServer(r.handler)
	defer front.Close()

	start := time.Now()
	resp, err := http.Get(front.URL + "/functions/v1/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers arrived in time)", resp.StatusCode)
	}
	buf := make([]byte, 4096)
	for {
		if _, err := resp.Body.Read(buf); err != nil {
			break
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stream ran %v, want it cut near 400ms", elapsed)
	}
}

func TestFunctionsProxyAnswersJSON502WhenTheWorkerResets(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(c).ReadString('\n')
			_ = c.(*net.TCPConn).SetLinger(0)
			_ = c.Close()
		}
	}()
	manifest, _ := proxy.ParseRouteManifestJSON([]byte(`{"schema":"public","services":{"functions":{"enabled":true}}}`))
	r := newRigWith(t, "dev", manifest, nil, func(cfg *config.Config) { cfg.FunctionsWorkerURL = "http://" + ln.Addr().String() })

	rec := r.do(http.MethodGet, "/functions/v1/boom", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if got := decodeError(t, rec).Code; got != "function_worker_unavailable" {
		t.Fatalf("code = %q, want function_worker_unavailable", got)
	}
}
