package deno

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const logRingSize = 1000 // max log lines retained in memory

// A watched worker asks for a new process with a line of its own on stdout: restartRequest, a space and
// the value this process was given in restartTokenEnv (the worker's restart-request.ts). It takes its
// secrets out of its environment as it starts, and a --watch reload evaluates it again in the same
// process, where they are gone and where nothing may be left for it to find them by, since function
// code could read that too. It cannot end the process by itself: Deno's watcher outlives Deno.exit.
//
// The value is new for each process and the worker withholds it from functions, so that neither what a
// function prints nor a log line quoting a caller's path is taken for a request.
const (
	restartRequest  = "supatype:restart-worker"
	restartTokenEnv = "SUPATYPE_WORKER_RESTART_TOKEN" // #nosec G101 -- a variable's name, not its value
)

// command builds the child process.
//
// A seam: the supervisor's behaviour (draining both streams into the ring
// buffer, restarting on a crash, stopping on cancellation) is worth testing,
// and requiring a Deno installation to test it would mean not testing it.
//
// #nosec G204 -- the path is validated by validateCommandPath before this is
// reached, and the arguments are fixed literals.
var command = func(ctx context.Context, path string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, path, args...)
}

// adopt ties a started worker to this server, a seam for the same reason as
// command: only Windows can refuse, and the server must carry on when it does.
var adopt = adoptWorker

// LogLine is a captured line from the Deno process stdout/stderr.
type LogLine struct {
	Timestamp time.Time
	Level     string // "info" or "error"
	Message   string
	// Function is the function whose invocation wrote the line, from the router's `function`
	// field, or empty when the line names none.
	Function string
}

// Manager supervises a Deno process that serves edge functions.
// It spawns `deno run [--watch] --allow-net --allow-env --allow-read {serveEntry}` where
// serveEntry is the generated router (uses `Deno.serve` internally, the same role as a
// dedicated `deno serve` file server, but `deno run` is required for our multi-route TS entry).
// Restarts on crash with exponential backoff (pacing.go).
// PORT must be communicated via environment; the child's PORT is overridden so it cannot
// inherit the main server's listen port by mistake.
type Manager struct {
	denoPath   string
	serveEntry string // absolute path to generated router .ts (or legacy path)
	port       int
	env        []string // extra env vars in "KEY=VALUE" form
	watch      bool     // when true, Deno is started with --watch (dev hot reload)
	denyRead   string   // paths Deno refuses to read (see DenyRead)

	mu      sync.Mutex
	cancel  context.CancelFunc
	stopped bool
	// loops counts the restart loops Start began that have not returned, so Stop can wait them out.
	loops sync.WaitGroup

	// Log ring buffer, capped at logRingSize entries.
	logMu  sync.RWMutex
	logBuf []LogLine

	// sink, when set, also receives every worker line (see LogTo). sinkMu keeps the two
	// drain goroutines from interleaving their writes.
	sinkMu sync.Mutex
	sink   io.Writer
}

// New creates a Manager. serveEntry is the script path passed to `deno run`
// (router generated under .supatype/functions-router.ts during `supatype dev`).
// port is the port Deno will listen on. env is appended after the allowlisted part of the OS
// env (allowlist.go), and PORT=port after both.
// When watch is true, `deno run --watch` reloads the worker when source files change.
func New(denoPath, serveEntry string, port int, env []string, watch bool) *Manager {
	return &Manager{
		denoPath:   denoPath,
		serveEntry: serveEntry,
		port:       port,
		env:        env,
		watch:      watch,
		logBuf:     make([]LogLine, 0, logRingSize),
	}
}

// DenyRead names paths the Deno process may not read, as the value of its --deny-read flag: a comma
// separated list. `supatype dev` passes the project's env files and credentials.
func (m *Manager) DenyRead(list string) {
	m.denyRead = list
}

// args is the command line of one Deno process.
func (m *Manager) args() []string {
	args := []string{"run"}
	if m.watch {
		args = append(args, "--watch")
	}
	args = append(args, "--allow-net", "--allow-env", "--allow-read")
	if m.denyRead != "" {
		args = append(args, "--deny-read="+m.denyRead)
	}
	return append(args, m.serveEntry)
}

