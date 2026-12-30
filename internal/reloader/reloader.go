// Package reloader provides support for live configuration reloading.
package reloader

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/conf"
	"golang.org/x/sync/errgroup"
)

const (

	// tickerInterval is the maximum latency between configuration reloads.
	tickerInterval = time.Second

	// kubeletDataLink is the symlink a Kubernetes Secret or ConfigMap volume
	// points its files through. The kubelet updates the volume by replacing it.
	kubeletDataLink = "..data"
)

type ConfigFunc func(*conf.GlobalConfiguration)

type Reloader struct {
	watchDir string
	rc       conf.ReloadingConfiguration
	// baseline is what Since was given, nil when the caller took none.
	baseline *poller

	// Below here is for DI
	tickerIval time.Duration
	watchFn    func() (watcher, error)
	reloadFn   func(dir string) (*conf.GlobalConfiguration, error)
	addDirFn   func(ctx context.Context, wr watcher, dir string) error
}

func NewReloader(rc conf.ReloadingConfiguration, watchDir string) *Reloader {
	return &Reloader{
		rc:         rc,
		watchDir:   watchDir,
		tickerIval: tickerInterval,
		watchFn:    newFSWatcher,
		reloadFn:   defaultReloadFn,
		addDirFn:   defaultAddDirFn,
	}
}

// reload attempts to create a new *conf.GlobalConfiguration after loading the
// currently configured watchDir.
func (rl *Reloader) reload() (*conf.GlobalConfiguration, error) {
	return rl.reloadFn(rl.watchDir)
}

// reloadCheckAt checks if reloadConfig should be called, returns true if config
// should be reloaded or false otherwise.
func (rl *Reloader) reloadCheckAt(at, lastUpdate time.Time) bool {
	if lastUpdate.IsZero() {
		return false // no pending updates
	}
	if at.Sub(lastUpdate) < rl.rc.GracePeriodInterval {
		return false // waiting for reload interval
	}

	// Update is pending.
	return true
}

type watchState struct {
	eg errgroup.Group
	fn ConfigFunc
	ch chan struct{}
}

func (o *watchState) notify() {
	select {
	case o.ch <- struct{}{}:
	default:
	}
}

func newWatchState(
	fn ConfigFunc,
) *watchState {
	return &watchState{
		fn: fn,
		ch: make(chan struct{}, 1),
	}
}

func (rl *Reloader) Watch(ctx context.Context, fn ConfigFunc) error {
	// Cancelled with the watcher's own error as the cause. A watcher cancels
	// before errgroup records what it returned, so the goroutines it stops can
	// report first; returning context.Cause makes them report the same error
	// rather than a context.Canceled that hides it.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	ws := newWatchState(fn)
	if rl.rc.NotifyEnabled || rl.rc.SignalEnabled {
		ws.eg.Go(func() error { return rl.watchReloads(ctx, ws) })
	}

	if rl.rc.NotifyEnabled {
		ws.eg.Go(func() error {
			err := rl.watchNotify(ctx, ws)
			if !rl.rc.SignalEnabled {
				cancel(err)
			}
			return err
		})
	}

	if rl.rc.SignalEnabled {
		ws.eg.Go(func() error {
			err := rl.watchSignal(ctx, ws)
			if rl.rc.NotifyEnabled {
				cancel(err)
			}
			return err
		})
	}
	return ws.eg.Wait()
}

func (rl *Reloader) watchReloads(
	ctx context.Context,
	ws *watchState,
) error {
	tr := time.NewTicker(rl.tickerIval)
	defer tr.Stop()

	var lastUpdate time.Time
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)

		case <-ws.ch:
			lastUpdate = time.Now()

		case <-tr.C:
			// Check to see if the config is ready to be relaoded.
			if !rl.reloadCheckAt(time.Now(), lastUpdate) {
				continue
			}

			// Reset the last update time before we try to reload the config.
			lastUpdate = time.Time{}

			cfg, err := rl.reload()
			if err != nil {
				logrus.WithError(err).Error("reloader: error loading config")
				continue
			}

			// Call the callback function with the latest cfg.
			ws.fn(cfg)
		}
	}
}

func (rl *Reloader) watchPoller(
	ctx context.Context,
	ws *watchState,
) error {
	errFn := func(err error) {
		logrus.WithError(err).Error("reloader: error polling config directory")
	}

	// With a baseline the poller carries on from it. Without one, what is there now
	// is where it starts.
	pr := rl.baseline
	if pr != nil {
		rl.catchUp(ctx, ws)
	} else {
		pr = newPoller(rl.watchDir)
		if _, err := pr.poll(ctx); err != nil {
			errFn(err)
		}
	}
	return pr.watch(ctx, rl.rc.PollerInterval, ws.notify, errFn)
}

