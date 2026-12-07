package buildcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const otherRC = "build --jobs=8\n"

var used = Stats{Attached: true, AttachMS: 1200, Hits: 3, Misses: 4, BytesRead: 50, BytesWritten: 60}

type finishTest struct {
	backend *fakeBackend
	opts    Options
	disk    *fakeDisk
	trim    trimFunc
	aged    map[int][]string
}

func newFinishTest(t *testing.T, write string, stats Stats) *finishTest {
	t.Helper()
	t.Setenv("MAINPID", "")
	t.Setenv("SERVICE_RESULT", "")
	ft := &finishTest{backend: newFakeBackend(t, http.StatusOK), trim: store.Trim, aged: map[int][]string{}}
	ft.opts = plainOptions(t, ft.backend)
	dir := filepath.Dir(ft.opts.RunDir)
	ft.opts.EnvFile = filepath.Join(dir, "bazel-cache.env")
	ft.opts.Bazelrc = filepath.Join(dir, "bazel.bazelrc")
	ft.disk = &fakeDisk{dir: ft.opts.MountDir, mounted: true, full: 0.5}

	st, err := store.Open(filepath.Join(ft.opts.MountDir, storeDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, days := range []int{31, 31, 29, 29, 3, 3} {
		data := []byte{byte(i)}
		if _, err := st.Put(digest.Of(data), data); err != nil {
			t.Fatal(err)
		}
		h := digest.Of(data).HashString()
		p := filepath.Join(ft.opts.MountDir, storeDir, "cas", h[:2], h)
		when := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
		ft.aged[days] = append(ft.aged[days], p)
	}
	if err := os.MkdirAll(ft.opts.RunDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeStats(filepath.Join(ft.opts.RunDir, statsFile), stats); err != nil {
		t.Fatal(err)
	}
	if write != "" {
		if err := os.WriteFile(ft.opts.EnvFile, []byte("WRITE="+write+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rc := otherRC + blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:40000\n" + blockEnd + "\ntest --test_output=errors\n"
	if err := os.WriteFile(ft.opts.Bazelrc, []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}

	return ft
}

func (ft *finishTest) reported(t *testing.T) []Stats {
	t.Helper()

	return (&console{path: ft.opts.Console}).stats(t)
}

func (ft *finishTest) run(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := finish(ctx, ft.opts, ft.disk, ft.trim, &logs{}); err != nil {
		t.Fatal(err)
	}
}

func (ft *finishTest) left(t *testing.T) []int {
	t.Helper()
	var ages []int
	for _, days := range []int{31, 29, 3} {
		n := 0
		for _, p := range ft.aged[days] {
			if exists(t, p) {
				n++
			}
		}
		if n == len(ft.aged[days]) {
			ages = append(ages, days)
		} else if n != 0 {
			t.Fatalf("one entry %d days old was trimmed and the other was not", days)
		}
	}

	return ages
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	return err == nil
}

func TestFinishWriter(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	ft.run(t, context.Background())

	if left := ft.left(t); !slices.Equal(left, []int{29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
	before := used
	before.Writer, before.TrimDays = true, 30
	after := before
	after.EntriesTrimmed = 2
	if sent := ft.reported(t); len(sent) != 2 || sent[0] != before || sent[1] != after {
		t.Fatalf("sent %+v, want the stats before the trim, then with its count: %+v", sent, after)
	}
	if got, _ := readStats(filepath.Join(ft.opts.RunDir, statsFile)); got != after {
		t.Fatalf("stats file = %+v", got)
	}
	if rc, _ := os.ReadFile(ft.opts.Bazelrc); string(rc) != otherRC+"test --test_output=errors\n" {
		t.Fatalf("bazelrc = %q", rc)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestTrimDays(t *testing.T) {
	for full, want := range map[float64]int64{0: 30, 0.5: 30, 0.85: 30, 0.851: 7, 0.95: 7, 0.951: 1, 1: 1} {
		if got := trimDays(full); got != want {
			t.Errorf("trimDays(%v) = %d, want %d", full, got, want)
		}
	}
}

func TestFinishTrimsMoreOfAFullDisk(t *testing.T) {
	for _, tc := range []struct {
		full    float64
		days    int64
		trimmed int64
		left    []int
	}{
		{full: 0.80, days: 30, trimmed: 2, left: []int{29, 3}},
		{full: 0.90, days: 7, trimmed: 4, left: []int{3}},
		{full: 0.97, days: 1, trimmed: 6, left: nil},
	} {
		ft := newFinishTest(t, "true", used)
		ft.disk.full = tc.full
		ft.run(t, context.Background())

		if left := ft.left(t); !slices.Equal(left, tc.left) {
			t.Fatalf("%v full: left entries %v days old", tc.full, left)
		}
		sent := ft.reported(t)
		if len(sent) != 2 || sent[0].TrimDays != tc.days || sent[1].TrimDays != tc.days || sent[1].EntriesTrimmed != tc.trimmed {
			t.Fatalf("%v full: sent %+v", tc.full, sent)
		}
	}
}

func TestFinishReader(t *testing.T) {
	for _, write := range []string{"false", ""} {
		ft := newFinishTest(t, write, used)
		ft.run(t, context.Background())
		if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
			t.Fatalf("WRITE=%q: left entries %v days old", write, left)
		}
		if sent := ft.reported(t); len(sent) != 1 || sent[0] != used {
			t.Fatalf("WRITE=%q: sent %+v", write, sent)
		}
	}
}

func TestFinishWriterThatMadeNoCalls(t *testing.T) {
	unused := Stats{Attached: true, AttachMS: 900}
	ft := newFinishTest(t, "true", unused)
	ft.run(t, context.Background())

	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
	want := unused
	want.Writer = true
	if sent := ft.reported(t); len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %+v, want %+v", sent, want)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestFinishSendsNothingForAnIdleJob(t *testing.T) {
	for _, write := range []string{"true", "false"} {
		ft := newFinishTest(t, write, Stats{})
		ft.disk.mounted = false
		if err := os.RemoveAll(ft.opts.MountDir); err != nil {
			t.Fatal(err)
		}
		ft.run(t, context.Background())
		if sent := ft.reported(t); len(sent) != 0 {
			t.Fatalf("WRITE=%s: sent %+v for a job that never used the cache", write, sent)
		}
	}
}

func TestFinishSendsAJobStoppedDuringTheAttach(t *testing.T) {
	ft := newFinishTest(t, "false", Stats{AttachError: errUnfinished.Error()})
	ft.run(t, context.Background())
	if sent := ft.reported(t); len(sent) != 1 || sent[0].AttachError != errUnfinished.Error() {
		t.Fatalf("sent %+v", sent)
	}
}

func TestFinishLeavesACrashedServeAlone(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	t.Setenv("SERVICE_RESULT", "exit-code")
	rc, _ := os.ReadFile(ft.opts.Bazelrc)
	ft.run(t, context.Background())
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("trimmed before a restart: left %v", left)
	}
	if sent := ft.reported(t); len(sent) != 0 {
		t.Fatalf("sent %+v before a restart", sent)
	}
	if now, _ := os.ReadFile(ft.opts.Bazelrc); string(now) != string(rc) {
		t.Fatalf("bazelrc changed before a restart: %q", now)
	}
	if _, unmounts := ft.disk.count(); unmounts != 0 {
		t.Fatal("unmounted the disk before a restart")
	}
}

func TestFinishStopsServe(t *testing.T) {
	ft := newFinishTest(t, "false", used)
	serve := exec.Command("sleep", "30")
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = serve.Wait()
		close(exited)
	}()
	t.Setenv("MAINPID", strconv.Itoa(serve.Process.Pid))
	t.Setenv("SERVICE_RESULT", "success")

	started := time.Now()
	ft.run(t, context.Background())
	select {
	case <-exited:
	default:
		t.Fatal("cache serve is still running")
	}
	if time.Since(started) > serveStop {
		t.Fatal("waited too long for cache serve to stop")
	}
	if sent := ft.reported(t); len(sent) != 1 {
		t.Fatalf("sent %+v", sent)
	}
}

func TestFinishSendsAgainWhenTheFirstSendFailed(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	prev, fails := openConsole, 1
	openConsole = func(path string) (io.WriteCloser, error) {
		if fails > 0 {
			fails--
			return nil, errors.New("the console is gone")
		}
		return prev(path)
	}
	t.Cleanup(func() { openConsole = prev })
	for _, p := range ft.aged[31] {
		if err := os.Chtimes(p, time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	ft.run(t, context.Background())
	if sent := ft.reported(t); len(sent) != 1 || sent[0].EntriesTrimmed != 0 || !sent[0].Writer {
		t.Fatalf("sent %+v", sent)
	}
}

var lostRead = &fs.PathError{Op: "read", Path: "/mnt/warpbuild-cache/bazel/cas/ab/abc", Err: syscall.EIO}

func TestFinishAfterTheDiskFailed(t *testing.T) {
	failed := used
	failed.AttachError = fmt.Errorf("%w: %w", store.ErrDiskFailed, lostRead).Error()
	ft := newFinishTest(t, "true", failed)
	ft.trim = func(context.Context, string, time.Time) (int64, bool, error) {
		t.Fatal("trimmed a failed disk")
		return 0, false, nil
	}
	ft.disk.unmountErr = &fs.PathError{Op: "umount", Path: ft.opts.MountDir, Err: syscall.EIO}

	err := finish(context.Background(), ft.opts, ft.disk, ft.trim, &logs{})

	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("finish = %v; want the unmount's error", err)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
	want := failed
	want.Writer = true
	if sent := ft.reported(t); len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %+v, want %+v", sent, want)
	}
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
}

func TestFinishWhenTheTrimFindsTheDiskFailed(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	lost := fmt.Errorf("%w: %w", store.ErrDiskFailed, &fs.PathError{Op: "lstat", Path: "/mnt/warpbuild-cache/bazel/ac/00/00ab", Err: syscall.EIO})
	ft.trim = func(context.Context, string, time.Time) (int64, bool, error) { return 2, false, lost }
	ft.run(t, context.Background())

	sent := ft.reported(t)
	if len(sent) != 2 || sent[0].AttachError != "" || sent[1].AttachError != lost.Error() || sent[1].EntriesTrimmed != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestFinishToldToStop(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ft.run(t, ctx)
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("trimmed after being told to stop: left %v", left)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestFinishNeedsNoSettings(t *testing.T) {
	ft := newFinishTest(t, "true", used)
	ft.opts.Backend = Backend{}
	ft.run(t, context.Background())
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
	if sent := ft.reported(t); len(sent) != 2 || sent[1].EntriesTrimmed != 2 {
		t.Fatalf("reported %+v without the agent's settings, want the stats before and after the trim", sent)
	}
}

func TestRemoveBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bazel.bazelrc")
	for name, tc := range map[string]struct{ in, want string }{
		"block in the middle": {otherRC + blockBegin + "\nx\n" + blockEnd + "\ntest -c\n", otherRC + "test -c\n"},
		"no block":            {otherRC, otherRC},
		"only the block":      {blockBegin + "\nx\n" + blockEnd + "\n", ""},
		"no end":              {otherRC + blockBegin + "\nx\n", otherRC},
		"no trailing newline": {otherRC + blockBegin + "\nx\n" + blockEnd, otherRC},
	} {
		if err := os.WriteFile(path, []byte(tc.in), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := removeBlock(path); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	if err := removeBlock(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("a missing bazelrc: %v", err)
	}
}

func TestAddBlock(t *testing.T) {
	block := blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:4100\ncommon --experimental_remote_cache_eviction_retries=5\n" + blockEnd + "\n"
	dir := t.TempDir()
	for name, tc := range map[string]struct{ in, want string }{
		"missing":             {"", block},
		"no block":            {otherRC, otherRC + block},
		"no trailing newline": {"build -c opt", "build -c opt\n" + block},
		"an older block":      {otherRC + blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:9\n" + blockEnd + "\ntest -c\n", otherRC + "test -c\n" + block},
		"the same block":      {otherRC + block, otherRC + block},
	} {
		path := filepath.Join(dir, name)
		if name != "missing" {
			if err := os.WriteFile(path, []byte(tc.in), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := addBlock(path, 4100); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, _ := os.ReadFile(path); string(got) != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
