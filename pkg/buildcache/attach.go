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
	dir    string
	report func(Stats) error
	open   func(dir string, failed func(error)) (*store.Caches, error)
	log    log.ILogger

	once   sync.Once
	done   chan struct{}
	caches *store.Caches
	err    error
}

func newGate(ctx context.Context, disk cacheDisk, stats *counters, dir string, report func(Stats) error, logger log.ILogger) *gate {
	return &gate{ctx: ctx, disk: disk, stats: stats, dir: dir, report: report, open: store.OpenAll, log: logger, done: make(chan struct{})}
}

// The first call of any tool attaches the disk, and every tool's calls wait for that one attach.
func (g *gate) all(ctx context.Context) (*store.Caches, error) {
	g.once.Do(func() { go g.attach() })
	select {
	case <-g.done:
		return g.caches, g.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gate) Store(ctx context.Context) (*store.Store, error) {
	caches, err := g.all(ctx)
	if err != nil {
		return nil, err
	}

	return caches.Bazel, nil
}

// toolArchives are one tool's archives, from the one attach.
type toolArchives struct {
	g    *gate
	pick func(*store.Caches) *store.Archives
}

func (g *gate) turbo() toolArchives {
	return toolArchives{g: g, pick: func(c *store.Caches) *store.Archives { return c.Turbo }}
}

func (g *gate) nx() toolArchives {
	return toolArchives{g: g, pick: func(c *store.Caches) *store.Archives { return c.Nx }}
}

func (t toolArchives) Archives(ctx context.Context) (*store.Archives, error) {
	caches, err := t.g.all(ctx)
	if err != nil {
		return nil, err
	}
	archives := t.pick(caches)
	if archives == nil {
		return nil, store.ErrNoSpace
	}

	return archives, nil
}

func (g *gate) wait(timeout time.Duration) {
	g.once.Do(func() { g.settle(nil, errors.New("cache serve is stopping")) })
	select {
	case <-g.done:
	case <-time.After(timeout):
	}
}

func (g *gate) settle(caches *store.Caches, err error) {
	g.caches, g.err = caches, err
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
	var caches *store.Caches
	if err == nil {
		caches, err = g.openStores()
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
	g.settle(caches, err)
	if err == nil {
		return
	}
	// A VM without a cache disk is stopped with no shutdown, so cache finish never runs to report this.
	if err := g.report(g.stats.snapshot()); err != nil {
		g.log.Warnf("report the stats: %v", err)
	}
}

// It is only a cache: a disk whose content keeps a store from opening, such as folders an earlier job replaced with
// links, is made again, empty. A disk that fails is left as it is: its saved layers may only be late.
func (g *gate) openStores() (*store.Caches, error) {
	caches, err := g.open(g.dir, g.lost)
	if err == nil || errors.Is(err, store.ErrDiskFailed) {
		return caches, err
	}
	g.log.Warnf("%v; making the cache disk again, empty", err)
	// As in Mount, a format cut short by the job ending would leave a half-made file system behind.
	ctx := context.WithoutCancel(g.ctx)
	if err := g.disk.Renew(ctx); err != nil {
		return nil, err
	}
	if err := g.disk.Mount(ctx); err != nil {
		return nil, err
	}

	return g.open(g.dir, g.lost)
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
