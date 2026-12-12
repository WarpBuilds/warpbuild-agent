package buildcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const otherRC = "build --jobs=8\n"

var used = Stats{Attached: true, AttachMS: 1200, Hits: 3, Misses: 4, BytesRead: 50, BytesWritten: 60}

type finishTest struct {
	opts    Options
	disk    *fakeDisk
	trim    trimFunc
	reports *reports
	pid     int
	result  string
	aged    map[int][]string
}

func newFinishTest(t *testing.T, writer bool, stats Stats) *finishTest {
	t.Helper()
	ft := &finishTest{opts: plainOptions(t), trim: store.TrimAll, reports: &reports{}, aged: map[int][]string{}}
	ft.opts.Writer = writer
	ft.disk = &fakeDisk{dir: ft.opts.MountDir, mounted: true, full: 0.5}

	st, err := store.Open(filepath.Join(ft.opts.MountDir, store.BazelDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, days := range []int{31, 31, 29, 29, 3, 3} {
		data := []byte{byte(i)}
		if _, err := st.Put(digest.Of(data), data); err != nil {
			t.Fatal(err)
		}
		h := digest.Of(data).HashString()
		p := filepath.Join(ft.opts.MountDir, store.BazelDir, "cas", h[:2], h)
		when := ft.agedBy(days)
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
	rc := otherRC + blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:40000\n" + blockEnd + "\ntest --test_output=errors\n"
	if err := os.WriteFile(ft.opts.Bazelrc, []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}

	return ft
}

func (ft *finishTest) agedBy(days int) time.Time {
	return time.Now().Add(-time.Duration(days) * 24 * time.Hour)
}

func (ft *finishTest) finish(ctx context.Context) error {
	f := finisher{opts: ft.opts, disk: ft.disk, trim: ft.trim, report: ft.reports.send, log: &logs{}}

	return f.finish(ctx, ft.pid, ft.result)
}

func (ft *finishTest) run(t *testing.T) {
	t.Helper()
	if err := ft.finish(t.Context()); err != nil {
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

func TestShutdownFitsTheBudget(t *testing.T) {
	if stopGrace+attachDrain >= serveStop {
		t.Errorf("cache serve takes up to %s to stop, and cache finish kills it after %s", stopGrace+attachDrain, serveStop)
	}
	if serveStop+afterTrim >= finishBudget {
		t.Errorf("stopping serve (%s) and the steps after the trim (%s) leave no time to trim in %s", serveStop, afterTrim, finishBudget)
	}
	script, err := os.ReadFile("../../tools/addons/bazel_cache_setup_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^TimeoutStopSec=(\d+)$`).FindSubmatch(script)
	if m == nil {
		t.Fatal("the unit sets no TimeoutStopSec")
	}
	if sec, _ := strconv.Atoi(string(m[1])); finishBudget+afterTrim > time.Duration(sec)*time.Second {
		t.Errorf("cache finish may run %s, its budget and the unmount after it, past TimeoutStopSec=%ss", finishBudget+afterTrim, m[1])
	}
}

func TestFinishWriter(t *testing.T) {
	ft := newFinishTest(t, true, used)
	ft.run(t)

	if left := ft.left(t); !slices.Equal(left, []int{29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
	before := used
	before.Writer, before.TrimDays = true, 30
	after := before
	after.EntriesTrimmed = 2
	if sent := ft.reports.all(); len(sent) != 2 || sent[0] != before || sent[1] != after {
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
		t.Run(fmt.Sprint(tc.full), func(t *testing.T) {
			ft := newFinishTest(t, true, used)
			ft.disk.full = tc.full
			ft.run(t)

			if left := ft.left(t); !slices.Equal(left, tc.left) {
				t.Fatalf("left entries %v days old", left)
			}
			sent := ft.reports.all()
			if len(sent) != 2 || sent[0].TrimDays != tc.days || sent[1].TrimDays != tc.days || sent[1].EntriesTrimmed != tc.trimmed {
				t.Fatalf("sent %+v", sent)
			}
		})
	}
}

func TestFinishReader(t *testing.T) {
	ft := newFinishTest(t, false, used)
	ft.run(t)
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
	if sent := ft.reports.all(); len(sent) != 1 || sent[0] != used {
		t.Fatalf("sent %+v", sent)
	}
}

func TestFinishWriterThatMadeNoCalls(t *testing.T) {
	unused := Stats{Attached: true, AttachMS: 900}
	ft := newFinishTest(t, true, unused)
	ft.run(t)

	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
	want := unused
	want.Writer = true
	if sent := ft.reports.all(); len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %+v, want %+v", sent, want)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestFinishSendsNothingForAnIdleJob(t *testing.T) {
	for _, writer := range []bool{true, false} {
		t.Run(fmt.Sprint("writer ", writer), func(t *testing.T) {
			ft := newFinishTest(t, writer, Stats{})
			ft.disk.mounted = false
			if err := os.RemoveAll(ft.opts.MountDir); err != nil {
				t.Fatal(err)
			}
			ft.run(t)
			if sent := ft.reports.all(); len(sent) != 0 {
				t.Fatalf("sent %+v for a job that never used the cache", sent)
			}
		})
	}
}

func TestFinishSendsAJobStoppedDuringTheAttach(t *testing.T) {
	ft := newFinishTest(t, false, Stats{AttachError: unfinished})
	ft.run(t)
	if sent := ft.reports.all(); len(sent) != 1 || sent[0].AttachError != unfinished {
		t.Fatalf("sent %+v", sent)
	}
}

func TestFinishLeavesACrashedServeAlone(t *testing.T) {
	ft := newFinishTest(t, true, used)
	ft.result = "exit-code"
	rc, _ := os.ReadFile(ft.opts.Bazelrc)
	ft.run(t)
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("trimmed before a restart: left %v", left)
	}
	if sent := ft.reports.all(); len(sent) != 0 {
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
	ft := newFinishTest(t, false, used)
	serve := exec.Command("sleep", "30")
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = serve.Wait()
		close(exited)
	}()
	ft.pid, ft.result = serve.Process.Pid, "success"

	started := time.Now()
	ft.run(t)
	select {
	case <-exited:
	default:
		t.Fatal("cache serve is still running")
	}
	if time.Since(started) > serveStop {
		t.Fatal("waited too long for cache serve to stop")
	}
	if sent := ft.reports.all(); len(sent) != 1 {
		t.Fatalf("sent %+v", sent)
	}
}

func TestStopProcessWaitsForTheServeItKills(t *testing.T) {
	serve := exec.Command("sh", "-c", "trap '' TERM; echo ignoring TERM; exec sleep 30")
	out, err := serve.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill() })
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	go func() { _ = serve.Wait() }()

	const grace = 100 * time.Millisecond
	started := time.Now()
	err = stopProcess(t.Context(), serve.Process.Pid, grace)

	if err == nil || !strings.Contains(err.Error(), "killed it") {
		t.Fatalf("stopProcess = %v", err)
	}
	if waited := time.Since(started); waited < grace {
		t.Fatalf("killed cache serve after %s, before its %s to stop", waited, grace)
	}
	if p, err := os.FindProcess(serve.Process.Pid); err == nil && p.Signal(syscall.Signal(0)) == nil {
		t.Fatal("stopProcess returned before the cache serve it killed exited, so the unmount would find the disk busy")
	}
}

func TestFinishSendsAgainWhenTheFirstSendFailed(t *testing.T) {
	ft := newFinishTest(t, true, used)
	ft.reports.fail = 1
	for _, p := range ft.aged[31] {
		if err := os.Chtimes(p, time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	ft.run(t)
	if sent := ft.reports.all(); len(sent) != 1 || sent[0].EntriesTrimmed != 0 || !sent[0].Writer {
		t.Fatalf("sent %+v", sent)
	}
}

var lostRead = &fs.PathError{Op: "read", Path: "/mnt/warpbuild-cache/bazel/cas/ab/abc", Err: syscall.EIO}

func TestFinishAfterTheDiskFailed(t *testing.T) {
	failed := used
	failed.AttachError = fmt.Errorf("%w: %w", store.ErrDiskFailed, lostRead).Error()
	ft := newFinishTest(t, true, failed)
	ft.trim = func(context.Context, string, time.Time) (int64, error) {
		t.Fatal("trimmed a failed disk")
		return 0, nil
	}
	ft.disk.unmountErr = &fs.PathError{Op: "umount", Path: ft.opts.MountDir, Err: syscall.EIO}

	err := ft.finish(t.Context())

	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("finish = %v; want the unmount's error", err)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 || ft.disk.renews != 0 {
		t.Fatalf("%d unmounts and %d renews; a disk that failed is not formatted, since its layers may only have been late", unmounts, ft.disk.renews)
	}
	want := failed
	want.Writer = true
	if sent := ft.reports.all(); len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %+v, want %+v", sent, want)
	}
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("left entries %v days old", left)
	}
}

func TestFinishWhenTheTrimFindsTheDiskFailed(t *testing.T) {
	ft := newFinishTest(t, true, used)
	lost := fmt.Errorf("%w: %w", store.ErrDiskFailed, &fs.PathError{Op: "lstat", Path: "/mnt/warpbuild-cache/bazel/ac/00/00ab", Err: syscall.EIO})
	ft.trim = func(context.Context, string, time.Time) (int64, error) { return 2, lost }
	ft.run(t)

	sent := ft.reports.all()
	if len(sent) != 2 || sent[0].AttachError != "" || sent[1].AttachError != lost.Error() || sent[1].EntriesTrimmed != 2 {
		t.Fatalf("sent %+v", sent)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
}

func TestFinishUnmountsWhenTheTrimHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ft := newFinishTest(t, true, used)
		release := make(chan struct{})
		defer close(release)
		// As removing a folder of a million planted files does, whatever the context says.
		ft.trim = func(context.Context, string, time.Time) (int64, error) {
			<-release
			return 0, nil
		}
		started := time.Now()
		if err := ft.finish(t.Context()); err != nil {
			t.Fatal(err)
		}
		if took, want := time.Since(started), finishBudget-afterTrim+trimGrace; took != want {
			t.Fatalf("finish took %s with a trim that hangs, want %s", took, want)
		}
		if _, unmounts := ft.disk.count(); unmounts != 1 {
			t.Fatalf("%d unmounts", unmounts)
		}
	})
}

func TestFinishToldToStop(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	ft := newFinishTest(t, true, used)
	serve := exec.Command("sh", "-c", "trap 'sleep 0.3; exit 0' TERM; echo ready; while :; do sleep 0.05; done")
	out, err := serve.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill() })
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- serve.Wait() }()
	ft.pid, ft.result = serve.Process.Pid, "success"

	if err := ft.finish(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("cache serve was not given its time to stop: %v", err)
	}
	if left := ft.left(t); !slices.Equal(left, []int{31, 29, 3}) {
		t.Fatalf("trimmed after being told to stop: left %v", left)
	}
	if _, unmounts := ft.disk.count(); unmounts != 1 {
		t.Fatalf("%d unmounts", unmounts)
	}
	if ft.disk.unmountCtxErr != nil || ft.disk.unmountDeadline.IsZero() {
		t.Fatalf("unmounted on a context that was done (%v) or had no deadline (%v)", ft.disk.unmountCtxErr, ft.disk.unmountDeadline)
	}
}

func TestFinishLeavesTheUnmountItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ft := newFinishTest(t, true, used)
		started := time.Now()
		var trimEnded time.Duration
		ft.trim = func(ctx context.Context, _ string, _ time.Time) (int64, error) {
			<-ctx.Done()
			trimEnded = time.Since(started)
			time.Sleep(trimGrace / 2)

			return 0, ctx.Err()
		}
		if err := ft.finish(t.Context()); err != nil {
			t.Fatal(err)
		}
		if trimEnded != finishBudget-afterTrim {
			t.Fatalf("the trim was stopped after %s, want %s", trimEnded, finishBudget-afterTrim)
		}
		if ft.disk.unmountCtxErr != nil || time.Until(ft.disk.unmountDeadline) != afterTrim {
			t.Fatalf("with the budget spent, the unmount got a context that was done (%v) or %s, want %s",
				ft.disk.unmountCtxErr, time.Until(ft.disk.unmountDeadline), afterTrim)
		}
	})
}

func TestRemoveBlock(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"block in the middle": {otherRC + blockBegin + "\nx\n" + blockEnd + "\ntest -c\n", otherRC + "test -c\n"},
		"no block":            {otherRC, otherRC},
		"only the block":      {blockBegin + "\nx\n" + blockEnd + "\n", ""},
		"no end":              {otherRC + blockBegin + "\nx\n", otherRC},
		"no trailing newline": {otherRC + blockBegin + "\nx\n" + blockEnd, otherRC},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bazel.bazelrc")
			if err := os.WriteFile(path, []byte(tc.in), 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := removeBlock(path); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(path); string(got) != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
			if after, err := os.Stat(path); err != nil || (tc.in != tc.want && os.SameFile(before, after)) {
				t.Fatalf("rewrote the bazelrc in place, where Bazel can read it half written: %v", err)
			}
		})
	}
	if err := removeBlock(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("a missing bazelrc: %v", err)
	}
}

func TestAddBlock(t *testing.T) {
	block := rcBlock("4100")
	for name, tc := range map[string]struct{ in, want string }{
		"missing":             {"", block},
		"no block":            {otherRC, otherRC + block},
		"no trailing newline": {"build -c opt", "build -c opt\n" + block},
		"an older block":      {otherRC + blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:9\n" + blockEnd + "\ntest -c\n", otherRC + "test -c\n" + block},
		"the same block":      {otherRC + block, otherRC + block},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bazel.bazelrc")
			if name != "missing" {
				if err := os.WriteFile(path, []byte(tc.in), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := addBlock(path, 4100); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(path); string(got) != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}
