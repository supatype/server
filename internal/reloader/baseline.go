package reloader

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
)

// Baseline is a watch directory as it was before configuration was first read
// from it. A change made after that and before the watch is in place raises no
// event, so the reloader compares the directory with this once it is watching.
type Baseline struct{ p *poller }

// TakeBaseline records the .env files of dir. It returns nil when there is no
// directory to watch. Call it before reading configuration from dir.
func TakeBaseline(ctx context.Context, dir string) *Baseline {
	if dir == "" {
		return nil
	}
	p := newPoller(dir)
	if _, err := p.poll(ctx); err != nil {
		// What cannot be read holds nothing yet, so files that appear later are changes.
		logrus.WithError(err).Debug("reloader: watch directory not readable yet")
		p.cur.updatedAt = time.Now()
	}
	return &Baseline{p: p}
}

// Since has the reloader reload once it is watching if the directory no longer
// matches b.
func (rl *Reloader) Since(b *Baseline) {
	if b != nil {
		rl.baseline = b.p
	}
}

// catchUp asks for a reload if the directory changed while nothing watched it.
func (rl *Reloader) catchUp(ctx context.Context, ws *watchState) {
	if rl.baseline == nil || ctx.Err() != nil {
		return
	}
	changed, err := rl.baseline.poll(ctx)
	if err != nil {
		logrus.WithError(err).Error("reloader: error checking the config directory for changes")
		return
	}
	if changed {
		ws.notify()
	}
}
