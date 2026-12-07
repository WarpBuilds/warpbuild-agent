package buildcache

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

type gateTest struct {
	console   *console
	backend   *fakeBackend
	disk      *fakeDisk
	statsPath string
	stats     *counters
	gate      *gate
	logs      *logs
}

func newGateTest(t *testing.T, disk *fakeDisk, codes ...int) *gateTest {
	t.Helper()
	if disk.dir == "" {
		disk.dir = filepath.Join(t.TempDir(), "mnt")
	}
	gt := &gateTest{
		backend: newFakeBackend(t, codes...), console: newConsole(t), disk: disk, statsPath: filepath.Join(t.TempDir(), statsFile), logs: &logs{},
	}
	gt.restart(t)

	return gt
}

func (gt *gateTest) restart(t *testing.T) {
	t.Helper()
	stats, err := loadCounters(gt.statsPath)
	if err != nil {
		t.Fatal(err)
	}
	gt.stats = stats
	gt.gate = newGate(context.Background(), gt.disk, gt.backend.backend(), stats, filepath.Join(gt.disk.dir, storeDir), gt.console.path, gt.logs)
}

func TestAttachOnce(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{release: make(chan struct{})}, http.StatusOK)

	var wg sync.WaitGroup
	stores := make([]*store.Store, 20)
	errs := make([]error, 20)
	for i := range stores {
		wg.Go(func() { stores[i], errs[i] = gt.gate.Store(context.Background()) })
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if mounts, _ := gt.disk.count(); mounts == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the attach never reached the disk")
		}
	}
	time.Sleep(20 * time.Millisecond)
	close(gt.disk.release)
	wg.Wait()

	for i := range stores {
		if errs[i] != nil || stores[i] == nil || stores[i] != stores[0] {
			t.Fatalf("call %d: %v, %v", i, stores[i], errs[i])
		}
	}
	if n := gt.backend.attachCalls(); n != 1 {
		t.Fatalf("%d attach requests", n)
	}
	if mounts, _ := gt.disk.count(); mounts != 1 {
		t.Fatalf("%d mounts", mounts)
	}
	s, err := readStats(gt.statsPath)
	if err != nil || !s.Attached || s.AttachMS < 20 || s.AttachError != "" {
		t.Fatalf("stats after the attach = %+v, %v", s, err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(gt.console.stats(t)); n != 0 {
		t.Fatalf("an attach that worked sent %d stats before the job ended", n)
	}
}

func TestARefusedRequestReportsBeforeAnyCall(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusForbidden)
	gt.gate.start()
	if sent := gt.console.waitStats(t, 1); !strings.Contains(sent[0].AttachError, "switch_off") {
		t.Fatalf("stats sent at the refusal = %+v", sent[0])
	}
	if _, err := gt.gate.Store(context.Background()); err == nil || !strings.Contains(err.Error(), "switch_off") {
		t.Fatalf("a call after the refusal = %v", err)
	}
	if mounts, _ := gt.disk.count(); mounts != 0 || gt.backend.attachCalls() != 1 {
		t.Fatalf("%d mounts and %d attach requests, want 0 and 1", mounts, gt.backend.attachCalls())
	}
}

func TestStartRequestsWithoutMounting(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusOK)
	gt.gate.start()
	gt.gate.start()
	select {
	case <-gt.gate.requested:
	case <-time.After(5 * time.Second):
		t.Fatal("the attach was never requested")
	}
	time.Sleep(50 * time.Millisecond)
	if mounts, _ := gt.disk.count(); mounts != 0 || gt.backend.attachCalls() != 1 {
		t.Fatalf("%d mounts and %d attach requests before any call, want 0 and 1", mounts, gt.backend.attachCalls())
	}
	if s, err := readStats(gt.statsPath); err != nil || !s.idle() {
		t.Fatalf("stats after the request = %+v, %v; want nothing to report", s, err)
	}
	if st, err := gt.gate.Store(context.Background()); err != nil || st == nil {
		t.Fatalf("Store = %v, %v", st, err)
	}
	if mounts, _ := gt.disk.count(); mounts != 1 || gt.backend.attachCalls() != 1 {
		t.Fatalf("after the first call: %d mounts and %d attach requests, want 1 and 1", mounts, gt.backend.attachCalls())
	}
}

func TestAttachRefused(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusForbidden)
	for range 3 {
		if _, err := gt.gate.Store(context.Background()); err == nil || !strings.Contains(err.Error(), "switch_off") {
			t.Fatalf("Store = %v", err)
		}
	}
	if n := gt.backend.attachCalls(); n != 1 {
		t.Fatalf("a refusal was asked again: %d requests", n)
	}
	if mounts, _ := gt.disk.count(); mounts != 0 {
		t.Fatal("mounted a disk that was refused")
	}
	if s, _ := readStats(gt.statsPath); s.Attached || !strings.Contains(s.AttachError, "switch_off") {
		t.Fatalf("stats = %+v", s)
	}
	if sent := gt.console.waitStats(t, 1); sent[0].Attached || !strings.Contains(sent[0].AttachError, "switch_off") {
		t.Fatalf("stats sent at the refusal = %+v", sent[0])
	}

	gt.restart(t)
	if _, err := gt.gate.Store(context.Background()); err == nil || !strings.Contains(err.Error(), "switch_off") {
		t.Fatalf("after a restart, Store = %v", err)
	}
	if n := gt.backend.attachCalls(); n != 1 {
		t.Fatalf("a restarted cache serve asked again: %d requests", n)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(gt.console.stats(t)); n != 1 {
		t.Fatalf("a restarted cache serve sent the refusal again: %d sends", n)
	}
}

