package reloader

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

// gapReloader watches dir quickly and reports each reload on the channel.
func gapReloader(dir string, poll bool) (*Reloader, <-chan struct{}) {
	rl := NewReloader(conf.ReloadingConfiguration{
		NotifyEnabled:       true,
		PollerEnabled:       poll,
		PollerInterval:      10 * time.Millisecond,
		GracePeriodInterval: 10 * time.Millisecond,
	}, dir)
	rl.tickerIval = 10 * time.Millisecond
	reloaded := make(chan struct{}, 16)
	rl.reloadFn = func(string) (*conf.GlobalConfiguration, error) {
		reloaded <- struct{}{}
		return &conf.GlobalConfiguration{}, nil
	}
	return rl, reloaded
}

// reloads runs rl for long enough to settle and says whether it reloaded.
func reloads(t *testing.T, rl *Reloader, reloaded <-chan struct{}, wait time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rl.Watch(ctx, func(*conf.GlobalConfiguration) {}) }()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-reloaded:
		return true
	case <-time.After(wait):
		return false
	}
}

func writeGapFile(t *testing.T, dir, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.env"), []byte(body), 0o600))
}

// The ways a reloader can come to be watching: through events, and through the
// poller when the directory cannot be watched.
func gapModes(t *testing.T, run func(t *testing.T, setup func(dir string) (*Reloader, <-chan struct{}))) {
	t.Run("events", func(t *testing.T) {
		run(t, func(dir string) (*Reloader, <-chan struct{}) { return gapReloader(dir, false) })
	})
	t.Run("poller", func(t *testing.T) {
		run(t, func(dir string) (*Reloader, <-chan struct{}) {
			rl, reloaded := gapReloader(dir, true)
			rl.addDirFn = func(context.Context, watcher, string) error { return errors.New("no events here") }
			return rl, reloaded
		})
	})
}

func TestAChangeBeforeTheWatchIsReloaded(t *testing.T) {
	gapModes(t, func(t *testing.T, setup func(string) (*Reloader, <-chan struct{})) {
		dir := t.TempDir()
		writeGapFile(t, dir, "A=1\n")
		baseline := TakeBaseline(t.Context(), dir)
		writeGapFile(t, dir, "A=changed\n")

		rl, reloaded := setup(dir)
		rl.Since(baseline)
		require.True(t, reloads(t, rl, reloaded, 5*time.Second), "the change was missed")
	})
}

func TestNothingChangedBeforeTheWatchIsNotReloaded(t *testing.T) {
	gapModes(t, func(t *testing.T, setup func(string) (*Reloader, <-chan struct{})) {
		dir := t.TempDir()
		writeGapFile(t, dir, "A=1\n")

		rl, reloaded := setup(dir)
		rl.Since(TakeBaseline(t.Context(), dir))
		require.False(t, reloads(t, rl, reloaded, 500*time.Millisecond))
	})
}

// A directory that is not there at start is added later, with its files already
// in it, which raises no event either.
func TestADirectoryThatAppearsIsReloaded(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "later")
	rl, reloaded := gapReloader(dir, false)
	rl.Since(TakeBaseline(t.Context(), dir))
	add := rl.addDirFn
	first := true
	rl.addDirFn = func(ctx context.Context, wr watcher, d string) error {
		err := add(ctx, wr, d)
		if first {
			first = false
			writeGapFile(t, dir, "A=1\n")
		}
		return err
	}

	require.True(t, reloads(t, rl, reloaded, 5*time.Second), "the new directory was missed")
}

func TestNoBaselineWithoutADirectory(t *testing.T) {
	require.Nil(t, TakeBaseline(t.Context(), ""))
}

// A poll that fails must leave the last good state to compare the next one with.
func TestAFailedPollKeepsTheLastState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	writeGapFile(t, dir, "A=1\n")
	p := newPoller(dir)
	_, err := p.poll(t.Context())
	require.NoError(t, err)

	require.NoError(t, os.RemoveAll(dir))
	_, err = p.poll(t.Context())
	require.Error(t, err)

	writeGapFile(t, dir, "A=changed\n")
	changed, err := p.poll(t.Context())
	require.NoError(t, err)
	require.True(t, changed)
}

// A directory that cannot be read when the watch starts is not a change.
func TestAFailedCatchUpAsksForNoReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	writeGapFile(t, dir, "A=1\n")
	rl, _ := gapReloader(dir, false)
	rl.Since(TakeBaseline(t.Context(), dir))
	ws := newWatchState(func(*conf.GlobalConfiguration) {})

	require.NoError(t, os.RemoveAll(dir))
	rl.catchUp(t.Context(), ws)
	require.Empty(t, ws.ch, "a failed check asked for a reload")

	// The change is still seen once the directory can be read again.
	writeGapFile(t, dir, "A=changed\n")
	rl.catchUp(t.Context(), ws)
	require.Len(t, ws.ch, 1, "the change after the failed check was missed")
}
