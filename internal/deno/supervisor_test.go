package deno

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/testutil"
)

// The supervisor had no test that started anything. What it is for is keeping a
// crashed worker coming back and keeping its output where `supatype dev` can
// show it, and neither was exercised.

// TestChildProcess is not a test. It is the program the supervisor runs when a
// test replaces the command seam, and it only does anything when the
// environment says so.
//
// This is the standard way to test os/exec without shipping a fixture binary:
// the test binary re-runs itself.
func TestChildProcess(t *testing.T) {
	behaviour := os.Getenv("DENO_TEST_CHILD")
	if behaviour == "" {
		t.Skip("not the child process")
	}

	switch behaviour {
	case "talk":
		fmt.Fprintln(os.Stdout, "listening on port "+os.Getenv("PORT"))
		fmt.Fprintln(os.Stderr, "a warning")
		fmt.Fprintln(os.Stdout, "second line")
	case "crash":
		fmt.Fprintln(os.Stderr, "crashing")
		os.Exit(1)
	case "linger":
		<-time.After(30 * time.Second)
	case "reload":
		fmt.Fprintf(os.Stdout, "half a line\n%s %s\n", restartRequest, os.Getenv(restartTokenEnv))
		<-time.After(30 * time.Second)
	case "forge":
		token := os.Getenv(restartTokenEnv)
		fmt.Fprintf(os.Stdout, "%s\n%s guess\n", restartRequest, restartRequest)
		fmt.Fprintf(os.Stdout, "Refused /_%s %s\n%s %s later\n", restartRequest, token, restartRequest, token)
		<-time.After(30 * time.Second)
	case "record":
		// Says who it is, so a test can look for it after its server is gone.
		// Written aside and renamed, so the test never reads half a number.
		pidFile := os.Getenv("DENO_TEST_PIDFILE")
		if err := os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil { // #nosec G703 -- the path is this test's own temp dir, set by the test itself
			os.Exit(2)
		}
		if err := os.Rename(pidFile+".tmp", pidFile); err != nil { // #nosec G703 -- the same temp-dir path
			os.Exit(2)
		}
		<-time.After(30 * time.Second)
	}
	os.Exit(0)
}

// childCommand replaces the seam with a run of TestChildProcess.
//
// The behaviour is chosen through the Manager's own extra environment rather
// than the command's, because run sets cmd.Env itself, and that is the whole
// point of envForDenoProcess and would otherwise be bypassed here.
// The counter is atomic because the supervisor starts children from its own
// goroutine while the test reads the count from this one.
func childCommand(t *testing.T, counter *atomic.Int64) {
	t.Helper()

	original := command
	t.Cleanup(func() { command = original })
	command = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		if counter != nil {
			counter.Add(1)
		}
		return selfCommand(ctx)
	}
}

// selfCommand re-runs this test binary as the child, which is how the
// supervisor is exercised against a real subprocess without Deno installed.
func selfCommand(ctx context.Context) *exec.Cmd {
	// #nosec G204,G702 -- the only argument is this test binary's own path.
	return exec.CommandContext(ctx, os.Args[0], "-test.run=TestChildProcess")
}