func (rl *Reloader) watchSignal(
	ctx context.Context,
	ws *watchState,
) error {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.Signal(rl.rc.SignalNumber))
	defer signal.Stop(sigCh)

	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-sigCh:
			ws.notify()
		}
	}
}

func (rl *Reloader) watchNotify(
	ctx context.Context,
	ws *watchState,
) error {
	wr, err := rl.watchFn()
	if err != nil {
		if rl.rc.PollerEnabled {
			logrus.WithError(err).Error(
				"reloader: error creating fsnotify Watcher, switching to poller")
			return rl.watchPoller(ctx, ws)
		}

		logrus.WithError(err).Error("reloader: error creating fsnotify Watcher")
		return err
	}
	defer wr.Close()

	tr := time.NewTicker(rl.rc.GracePeriodInterval)
	defer tr.Stop()

	// A simple log dedupe flag to prevent endless noise if config dir missing
	var addDirFailed bool

	// Ignore errors, if watch dir doesn't exist we can add it later.
	if err := rl.addDirFn(ctx, wr, rl.watchDir); err != nil {

		// On a supported host OS like linux the watcher creation won't fail
		// but will when adding a dir with an underlying filesystem without
		// notification support. Checking if the directory is watchable when
		// you get an error from addDirFn is a way to detect this.
		if rl.rc.PollerEnabled && isWatchable(rl.watchDir) {
			logrus.WithError(err).Error(
				"reloader: error using fsnotify Watcher, switching to poller")
			return rl.watchPoller(ctx, ws)
		}

		logrus.WithError(err).Error("reloader: error watching config directory")
		addDirFailed = true
	} else {
		rl.catchUp(ctx, ws)
	}

	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)

		case <-tr.C:

			// This is a simple way to solve watch dir being added later or
			// being moved and then recreated. I've tested all of these basic
			// scenarios and wr.WatchList() does not grow which aligns with
			// the documented behavior.
			err := rl.addDirFn(ctx, wr, rl.watchDir)
			if err != nil && !addDirFailed {
				logrus.WithError(err).Error("reloader: error watching config directory")
			}
			if err == nil && addDirFailed {
				rl.catchUp(ctx, ws)
			}
			addDirFailed = err != nil

		case evt, ok := <-wr.Events():
			if !ok {
				err := errors.New("reloader: fsnotify event channel was closed")
				logrus.WithError(err).Error(err)
				return err
			}

			// We only read files ending in .env, but a Kubernetes Secret volume
			// never touches them: the kubelet swaps the ..data symlink they point
			// through, so that swap is the event that means the files changed.
			if !strings.HasSuffix(evt.Name, ".env") && filepath.Base(evt.Name) != kubeletDataLink {
				continue
			}

			switch {
			case evt.Op.Has(fsnotify.Create),
				evt.Op.Has(fsnotify.Remove),
				evt.Op.Has(fsnotify.Rename),
				evt.Op.Has(fsnotify.Write):
				ws.notify()
			}
		case err, ok := <-wr.Errors():
			if !ok {
				err := errors.New("reloader: fsnotify error channel was closed")
				logrus.WithError(err).Error(err)
				return err
			}
			logrus.WithError(err).Error(
				"reloader: fsnotify has reported an error")
		}
	}
}

func isWatchable(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil {
		return false
	}
	if !fi.IsDir() {
		return false
	}
	return true
}

// defaultAddDirFn adds a dir to a watcher with a common error and sleep
// duration if the directory doesn't exist.
func defaultAddDirFn(ctx context.Context, wr watcher, dir string) error {
	return wr.Add(dir)
}

func defaultReloadFn(dir string) (*conf.GlobalConfiguration, error) {
	return conf.LoadGlobalFromDirectory(dir)
}

type watcher interface {
	Add(path string) error
	Close() error
	Events() chan fsnotify.Event
	Errors() chan error
}

type fsNotifyWatcher struct {
	wr *fsnotify.Watcher
}

func newFSWatcher() (watcher, error) {
	wr, err := fsnotify.NewWatcher()
	return &fsNotifyWatcher{wr}, err
}

func (o *fsNotifyWatcher) Add(path string) error       { return o.wr.Add(path) }
func (o *fsNotifyWatcher) Close() error                { return o.wr.Close() }
func (o *fsNotifyWatcher) Errors() chan error          { return o.wr.Errors }
func (o *fsNotifyWatcher) Events() chan fsnotify.Event { return o.wr.Events }
