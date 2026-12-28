package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// WebSocketProxy returns an http.Handler that proxies WebSocket connections
// to target. A "Connection: Upgrade" + "Upgrade: websocket" request is sent to
// target as one HTTP request, and the two connections are joined only if target
// answers 101. Any other answer is relayed as that request's response.
// Non-WebSocket requests are passed to fallback.
func WebSocketProxy(target *url.URL, fallback http.Handler) http.Handler {
	return webSocketProxy(target, "", fallback)
}

// webSocketProxy is WebSocketProxy sending upstreamHost as the upgrade's Host,
// or the target's own host when upstreamHost is empty.
func webSocketProxy(target *url.URL, upstreamHost string, fallback http.Handler) http.Handler {
	// Read once, here: a tunnel can outlive the request that opened it.
	drainTime := spliceDrainTime
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWebSocketUpgrade(r) {
			fallback.ServeHTTP(w, r)
			return
		}
		// A handshake has no body. One would be read as the tunnel's first bytes.
		if r.ContentLength != 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		upgradeProxy(target, upstreamHost).ServeHTTP(&upgradeWriter{ResponseWriter: w, end: cancel, drainTime: drainTime}, r.WithContext(ctx))
	})
}

// dialTimeout is how long reaching a WebSocket target may take, and as long
// again its TLS handshake, before the request is answered 502.
var dialTimeout = 10 * time.Second

// upgradeHeadTimeout is how long a target that was reached has to answer an
// upgrade request with its response head.
var upgradeHeadTimeout = 30 * time.Second

// maxUpgradeHead bounds the response head a target answers an upgrade with.
const maxUpgradeHead = 64 << 10

// upgradeProxy forwards one upgrade request to target. It is the ordinary
// reverse proxy, which joins the connections only on a 101 for the protocol
// asked for, on a connection of its own that is never used again.
func upgradeProxy(target *url.URL, upstreamHost string) http.Handler {
	httpTarget := *target
	httpTarget.Scheme = "http"
	if isTLSTarget(target) {
		httpTarget.Scheme = "https"
	}
	rp := newReverseProxy(&httpTarget, ProxyOpts{UpstreamHost: upstreamHost, ModifyResponse: closeUnlessSwitched})
	dialer := &net.Dialer{Timeout: dialTimeout}
	rp.Transport = &http.Transport{
		DialContext:            dialer.DialContext,
		TLSClientConfig:        upstreamTLSConfig(target.Hostname()),
		TLSHandshakeTimeout:    dialTimeout,
		ResponseHeaderTimeout:  upgradeHeadTimeout,
		MaxResponseHeaderBytes: maxUpgradeHead,
		DisableKeepAlives:      true,
	}
	return rp
}

// closeUnlessSwitched ends the client's connection after a refused upgrade: a
// client may already have written frames on it, which are not requests.
func closeUnlessSwitched(resp *http.Response) error {
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Header.Set("Connection", "close")
	}
	return nil
}

// isTLSTarget reports whether target is reached over TLS.
func isTLSTarget(target *url.URL) bool {
	return target.Scheme == "https" || target.Scheme == "wss"
}

// upstreamRoots is the certificate pool a TLS upstream is verified against;
// nil is the system's roots. The HTTP proxy reaches its upstreams through
// http.DefaultTransport, which this server never configures, so it verifies
// against the system's roots too.
var upstreamRoots *x509.CertPool

// upstreamTLSConfig is the TLS configuration for a WebSocket upstream named
// serverName. It offers only HTTP/1.1, because the upgrade is an HTTP/1.1
// request: offered h2, an upstream that speaks it would agree to it and then
// read the upgrade as a broken HTTP/2 preface. The config is built afresh
// rather than cloned from http.DefaultTransport, whose TLS settings the HTTP/2
// support rewrites, adding h2, on the transport's first request; reading them
// here would race that write.
func upstreamTLSConfig(serverName string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: serverName,
		RootCAs:    upstreamRoots,
		NextProtos: []string{"http/1.1"},
	}
}

// upgradeWriter is the client's side of an upgrade: its Hijack hands over a
// connection that still yields what the server had already read from it, and
// that ends the tunnel once one side has hung up.
type upgradeWriter struct {
	http.ResponseWriter
	// end cancels the request, which closes the target's side.
	end       context.CancelFunc
	drainTime time.Duration
}

// Unwrap lets http.ResponseController reach Flush on the writer underneath.
func (w *upgradeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack asks through http.ResponseController, which follows Unwrap down to the
// connection: middleware wraps the writer.
func (w *upgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	// A client may send its first frame with the upgrade request. Those bytes
	// are no longer on the socket. Peeking what is buffered cannot fail.
	early, _ := rw.Peek(rw.Reader.Buffered())
	tunnel := &tunnelConn{Conn: conn, early: bytes.NewReader(bytes.Clone(early)), end: w.end, drainTime: w.drainTime}
	return tunnel, rw, nil
}

// spliceDrainTime is how long the second direction of a tunnel may keep going
// once the first has ended.
var spliceDrainTime = 5 * time.Second

// tunnelConn is the client's connection once upgraded. When either side hangs
// up, the other direction gets drainTime to deliver what is in flight,
// so a peer that never answers the end cannot hold the pair open.
type tunnelConn struct {
	net.Conn
	early *bytes.Reader
	end   context.CancelFunc
	once  sync.Once

	drainTime time.Duration
}

func (c *tunnelConn) Read(p []byte) (int, error) {
	if c.early.Len() > 0 {
		return c.early.Read(p)
	}
	n, err := c.Conn.Read(p)
	if err != nil {
		c.drain()
	}
	return n, err
}

// CloseWrite is how the target's hang-up reaches the client.
func (c *tunnelConn) CloseWrite() error {
	c.drain()
	return closeWrite(c.Conn)
}

func (c *tunnelConn) drain() {
	c.once.Do(func() {
		time.AfterFunc(c.drainTime, func() {
			c.end()
			_ = c.Close()
		})
	})
}

// closeWrite ends the write side of conn, or the whole connection when it
// cannot be half-closed.
func closeWrite(conn net.Conn) error {
	if hc, ok := conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return conn.Close()
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}