// manager returns a Manager whose paths pass validation and whose child, when
// the seam is in place, behaves as named.
func manager(t *testing.T, behaviour string) *Manager {
	t.Helper()
	entry := filepath.Join(t.TempDir(), "functions-router.ts")
	if err := os.WriteFile(entry, []byte("// router"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A coverage-instrumented child prints "GOCOVERDIR not set" to stderr on exit, which
	// is a stray line in the stream the tests assert on. Give it somewhere to write.
	env := []string{"EXTRA=1", "GOCOVERDIR=" + t.TempDir()}
	if behaviour != "" {
		env = append(env, "DENO_TEST_CHILD="+behaviour)
	}
	return New(filepath.Join(t.TempDir(), "deno"), entry, 8001, env, false)
}

// ─── Running ──────────────────────────────────────────────────────────────────

// Both streams reach the ring buffer, labelled, so `supatype dev` can show a
// worker's own output and tell a log line from an error.
func TestBothStreamsAreCaptured(t *testing.T) {
	childCommand(t, nil)
	m := manager(t, "talk")

	if err := m.run(context.Background()); err != nil {
		t.Fatalf("the child exited cleanly, so run should not report: %v", err)
	}

	logs := m.RecentLogs(time.Time{}, 100)
	var info, errs []string
	for _, line := range logs {
		switch line.Level {
		case "info":
			info = append(info, line.Message)
		case "error":
			errs = append(errs, line.Message)
		}
	}

	if len(info) != 2 || !strings.Contains(info[0], "listening on port 8001") {
		t.Errorf("stdout = %v, want both lines with the port the manager chose", info)
	}
	if info[1] != "second line" {
		t.Errorf("stdout lines are out of order: %v", info)
	}
	if len(errs) != 1 || errs[0] != "a warning" {
		t.Errorf("stderr = %v", errs)
	}
}

// A child that exits non-zero is a crash, and run has to say so or the
// supervisor will not restart it.
func TestACrashIsReported(t *testing.T) {
	childCommand(t, nil)
	m := manager(t, "crash")

	if err := m.run(context.Background()); err == nil {
		t.Error("a non-zero exit was not reported")
	}
	if logs := m.RecentLogs(time.Time{}, 10); len(logs) == 0 {
		t.Error("the child's last words were not captured")
	}
}

// Cancelling the context stops the child rather than leaving it running.
func TestCancellingStopsTheChild(t *testing.T) {
	childCommand(t, nil)
	m := manager(t, "linger")

	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- m.run(ctx) }()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the child outlived its context")
	}
}

// ─── Supervision ──────────────────────────────────────────────────────────────

// A crashed worker comes back. Without this, one transient failure at boot
// leaves functions dead until someone notices.
func TestACrashedWorkerIsRestarted(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	m := manager(t, "crash")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m.Start(ctx)
	// The first backoff is a second, so a second start is the proof that the
	// schedule is being waited out rather than skipped.
	testutil.Eventually(t, "a restart", func() bool { return starts.Load() >= 2 })
	m.Stop()
}

// A watched worker that asks for a new process gets one at once: that is every save of a function file
// in native dev. One that asks as soon as it starts, each time, is a loop, and is slowed down.
func TestAWatchedWorkerThatAsksIsReplaced(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	m := manager(t, "reload")
	m.watch = true
	if err := m.run(context.Background()); !errors.Is(err, errRestartAsked) {
		t.Fatalf("a worker that asked to be replaced ended with %v", err)
	}

	starts.Store(0)
	begun := time.Now()
	m.Start(context.Background())
	testutil.Eventually(t, "the restarts that do not wait", func() bool { return starts.Load() > freeRestarts })
	// Backing off from the first would have waited 1s, 2s and 4s.
	if took := time.Since(begun); took > 4*time.Second {
		t.Errorf("%d replacements took %s", freeRestarts, took)
	}
	time.Sleep(backoffInitial / 2)
	if got := starts.Load(); got != freeRestarts+1 {
		t.Errorf("started %d times, want a wait after %d", got, freeRestarts+1)
	}
	m.Stop()
}

// Only a whole line with this process's own value is a request. The text alone, another value, or the
// request inside a line that quotes it (a caller's path in a log line, say) ends nothing.
func TestOnlyTheWorkersOwnLineIsARequest(t *testing.T) {
	m := manager(t, "forge")
	m.watch = true
	expectLeftRunning(t, m, 4)
}

// Without --watch nothing reloads, so the text is a function's own output and ends nothing.
func TestAnUnwatchedWorkerIsNotEndedByItsOutput(t *testing.T) {
	expectLeftRunning(t, manager(t, "reload"), 2)
}

