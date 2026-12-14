package buildcache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) add(level, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+" "+fmt.Sprintf(format, args...))
}

func (l *logs) Debugf(format string, args ...any) { l.add("DEBUG", format, args...) }
func (l *logs) Infof(format string, args ...any)  { l.add("INFO", format, args...) }
func (l *logs) Warnf(format string, args ...any)  { l.add("WARN", format, args...) }
func (l *logs) Errorf(format string, args ...any) { l.add("ERROR", format, args...) }

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return strings.Join(l.lines, "\n")
}

type reports struct {
	mu   sync.Mutex
	sent []Stats
	fail int
}

func (r *reports) send(s Stats) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail > 0 {
		r.fail--
		return errors.New("the console is gone")
	}
	r.sent = append(r.sent, s)

	return nil
}

func (r *reports) all() []Stats {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.sent)
}

type fakeDisk struct {
	dir        string
	release    chan struct{}
	err        error
	full       float64
	unmountErr error
	renewErr   error

	mu              sync.Mutex
	mounted         bool
	mounts          int
	unmounts        int
	renews          int
	unmountCtxErr   error
	unmountDeadline time.Time
}

func (d *fakeDisk) Mounted() (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.mounted, nil
}

func (d *fakeDisk) Mount(ctx context.Context) error {
	d.mu.Lock()
	d.mounts++
	d.mu.Unlock()
	if d.release != nil {
		select {
		case <-d.release:
		case <-ctx.Done():
			return fmt.Errorf("no new disk appeared: %w", ctx.Err())
		}
	}
	if d.err != nil {
		return d.err
	}
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		return err
	}
	d.mu.Lock()
	d.mounted = true
	d.mu.Unlock()

	return nil
}

func (d *fakeDisk) Usage() (float64, error) { return d.full, nil }

func (d *fakeDisk) Unmount(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unmountCtxErr = ctx.Err()
	d.unmountDeadline, _ = ctx.Deadline()
	if !d.mounted {
		return nil
	}
	d.unmounts++
	if d.unmountErr != nil {
		return d.unmountErr
	}
	d.mounted = false

	return nil
}

func (d *fakeDisk) Renew(ctx context.Context) error {
	if err := d.Unmount(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.renews++
	if d.renewErr != nil {
		return d.renewErr
	}

	return os.RemoveAll(d.dir)
}

func (d *fakeDisk) count() (mounts, unmounts int) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.mounts, d.unmounts
}
