package buildcache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

type gate struct {
	ctx    context.Context
	disk   cacheDisk
	stats  *counters
	root   string
	report func(Stats) error
	open   func(root string, failed func(error)) (*store.Store, error)
	log    log.ILogger

	once sync.Once
	done chan struct{}
	st   *store.Store
	err  error
}

func newGate(ctx context.Context, disk cacheDisk, stats *counters, root string, report func(Stats) error, logger log.ILogger) *gate {
	return &gate{ctx: ctx, disk: disk, stats: stats, root: root, report: report, open: store.Open, log: logger, done: make(chan struct{})}
}

func (g *gate) Store(ctx context.Context) (*store.Store, error) {
	g.once.Do(func() { go g.attach() })
	select {
	case <-g.done:
		return g.st, g.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gate) wait(timeout time.Duration) {
	g.once.Do(func() { g.settle(nil, errors.New("cache serve is stopping")) })
	select {
	case <-g.done:
	case <-time.After(timeout):
	}
}

func (g *gate) settle(st *store.Store, err error) {
	g.st, g.err = st, err
	close(g.done)
}

func (g *gate) attach() {
	started := time.Now()
	mounted, err := g.disk.Mounted()
	// Only a disk left mounted by a serve that died mid-attach is reused; any other recorded failure stands.
	if recorded := g.stats.snapshot().AttachError; recorded != "" && (!mounted || recorded != unfinished) {
		g.settle(nil, errors.New(recorded))
		return
	}
	if err == nil && !mounted {
		err = g.mount()
	}
	var st *store.Store
	if err == nil {
		st, err = g.openStore()
	}
	switch {
	case err != nil:
		err = fmt.Errorf("the cache disk is not attached: %w", err)
		g.log.Errorf("%v", err)
		g.stats.attached(time.Since(started), err)
	case mounted:
		g.log.Infof("serving the cache disk an earlier cache serve mounted")
		g.stats.update(func(s *Stats) { s.Attached, s.AttachError = true, "" })
	default:
		took := time.Since(started)
		g.log.Infof("the cache disk is mounted after %s", took.Round(time.Millisecond))
		g.stats.attached(took, nil)
	}
	g.flush()
	g.settle(st, err)
	if err == nil {
		return
	}
	// A VM without a cache disk is stopped with no shutdown, so cache finish never runs to report this.
	if err := g.report(g.stats.snapshot()); err != nil {
		g.log.Warnf("report the stats: %v", err)
	}
}

// It is only a cache: a disk whose content keeps the store from opening, such as folders an earlier job replaced with
// links, is made again, empty. A disk that fails is left as it is: its saved layers may only be late.
func (g *gate) openStore() (*store.Store, error) {
	st, err := g.open(g.root, g.lost)
	if err == nil || errors.Is(err, store.ErrDiskFailed) {
		return st, err
	}
	g.log.Warnf("%v; making the cache disk again, empty", err)
	// As in Mount, a format cut short by the job ending would leave a half-made file system behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(g.ctx), formatTimeout)
	defer cancel()
	if err := g.disk.Renew(ctx); err != nil {
		return nil, err
	}
	if err := g.disk.Mount(ctx); err != nil {
		return nil, err
	}

	return g.open(g.root, g.lost)
}

func (g *gate) lost(err error) {
	g.log.Errorf("%v; the cache is off for the rest of the job", err)
	g.stats.update(func(s *Stats) { s.AttachError = err.Error() })
	g.flush()
}

func (g *gate) mount() error {
	g.stats.attaching()
	g.flush()
	ctx, cancel := context.WithTimeout(g.ctx, deviceWait)
	defer cancel()

	return g.disk.Mount(ctx)
}

func (g *gate) flush() {
	if err := g.stats.flush(); err != nil {
		g.log.Warnf("write the stats: %v", err)
	}
}