// expectLeftRunning runs m's child, waits for the lines it prints, and fails if they end it.
func expectLeftRunning(t *testing.T, m *Manager, lines int) {
	t.Helper()
	childCommand(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- m.run(ctx) }()
	testutil.Eventually(t, "its output", func() bool { return len(m.RecentLogs(time.Time{}, 10)) == lines })
	select {
	case <-finished:
		t.Error("the worker was ended")
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the child outlived its context")
	}
}

// Stop ends the loop rather than restarting for ever.
func TestStopEndsTheLoop(t *testing.T) {
	childCommand(t, nil)
	m := manager(t, "crash")

	m.Start(context.Background())
	m.Stop()

	// Stopping is idempotent: a shutdown path that panics on a second call is a
	// shutdown path nobody can call safely.
	m.Stop()
}

// Stopping while a crashed worker's restart is being waited out does not wait for it.
func TestStopDuringTheBackoff(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)
	waiting := make(chan struct{}, 1)
	hooks := logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(hooks) })
	logrus.AddHook(backoffSignal(waiting))

	m := manager(t, "crash")
	m.Start(context.Background())
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the crash was never logged")
	}
	m.Stop()
	if got := starts.Load(); got != 1 {
		t.Errorf("started %d children, want the one that crashed", got)
	}
}

// backoffSignal is a log hook that says when the supervisor has begun to wait before a restart.
type backoffSignal chan struct{}

func (backoffSignal) Levels() []logrus.Level { return []logrus.Level{logrus.WarnLevel} }

func (s backoffSignal) Fire(entry *logrus.Entry) error {
	if strings.Contains(entry.Message, "restarting in") {
		select {
		case s <- struct{}{}:
		default:
		}
	}
	return nil
}

// A loop asked to run with a context that is already done does nothing at all.
func TestRunLoopOnACancelledContext(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	manager(t, "talk").runLoop(ctx)

	if got := starts.Load(); got != 0 {
		t.Errorf("started %d children under a cancelled context", got)
	}
}

// A Manager already stopped does not start anything when its loop runs.
func TestRunLoopOnAStoppedManager(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	m := manager(t, "talk")
	// Through Stop, not by writing the field: the flag is behind a mutex and a
	// test that reaches past it is not testing what production does.
	m.Stop()
	m.runLoop(context.Background())

	if got := starts.Load(); got != 0 {
		t.Errorf("started %d children after Stop", got)
	}
}

// A worker that exits cleanly is still restarted, but without waiting: a clean
// exit is not a crash loop.
func TestACleanExitResetsTheBackoff(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	m := manager(t, "talk")
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)

	// No backoff is waited out, so several restarts happen quickly.
	testutil.Eventually(t, "restarts without a backoff", func() bool { return starts.Load() >= 3 })
	cancel()
	m.Stop()
}

// Stop before Start has no cancel function to call, and must not panic on the
// way past it.
func TestStopBeforeStart(t *testing.T) {
	manager(t, "").Stop()
}

// ─── Refusals ─────────────────────────────────────────────────────────────────

// The paths are interpolated into a process launch, so anything that is not a
// plain path is refused rather than cleaned up and run anyway.
func TestValidateCommandPath(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "deno")

	for name, tc := range map[string]struct {
		path    string
		wantErr bool
	}{
		"an absolute path":      {absolute, false},
		"a local relative path": {filepath.Join("bin", "deno"), false},
		"nothing":               {"", true},
		"only whitespace":       {"   ", true},
		"a null byte":           {"deno\x00rm", true},
		"an unclean path":       {filepath.Join("bin", "..", "deno") + string(filepath.Separator) + ".", true},
		"a parent reference":    {filepath.Join("..", "deno"), true},
	} {
		err := validateCommandPath(tc.path, "deno path")
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: validateCommandPath(%q) = %v, want error = %v", name, tc.path, err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "deno path") {
			t.Errorf("%s: the message should name what was wrong: %v", name, err)
		}
	}
}