// Start spawns the Deno process and begins the crash-restart loop.
// It returns immediately; the process runs in background goroutines.
// ctx cancellation (or Stop) shuts Deno down cleanly.
func (m *Manager) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)

	m.mu.Lock()
	m.cancel = cancel
	m.stopped = false
	m.mu.Unlock()

	m.loops.Add(1)
	go func() {
		defer m.loops.Done()
		m.runLoop(ctx)
	}()
}

// Stop signals the Deno process to terminate, stops the restart loop, and returns once the loop
// has. A loop still running after Stop returned could start one more child, or read state its
// caller has already moved on from.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.stopped = true
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()

	m.loops.Wait()
}

// RecentLogs returns up to n log lines captured since the given time, oldest first, keeping the
// newest when there are more. If since is zero, all buffered lines are candidates.
func (m *Manager) RecentLogs(since time.Time, n int) []LogLine {
	return m.recentLogs(since, n, func(LogLine) bool { return true })
}

// FunctionLogs is RecentLogs narrowed to the lines attributed to one function. A line that names
// no function (Deno's own output, the router starting up) is not that function's and is left out.
func (m *Manager) FunctionLogs(function string, since time.Time, n int) []LogLine {
	return m.recentLogs(since, n, func(l LogLine) bool { return l.Function == function })
}

// recentLogs is up to n of the newest lines since the given time that `keep` accepts, oldest
// first. Lines are filtered before they are counted, so n is n of the lines asked for.
func (m *Manager) recentLogs(since time.Time, n int, keep func(LogLine) bool) []LogLine {
	m.logMu.RLock()
	defer m.logMu.RUnlock()

	result := make([]LogLine, 0, min(max(n, 0), len(m.logBuf)))
	for i := len(m.logBuf) - 1; i >= 0 && len(result) < n; i-- {
		l := m.logBuf[i]
		if (since.IsZero() || l.Timestamp.After(since)) && keep(l) {
			result = append(result, l)
		}
	}
	slices.Reverse(result)
	return result
}

// structuredLine is one line as the functions router writes it.
//
// The router emits JSON so that cloud's Promtail pipeline can label each line by project, level and
// request. This server reads the same output when it supervises Deno itself, and a line taken
// verbatim would put the raw JSON in front of somebody in Studio.
type structuredLine struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Message   string `json:"message"`
	Function  string `json:"function"`
}

// parseLine turns a router line into a LogLine, falling back to the whole line as the message.
//
// The fallback is not a nicety: Deno itself writes to this stream (a compile error, a panic, a
// warning about a permission) and none of that is JSON. Dropping those would hide exactly the
// output somebody is looking for when a function will not start.
func parseLine(level, raw string) LogLine {
	whole := LogLine{Timestamp: time.Now().UTC(), Level: level, Message: raw}
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return whole
	}

	var parsed structuredLine
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed.Message == "" {
		return whole
	}

	line := LogLine{Timestamp: whole.Timestamp, Level: level, Message: parsed.Message, Function: parsed.Function}
	if t, err := time.Parse(time.RFC3339, parsed.Timestamp); err == nil {
		line.Timestamp = t.UTC()
	}
	// The router's own level is better than the stream it arrived on: it knows a warning from an
	// error, where stdout and stderr only know two.
	if parsed.Level != "" {
		line.Level = parsed.Level
	}
	return line
}

// LogTo makes the manager also write each worker line to w, as "[function] message", in
// addition to keeping it in the ring buffer. A line that names no function is prefixed "deno".
// Call it before Start.
func (m *Manager) LogTo(w io.Writer) {
	m.sinkMu.Lock()
	defer m.sinkMu.Unlock()
	m.sink = w
}

// echo writes a line to the sink, if there is one. A failed write is dropped: the line is
// already in the ring buffer, and logging must not stop the worker being supervised.
func (m *Manager) echo(line LogLine) {
	m.sinkMu.Lock()
	defer m.sinkMu.Unlock()
	if m.sink == nil {
		return
	}
	prefix := line.Function
	if prefix == "" {
		prefix = "deno"
	}
	_, _ = fmt.Fprintf(m.sink, "[%s] %s\n", prefix, line.Message)
}

func (m *Manager) appendLog(level, message string) {
	line := parseLine(level, message)

	m.logMu.Lock()
	defer m.logMu.Unlock()

	if len(m.logBuf) >= logRingSize {
		// Drop oldest entry.
		m.logBuf = m.logBuf[1:]
	}
	m.logBuf = append(m.logBuf, line)

	m.echo(line)
}

