package gateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
)

// What is draining at shutdown still calls functions, so the worker goes when it is stopped and not
// when the serve context ends.
func TestTheFunctionsWorkerOutlivesTheServeContext(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "entry.ts")
	if err := os.WriteFile(entry, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	installed(t, true)
	t.Setenv(fakeDenoEnv, "1")
	manager := denoSupervisor(&config.Config{DenoPath: self, DenoFunctionsDir: filepath.Dir(entry), DenoServeScript: entry}, "")
	ctx, cancel := context.WithCancel(context.Background())
	startDenoWorker(ctx, manager)
	t.Cleanup(func() { stopDenoWorker(manager); stopDenoWorker(nil) })
	lines := func() int { return len(manager.RecentLogs(time.Time{}, 1000)) }
	waitForMore := func(than int) bool {
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if lines() > than {
				return true
			}
		}
		return false
	}
	if !waitForMore(0) {
		t.Fatal("the worker never started")
	}
	cancel()
	time.Sleep(200 * time.Millisecond)
	if !waitForMore(lines() + 3) {
		t.Fatal("the worker stopped with the serve context")
	}
}