func TestAttachRetriesWhatMayPass(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusOK)
	if _, err := gt.gate.Store(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := gt.backend.attachCalls(); n != 3 {
		t.Fatalf("%d attach requests", n)
	}
}

func TestAttachGivesUp(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusBadGateway)
	gt.gate.requestTimeout = 300 * time.Millisecond
	_, err := gt.gate.Store(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("Store = %v", err)
	}

	gt = newGateTest(t, &fakeDisk{release: make(chan struct{})}, http.StatusOK)
	gt.gate.deviceWait = 100 * time.Millisecond
	_, err = gt.gate.Store(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no new disk appeared") {
		t.Fatalf("Store = %v", err)
	}
	if _, err2 := gt.gate.Store(context.Background()); err2 == nil || err2.Error() != err.Error() {
		t.Fatalf("a second call = %v", err2)
	}
}

func TestCallerStopsWaiting(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{release: make(chan struct{})}, http.StatusOK)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := gt.gate.Store(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Store = %v", err)
	}
	close(gt.disk.release)
	if st, err := gt.gate.Store(context.Background()); err != nil || st == nil {
		t.Fatalf("after the attach: %v, %v", st, err)
	}
}

func TestRestartKeepsTheMountedDisk(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusOK)
	if _, err := gt.gate.Store(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, _ := readStats(gt.statsPath)

	gt.restart(t)
	if st, err := gt.gate.Store(context.Background()); err != nil || st == nil {
		t.Fatalf("after a restart: %v, %v", st, err)
	}
	if n := gt.backend.attachCalls(); n != 1 {
		t.Fatalf("a restart asked to attach again: %d requests", n)
	}
	if after, _ := readStats(gt.statsPath); after != before {
		t.Fatalf("the restart changed the stats: %+v, was %+v", after, before)
	}
}

func TestStoppingFailsLaterCalls(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusOK)
	gt.gate.wait(time.Second)
	if _, err := gt.gate.Store(context.Background()); err == nil {
		t.Fatal("a call after the stop got a store")
	}
	if n := gt.backend.attachCalls(); n != 0 {
		t.Fatalf("stopping attached: %d requests", n)
	}
}

func TestAnAttachInProgressCounts(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{release: make(chan struct{})}, http.StatusOK)
	done := make(chan error, 1)
	go func() {
		_, err := gt.gate.Store(context.Background())
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if mounts, _ := gt.disk.count(); mounts == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the attach never reached the disk")
		}
	}
	if s, _ := readStats(gt.statsPath); s.idle() || s.AttachError != errUnfinished.Error() {
		t.Fatalf("stats during the attach = %+v", s)
	}
	close(gt.disk.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s, _ := readStats(gt.statsPath); !s.Attached || s.AttachError != "" {
		t.Fatalf("stats after the attach = %+v", s)
	}
}

func TestIdle(t *testing.T) {
	for s, want := range map[Stats]bool{
		{}:                             true,
		{Writer: true, TrimDays: 30}:   true,
		{Hits: 1}:                      false,
		{BytesWritten: 1}:              false,
		{AttachMS: 5}:                  false,
		{AttachError: "refused"}:       false,
		{Attached: true}:               false,
		{Misses: 1, EntriesTrimmed: 2}: false,
	} {
		if got := s.idle(); got != want {
			t.Errorf("%+v idle = %v", s, got)
		}
	}
}

func TestUsed(t *testing.T) {
	for s, want := range map[Stats]bool{
		{}: false,
		{Attached: true, AttachMS: 900, Writer: true, TrimDays: 30, EntriesTrimmed: 4}: false,
		{AttachError: "refused"}: false,
		{Hits: 1}:                true,
		{Misses: 1}:              true,
		{BytesRead: 1}:           true,
		{BytesWritten: 1}:        true,
	} {
		if got := s.used(); got != want {
			t.Errorf("%+v used = %v", s, got)
		}
	}
}

func TestADiskFailureIsRecorded(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{}, http.StatusOK)
	st, err := gt.gate.Store(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st.Fail(&fs.PathError{Op: "read", Path: "/mnt/warpbuild-cache/bazel/cas/ab/abc", Err: syscall.EIO})
	st.Fail(&fs.PathError{Op: "open", Path: "/mnt/warpbuild-cache/bazel/tmp/cas-1", Err: syscall.EROFS})

	s, err := readStats(gt.statsPath)
	want := "the cache disk failed: read /mnt/warpbuild-cache/bazel/cas/ab/abc: input/output error"
	if err != nil || !s.Attached || s.AttachError != want {
		t.Fatalf("stats = %+v, %v; want attach_error %q", s, err, want)
	}
	if !strings.Contains(gt.logs.String(), "the cache is off for the rest of the job") {
		t.Fatalf("logs:\n%s", gt.logs)
	}
	gt.restart(t)
	if _, err := gt.gate.Store(context.Background()); err == nil || err.Error() != want {
		t.Fatalf("after a restart, Store = %v", err)
	}
}
