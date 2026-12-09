package buildcache

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

type console struct{ path string }

func newConsole(t *testing.T) *console {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ttyS0")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	return &console{path: path}
}

func (c *console) stats(t *testing.T) []Stats {
	t.Helper()
	b, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	var out []Stats
	for _, line := range lines[:len(lines)-1] {
		rest, ok := strings.CutPrefix(line, statsLine)
		if !ok {
			t.Fatalf("a console line that isn't stats: %q", line)
		}
		var s Stats
		if err := json.Unmarshal([]byte(rest), &s); err != nil {
			t.Fatalf("a stats line that isn't JSON: %q", line)
		}
		out = append(out, s)
	}

	return out
}

func (c *console) waitStats(t *testing.T, n int) []Stats {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s := c.stats(t); len(s) >= n {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d stats on the console, want %d", len(c.stats(t)), n)
		}
	}
}

type fakeDisk struct {
	dir        string
	release    chan struct{}
	err        error
	full       float64
	unmountErr error

	mu       sync.Mutex
	mounted  bool
	mounts   int
	unmounts int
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

func (d *fakeDisk) Unmount() error {
	d.mu.Lock()
	defer d.mu.Unlock()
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

func (d *fakeDisk) count() (mounts, unmounts int) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.mounts, d.unmounts
}
