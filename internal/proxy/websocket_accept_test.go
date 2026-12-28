package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// keepAliveBackend is an ordinary HTTP server that never upgrades: it answers every request with
// answer and keeps the connection open, recording what it was asked.
type keepAliveBackend struct {
	target *url.URL
	mu     sync.Mutex
	seen   []string
	header http.Header
}

func newKeepAliveBackend(t *testing.T, answer http.HandlerFunc) *keepAliveBackend {
	t.Helper()
	b := &keepAliveBackend{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen = append(b.seen, r.Method+" "+r.URL.Path)
		b.header = r.Header.Clone()
		b.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b.target = target
	return b
}

func (b *keepAliveBackend) requests() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.seen...)
}

const upgradeHead = "GET /first HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"

// talk sends raw to a proxy in front of target and returns everything it answers until it hangs up
// or a moment has passed.
func talk(t *testing.T, target *url.URL, raw string) string {
	t.Helper()
	proxySrv := httptest.NewServer(WebSocketProxy(target, New(target, ProxyOpts{})))
	t.Cleanup(proxySrv.Close)
	conn, err := net.DialTimeout("tcp", proxySrv.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	got, _ := io.ReadAll(conn)
	return string(got)
}

// Until the backend answers 101 there is no tunnel: what the client sent after the upgrade request
// stays here, and the refusal is the last thing said on the connection.
func TestWebSocketProxy_OpensTheTunnelOnlyAfterTheBackendAccepts(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusUpgradeRequired} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			b := newKeepAliveBackend(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "no upgrade")
			})
			got := talk(t, b.target, upgradeHead+"GET /second HTTP/1.1\r\nHost: x\r\n\r\n")
			if seen := b.requests(); len(seen) != 1 || seen[0] != "GET /first" {
				t.Errorf("backend was sent %v, want the upgrade request alone", seen)
			}
			if !strings.Contains(got, "no upgrade") || strings.Count(got, "HTTP/1.1 ") != 1 || !strings.Contains(got, "Connection: close") {
				t.Errorf("client read %q, want the one refusal and the connection closed", got)
			}
		})
	}
}

// A body in pieces with no length is relayed whole.
func TestWebSocketProxy_RelaysAStreamedRefusal(t *testing.T) {
	b := newKeepAliveBackend(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "one,")
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "two")
	})
	got := talk(t, b.target, upgradeHead)
	if !strings.Contains(got, "one,") || !strings.Contains(got, "two") {
		t.Errorf("client read %q, want both pieces", got)
	}
}

// A handshake has no body, so a request that carries one is not an upgrade this proxy makes.
func TestWebSocketProxy_RefusesAnUpgradeWithABody(t *testing.T) {
	b := newKeepAliveBackend(t, func(http.ResponseWriter, *http.Request) {})
	for _, framing := range []string{"Content-Length: 2\r\n\r\nhi", "Transfer-Encoding: chunked\r\n\r\n0\r\n\r\n"} {
		got := talk(t, b.target, strings.TrimSuffix(upgradeHead, "\r\n")+framing)
		if !strings.HasPrefix(got, "HTTP/1.1 400") {
			t.Errorf("client read %q, want 400", got)
		}
	}
	if seen := b.requests(); len(seen) != 0 {
		t.Errorf("backend was sent %v", seen)
	}
}

// The only protocol a client may switch to is websocket. Anything else is forwarded as a plain request.
func TestProxy_ForwardsNoOtherUpgrade(t *testing.T) {
	b := newKeepAliveBackend(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "plain") })
	for _, value := range []string{"h2c", "websocket, h2c", "TLS/1.2"} {
		got := talk(t, b.target, "GET /first HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, close\r\nUpgrade: "+value+"\r\n\r\n")
		b.mu.Lock()
		upgrade, connection := b.header.Get("Upgrade"), b.header.Get("Connection")
		b.mu.Unlock()
		if upgrade != "" || strings.Contains(strings.ToLower(connection), "upgrade") || !strings.Contains(got, "plain") {
			t.Errorf("%q: backend got Upgrade %q, Connection %q, client %q", value, upgrade, connection, got)
		}
	}
}

// scriptedBackend answers one connection by writing reply, then echoes if echo is set.
func scriptedBackend(t *testing.T, reply string, echo bool) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		_, _ = io.WriteString(conn, reply)
		if echo {
			_, _ = io.Copy(conn, br)
		}
	}()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

const switching = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"

// Informational answers come before the 101 and do not open the tunnel by themselves.
func TestWebSocketProxy_WaitsThroughInformationalAnswers(t *testing.T) {
	target := scriptedBackend(t, "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\n"+switching, true)
	got := talk(t, target, upgradeHead+"ping")
	if !strings.Contains(got, "101 Switching Protocols") || !strings.HasSuffix(got, "ping") {
		t.Errorf("client read %q, want the 101 and then the echo", got)
	}
}

func TestWebSocketProxy_AnswersBadGatewayForAnAnswerItCannotUse(t *testing.T) {
	cases := map[string]string{
		"closed before the head":   "",
		"half a head":              "HTTP/1.1 101 Switch",
		"101 for another protocol": "HTTP/1.1 101 Switching Protocols\r\nUpgrade: h2c\r\nConnection: Upgrade\r\n\r\n",
		"a head over the limit":    "HTTP/1.1 101 Switching Protocols\r\nX-Big: " + strings.Repeat("a", 2*maxUpgradeHead) + "\r\n\r\n",
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			got := talk(t, scriptedBackend(t, reply, false), upgradeHead+"ping")
			if !strings.HasPrefix(got, "HTTP/1.1 502") {
				t.Errorf("client read %.80q, want 502", got)
			}
		})
	}
}

func TestWebSocketProxy_GivesUpOnABackendThatNeverAnswers(t *testing.T) {
	previous := upgradeHeadTimeout
	t.Cleanup(func() { upgradeHeadTimeout = previous })
	upgradeHeadTimeout = 100 * time.Millisecond
	b := newKeepAliveBackend(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	if got := talk(t, b.target, upgradeHead); !strings.HasPrefix(got, "HTTP/1.1 502") {
		t.Errorf("client read %q, want 502", got)
	}
}