func (m *Manager) runLoop(ctx context.Context) {
	pace := newPacing()

	for {
		if ctx.Err() != nil {
			return
		}

		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()

		logrus.WithFields(logrus.Fields{
			"deno":  m.denoPath,
			"entry": m.serveEntry,
			"port":  m.port,
		}).Info("deno: starting edge functions server")

		begun := time.Now()
		err := m.run(ctx)
		if ctx.Err() != nil {
			// Context cancelled: a clean shutdown, not a crash.
			return
		}
		wait := pace.next(err, time.Since(begun))
		if err != nil {
			logrus.WithError(err).Warnf("deno: process exited, restarting in %s", wait)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// restartLine is the line with which the next process may ask to be replaced, and what tells it the
// value in it. One that is not watched never reloads: it is told nothing, and no line is its request.
func (m *Manager) restartLine() (line string, env []string) {
	if !m.watch {
		return "", nil
	}
	token := rand.Text()
	return restartRequest + " " + token, []string{restartTokenEnv + "=" + token}
}

// run spawns a single Deno process and blocks until it exits. The error is errRestartAsked when it was
// ended because it asked to be replaced.
func (m *Manager) run(ctx context.Context) error {
	if err := validateCommandPath(m.denoPath, "deno path"); err != nil {
		return err
	}
	if err := validateCommandPath(m.serveEntry, "serve entry"); err != nil {
		return err
	}

	cmd := command(ctx, m.denoPath, m.args()...)
	restartLine, restartEnv := m.restartLine()
	cmd.Env = envForDenoProcess(m.port, slices.Concat(m.env, restartEnv))

	// 0.9.1 release test (FF12): a worker left behind by a server that was
	// killed kept the functions port, and the next server could not start
	// functions. Released only once the worker has exited; see lifetime_*.go.
	release := tieLifetime(cmd)
	defer release()

	// Capture stdout and stderr into the ring buffer.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("deno stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("deno stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("deno start: %w", err)
	}
	if err := adopt(cmd.Process); err != nil {
		// Functions still work; only the clean-up after a crash is lost.
		logrus.WithError(err).Warn("deno: the worker may outlive this server if it is killed")
	}

	asked := m.drain(stdout, stderr, restartLine, func() { _ = cmd.Process.Kill() })
	err = cmd.Wait()
	if asked {
		return errRestartAsked
	}
	return err
}

// drain reads both streams into the ring buffer until they end. When restartLine, unless it is empty,
// is a line of stdout, the process is ended with kill, and drain reports that it asked.
func (m *Manager) drain(stdout, stderr io.Reader, restartLine string, kill func()) (asked bool) {
	var wg sync.WaitGroup
	read := func(r io.Reader, level string, onLine func(string)) {
		defer wg.Done()
		eachLine(r, func(line string) {
			m.appendLog(level, line)
			onLine(line)
		})
	}
	wg.Add(2)
	go read(stdout, "info", func(line string) {
		if restartLine != "" && line == restartLine {
			asked = true
			kill()
		}
	})
	go read(stderr, "error", func(string) {})
	wg.Wait()
	return asked
}

func validateCommandPath(pathValue, label string) error {
	pathValue = strings.TrimSpace(pathValue)
	if pathValue == "" {
		return fmt.Errorf("deno: %s is required", label)
	}
	if strings.ContainsRune(pathValue, '\x00') {
		return fmt.Errorf("deno: %s contains a null byte", label)
	}
	clean := filepath.Clean(pathValue)
	if clean != pathValue {
		return fmt.Errorf("deno: %s must be clean", label)
	}
	if !filepath.IsAbs(pathValue) && !filepath.IsLocal(pathValue) {
		return fmt.Errorf("deno: %s must be absolute or local", label)
	}
	return nil
}

// envForDenoProcess is the child's environment: the allowlisted part of this server's (see
// allowlist.go), then the extras, then PORT, so the child never inherits the server's own port.
func envForDenoProcess(port int, extra []string) []string {
	var out []string
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		if envNameAllowed(name) {
			out = append(out, e)
		}
	}
	out = append(out, extra...)
	out = append(out, fmt.Sprintf("PORT=%d", port))
	return out
}