// Both paths are checked, so a valid binary with a nonsense entry is refused
// too.
func TestRunRefusesEitherBadPath(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "router.ts")
	if err := os.WriteFile(entry, []byte("//"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := New("", entry, 8001, nil, false).run(context.Background()); err == nil {
		t.Error("an empty deno path was accepted")
	}
	if err := New(filepath.Join(t.TempDir(), "deno"), "", 8001, nil, false).run(context.Background()); err == nil {
		t.Error("an empty serve entry was accepted")
	}
}

// A binary that is not there cannot be started, and that is worth reporting
// rather than looping silently.
func TestRunReportsAStartFailure(t *testing.T) {
	m := manager(t, "")
	if err := m.run(context.Background()); err == nil {
		t.Error("want an error when the binary does not exist")
	}
}

// --watch is what makes `supatype dev` hot-reload, so whether it is passed has
// to follow the flag.
func TestWatchAddsTheFlag(t *testing.T) {
	for _, watch := range []bool{true, false} {
		var got []string
		original := command
		command = func(ctx context.Context, path string, args ...string) *exec.Cmd {
			got = args
			return selfCommand(ctx)
		}

		entry := filepath.Join(t.TempDir(), "router.ts")
		if err := os.WriteFile(entry, []byte("//"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = New(filepath.Join(t.TempDir(), "deno"), entry, 8001, nil, watch).run(context.Background())
		command = original

		hasWatch := len(got) > 1 && got[1] == "--watch"
		if hasWatch != watch {
			t.Errorf("watch = %v, args = %v", watch, got)
		}
		if len(got) == 0 || got[0] != "run" {
			t.Errorf("args = %v, want `deno run`", got)
		}
		if got[len(got)-1] != entry {
			t.Errorf("the entry is not last: %v", got)
		}
	}
}

// ─── Logs ─────────────────────────────────────────────────────────────────────

// The buffer is bounded, or a chatty worker eventually costs the server its
// memory.
func TestTheLogBufferIsBounded(t *testing.T) {
	m := manager(t, "")
	for i := 0; i < logRingSize+50; i++ {
		m.appendLog("info", fmt.Sprintf("line %d", i))
	}

	logs := m.RecentLogs(time.Time{}, logRingSize+100)
	if len(logs) != logRingSize {
		t.Fatalf("kept %d lines, want the ring size %d", len(logs), logRingSize)
	}
	// The oldest went first.
	if logs[0].Message != "line 50" {
		t.Errorf("oldest kept = %q, want line 50", logs[0].Message)
	}
	if logs[len(logs)-1].Message != fmt.Sprintf("line %d", logRingSize+49) {
		t.Errorf("newest = %q", logs[len(logs)-1].Message)
	}
}

// Logs come back oldest first, which is the order anyone reading them expects,
// and n caps from the newest end.
func TestRecentLogsOrderAndLimit(t *testing.T) {
	m := manager(t, "")
	for i := 0; i < 5; i++ {
		m.appendLog("info", fmt.Sprintf("line %d", i))
	}

	all := m.RecentLogs(time.Time{}, 10)
	if len(all) != 5 || all[0].Message != "line 0" || all[4].Message != "line 4" {
		t.Fatalf("logs = %v, want chronological", all)
	}

	last := m.RecentLogs(time.Time{}, 2)
	if len(last) != 2 || last[0].Message != "line 3" || last[1].Message != "line 4" {
		t.Errorf("last two = %v, want the newest two in order", last)
	}
}

// Asking for logs since a moment gets only what happened after it, which is
// how a follower avoids repeating itself.
func TestRecentLogsSince(t *testing.T) {
	m := manager(t, "")
	m.appendLog("info", "before")

	// The timestamps are UTC to the nanosecond, so a marker taken now is after
	// the first line and before the second.
	time.Sleep(2 * time.Millisecond)
	marker := time.Now().UTC()
	time.Sleep(2 * time.Millisecond)
	m.appendLog("info", "after")

	got := m.RecentLogs(marker, 10)
	if len(got) != 1 || got[0].Message != "after" {
		t.Errorf("logs = %v, want only what came after the marker", got)
	}
}

// Nothing logged is an empty answer, not a nil one to be checked for.
func TestRecentLogsOnAQuietWorker(t *testing.T) {
	if got := manager(t, "").RecentLogs(time.Time{}, 10); len(got) != 0 {
		t.Errorf("logs = %v", got)
	}
}

// routerLine is a line as the functions router writes it during an invocation of `function`.
func routerLine(function, message string) string {
	return fmt.Sprintf(`{"timestamp":%q,"level":"info","function":%q,"message":%q}`,
		time.Now().UTC().Format(time.RFC3339Nano), function, message)
}

// A function's log is that function's lines only: not another function's, and not the lines that
// name no function at all, which cannot be said to be its.
func TestFunctionLogsKeepOnlyThatFunction(t *testing.T) {
	m := manager(t, "")
	m.appendLog("info", routerLine("hello", "hello 1"))
	m.appendLog("info", routerLine("other", "other 1"))
	m.appendLog("error", "error: Uncaught TypeError: x is not a function")
	m.appendLog("info", `{"level":"info","message":"functions router listening"}`)
	m.appendLog("info", routerLine("hello", "hello 2"))

	got := m.FunctionLogs("hello", time.Time{}, 10)
	if len(got) != 2 || got[0].Message != "hello 1" || got[1].Message != "hello 2" {
		t.Fatalf("logs = %v, want hello's two lines in order", got)
	}
	if got := m.FunctionLogs("nobody", time.Time{}, 10); len(got) != 0 {
		t.Errorf("logs = %v, want none for a function that logged nothing", got)
	}
}

// The limit counts the function's own lines, so a busy neighbour cannot push them out of the answer.
func TestFunctionLogsLimitCountsOnlyThatFunction(t *testing.T) {
	m := manager(t, "")
	for i := 0; i < 3; i++ {
		m.appendLog("info", routerLine("hello", fmt.Sprintf("hello %d", i)))
		for j := 0; j < 10; j++ {
			m.appendLog("info", routerLine("other", "noise"))
		}
	}

	got := m.FunctionLogs("hello", time.Time{}, 2)
	if len(got) != 2 || got[0].Message != "hello 1" || got[1].Message != "hello 2" {
		t.Fatalf("logs = %v, want hello's newest two in order", got)
	}
}

// A shutdown during the restart wait must not sit out the backoff first: on a
// 30-second backoff that would hold the whole server's shutdown open.
func TestCancellingDuringTheBackoffReturnsAtOnce(t *testing.T) {
	var starts atomic.Int64
	childCommand(t, &starts)

	m := manager(t, "crash")
	ctx, cancel := context.WithCancel(context.Background())

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		m.runLoop(ctx)
	}()

	testutil.Eventually(t, "the first crash", func() bool { return starts.Load() >= 1 })
	// Settle, so the loop is inside the backoff wait rather than still running
	// the child: cancelling before it fails takes a different path out.
	time.Sleep(backoffInitial / 4)
	cancel()

	select {
	case <-finished:
	case <-time.After(backoffInitial / 2):
		t.Fatal("the loop waited out the backoff before noticing the cancellation")
	}
}

// StdoutPipe refuses when the command already has a destination. Unreachable
// through the supervisor, which sets neither, but a nil pipe passed to the
// scanner would panic rather than report.
func TestRunReportsAPipeItCannotOpen(t *testing.T) {
	for name, prepare := range map[string]func(*exec.Cmd){
		"stdout is already taken": func(cmd *exec.Cmd) { cmd.Stdout = io.Discard },
		"stderr is already taken": func(cmd *exec.Cmd) { cmd.Stderr = io.Discard },
	} {
		original := command
		command = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
			cmd := selfCommand(ctx)
			prepare(cmd)
			return cmd
		}
		err := manager(t, "talk").run(context.Background())
		command = original

		if err == nil {
			t.Errorf("%s: want an error", name)
		} else if !strings.Contains(err.Error(), "pipe") {
			t.Errorf("%s: the error should name the pipe: %v", name, err)
		}
	}
}
