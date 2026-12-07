package buildcache

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

type fakeBackend struct {
	srv *httptest.Server

	mu        sync.Mutex
	codes     []int
	attaches  int
	stats     []Stats
	failStats int
	hold      chan struct{}
}

const (
	testRunner = "wr_test1"
	testToken  = "header.payload.signature"
)

func newFakeBackend(t *testing.T, codes ...int) *fakeBackend {
	t.Helper()
	f := &fakeBackend{codes: codes}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeBackend) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/api/v1/runners_instance/" + testRunner + "/build_cache/"
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, prefix) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"invalid_token","description":"Failed to verify token"}`))
		return
	}
	f.mu.Lock()
	hold := f.hold
	f.mu.Unlock()
	if hold != nil && strings.TrimPrefix(r.URL.Path, prefix) == "attach" {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.TrimPrefix(r.URL.Path, prefix) {
	case "attach":
		code := f.codes[min(f.attaches, len(f.codes)-1)]
		f.attaches++
		w.WriteHeader(code)
		switch {
		case code == http.StatusOK:
			_, _ = w.Write([]byte(`{"status":"requested","volume_id":"vol_1","region":"na-enam"}`))
		case code < 500:
			_, _ = w.Write([]byte(`{"code":"permission_denied","description":"Bazel cache is off for this organization","reason":"switch_off"}`))
		default:
			_, _ = w.Write([]byte("upstream unavailable"))
		}
	case "stats":
		if f.failStats > 0 {
			f.failStats--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var s Stats
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.stats = append(f.stats, s)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeBackend) holdAttaches(t *testing.T) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)

	return release
}

func (f *fakeBackend) backend() Backend {
	return Backend{HostURL: f.srv.URL + "/api/v1", RunnerID: testRunner, Token: testToken}
}

func (f *fakeBackend) attachCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.attaches
}

func (f *fakeBackend) sent() []Stats {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]Stats(nil), f.stats...)
}

func (f *fakeBackend) waitSent(t *testing.T, n int) []Stats {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s := f.sent(); len(s) >= n {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d stats sent, want %d", len(f.sent()), n)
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
