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

const deviceWait = 45 * time.Second

type gate struct {
	ctx        context.Context
	disk       Disk
	stats      *counters
	root       string
	console    string
	log        log.ILogger
	deviceWait time.Duration

	once sync.Once
	done chan struct{}
	st   *store.Store
	err  error
}

func newGate(ctx context.Context, disk Disk, stats *counters, root, console string, logger log.ILogger) *gate {
	g := &gate{ctx: ctx, disk: disk, stats: stats, root: root, console: console, log: logger, deviceWait: deviceWait, done: make(chan struct{})}
	if s := stats.snapshot(); s.AttachError != "" {
		g.once.Do(func() {
			g.err = errors.New(s.AttachError)
			close(g.done)
		})
	}

	return g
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
	g.once.Do(func() {
		g.err = errors.New("cache serve is stopping")
		close(g.done)
	})
	select {
	case <-g.done:
	case <-time.After(timeout):
	}
}

func (g *gate) attach() {
	defer g.reportFailure()
	defer close(g.done)
	started := time.Now()
	mounted, err := g.disk.Mounted()
	if err == nil && !mounted {
		err = g.mount()
	}
	if err == nil {
		g.st, err = store.Open(g.root, g.lost)
	}
	if err != nil {
		g.st, g.err = nil, fmt.Errorf("the cache disk is not attached: %w", err)
		g.log.Errorf("%v", g.err)
	} else if mounted {
		g.log.Infof("serving the cache disk an earlier cache serve mounted")
		return
	} else {
		g.log.Infof("the cache disk is mounted after %s", time.Since(started).Round(time.Millisecond))
	}
	g.stats.attached(time.Since(started), g.err)
	if err := g.stats.flush(); err != nil {
		g.log.Warnf("write the stats: %v", err)
	}
}

// A VM without a cache disk is stopped with no shutdown, so cache finish never runs to report these.
func (g *gate) reportFailure() {
	if g.err == nil {
		return
	}
	if err := report(g.console, g.stats.snapshot()); err != nil {
		g.log.Warnf("report the stats: %v", err)
	}
}

func (g *gate) lost(err error) {
	g.log.Errorf("%v; the cache is off for the rest of the job", err)
	g.stats.update(func(s *Stats) { s.AttachError = err.Error() })
	if err := g.stats.flush(); err != nil {
		g.log.Warnf("write the stats: %v", err)
	}
}

func (g *gate) mount() error {
	g.stats.attaching()
	g.flush()
	ctx, cancel := context.WithTimeout(g.ctx, g.deviceWait)
	defer cancel()

	return g.disk.Mount(ctx)
}

func (g *gate) flush() {
	if err := g.stats.flush(); err != nil {
		g.log.Warnf("write the stats: %v", err)
	}
}
