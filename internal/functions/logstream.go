package functions

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/utilities"
	"github.com/supatype/server/internal/workerauth"
)

// A live tail of function logs, relayed from the worker that produces them.
//
// # Why a relay and not a store
//
// `FunctionLogs` on the local Deno manager answers `GET /{name}/logs`, and it only exists when this
// server supervises Deno itself. In Compose and on cloud the functions run in a separate worker
// container, so that source is nil and the route returns nothing: the read API was there and
// nothing wrote to it. That was the whole of the F13 gap.
//
// The worker now writes one JSON object per line and offers its own tail, so this relays that
// stream to whoever is authorised to read it. Nothing is stored here. Cloud already retains logs in
// Loki with per-tier retention; self-host keeps a live tail and adds no service and no table.
//
// # Why it goes through the server at all
//
// The worker is reachable only inside the compose network, and gives its tail only to a request signed
// with its secret. A function logs whatever its author decided to log, which can include anything the
// function touched, so the tail is at least as sensitive as the project's data. Relaying it through the admin router means it
// inherits `RequireServiceRoleMiddleware` rather than needing an authentication story of its own.
type logStream struct {
	workerURL string
	// secret signs the call: the worker gives its tail to nobody else (workerauth).
	secret string
	client *http.Client
}

// newLogStream returns nil when this deployment has no external worker to tail, which is what makes
// the route absent rather than empty in that case.
func newLogStream(workerURL, secret string) *logStream {
	trimmed := strings.TrimRight(strings.TrimSpace(workerURL), "/")
	if trimmed == "" {
		return nil
	}
	return &logStream{workerURL: trimmed, secret: secret, client: tailClient}
}

// WorkerResolver names the worker that produces `function`'s logs, per request: its base URL, or
// empty when no worker runs it (functions in-process). The gateway supplies the routing the
// invocation proxy uses, so the tail follows a call to the worker that served it. `function` is
// empty when the caller named none, which resolves to the project's own worker.
type WorkerResolver func(r *http.Request, function string) string

// staticWorker is a resolver that answers workerURL for every function: one worker for all.
func staticWorker(workerURL string) WorkerResolver {
	return func(*http.Request, string) string { return workerURL }
}

// tailClient has no timeout, because the request is a stream that stays open for as long as the reader
// wants it; a timeout would cut the tail off mid-flight.
var tailClient = workerauth.Client()

// tailFunctionLogs relays the event stream of the worker resolve names for the request, for as long
// as the client stays connected. The function comes from the `function` query parameter.
func tailFunctionLogs(resolve WorkerResolver, secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var stream *logStream
		if resolve != nil {
			stream = newLogStream(resolve(r, strings.TrimSpace(r.URL.Query().Get("function"))), secret)
		}
		if stream == nil {
			// Not an error: a deployment running functions in-process has no worker to tail, and the
			// caller should be told that plainly rather than getting an empty stream that never ends.
			utilities.WriteJSON(w, http.StatusNotImplemented, map[string]string{
				"error": "this deployment runs functions in-process, so there is no worker log stream",
			})
			return
		}

		if !canFlush(w) {
			utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "this server cannot stream"})
			return
		}

		upstream, err := stream.open(r.Context())
		if err != nil {
			logrus.WithError(err).Warn("functions: could not open the worker log stream")
			utilities.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "could not reach the functions worker"})
			return
		}
		defer func() { _ = upstream.Close() }()

		relay(r.Context(), upstream, w, startEventStream(w), keepAliveInterval)
	}
}

// startEventStream sends the status and the headers of an event stream, flushed so the client
// sees the stream open at once, and returns the flusher the relay keeps using.
func startEventStream(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Kong and any other proxy in front of this must not buffer a stream whose whole purpose is
	// to arrive as it happens.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher := controllerFlusher{http.NewResponseController(w)}
	flusher.Flush()
	return flusher
}

// How often an idle tail emits a comment. A parameter on relay rather than a literal inside it so a
// test can drive that branch without waiting twenty seconds for it.
const keepAliveInterval = 20 * time.Second

func (s *logStream) open(ctx context.Context) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.workerURL+"/functions/v1/_logs", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	workerauth.Sign(req, s.secret)

	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, errors.New("worker answered " + res.Status)
	}
	return res.Body, nil
}

// relay copies lines through, flushing each one, and sends a comment periodically so an idle tail
// is not mistaken for a dead connection by anything between here and the reader.
func relay(ctx context.Context, upstream io.Reader, w io.Writer, flusher http.Flusher, keepAliveEvery time.Duration) {
	lines := make(chan string)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(upstream)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	keepAlive := time.NewTicker(keepAliveEvery)
	defer keepAlive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case line, open := <-lines:
			if !open {
				return
			}
			if _, err := io.WriteString(w, line); err != nil {
				return
			}
			flusher.Flush()
		case <-keepAlive.C:
			// A comment line: valid SSE, ignored by every client, and enough to keep an idle
			// connection from being reaped.
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// canFlush reports whether w, or a writer it wraps, can flush. A middleware's wrapper reaches
// the writer underneath through Unwrap, as http.ResponseController does; asking the wrapper
// alone refused every tail behind the gateway's CORS layer.
func canFlush(w http.ResponseWriter) bool {
	for {
		if _, ok := w.(http.Flusher); ok {
			return true
		}
		inner, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = inner.Unwrap()
	}
}

// controllerFlusher flushes through http.ResponseController, so a wrapped writer flushes the
// connection underneath.
type controllerFlusher struct{ rc *http.ResponseController }

func (f controllerFlusher) Flush() { _ = f.rc.Flush() }
