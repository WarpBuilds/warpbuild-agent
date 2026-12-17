package buildcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

type gateTest struct {
	reports   *reports
	disk      *fakeDisk
	statsPath string
	stats     *counters
	gate      *gate
	logs      *logs
}

func newGateTest(t *testing.T, disk *fakeDisk) *gateTest {
	t.Helper()
	if disk.dir == "" {
		disk.dir = filepath.Join(t.TempDir(), "mnt")
	}
	gt := &gateTest{reports: &reports{}, disk: disk, statsPath: filepath.Join(t.TempDir(), statsFile), logs: &logs{}}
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
	gt.gate = newGate(t.Context(), gt.disk, stats, gt.disk.dir, gt.reports.send, gt.logs)
}

func TestAttachOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{release: make(chan struct{})})

		var wg sync.WaitGroup
		stores := make([]*store.Store, 20)
		errs := make([]error, 20)
		for i := range stores {
			wg.Go(func() { stores[i], errs[i] = gt.gate.Store(t.Context()) })
		}
		synctest.Wait()
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("%d mounts while the disk is awaited", mounts)
		}
		time.Sleep(20 * time.Millisecond)
		close(gt.disk.release)
		wg.Wait()

		for i := range stores {
			if errs[i] != nil || stores[i] == nil || stores[i] != stores[0] {
				t.Fatalf("call %d: %v, %v", i, stores[i], errs[i])
			}
		}
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("%d mounts", mounts)
		}
		s, err := readStats(gt.statsPath)
		if err != nil || !s.Attached || s.AttachMS != 20 || s.AttachError != "" {
			t.Fatalf("stats after the attach = %+v, %v", s, err)
		}
		synctest.Wait()
		if n := len(gt.reports.all()); n != 0 {
			t.Fatalf("an attach that worked sent %d stats before the job ended", n)
		}
	})
}

func TestNothingIsMountedBeforeTheFirstCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{})
		synctest.Wait()
		if mounts, _ := gt.disk.count(); mounts != 0 {
			t.Fatalf("%d mounts before any call", mounts)
		}
		if s, err := readStats(gt.statsPath); err != nil || !s.idle() {
			t.Fatalf("stats before any call = %+v, %v; want nothing to report", s, err)
		}
		if st, err := gt.gate.Store(t.Context()); err != nil || st == nil {
			t.Fatalf("Store = %v, %v", st, err)
		}
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("%d mounts after the first call", mounts)
		}
	})
}

func TestAFailedAttachIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{err: errors.New("not the cache disk")})
		for range 3 {
			if _, err := gt.gate.Store(t.Context()); err == nil || !strings.Contains(err.Error(), "not the cache disk") {
				t.Fatalf("Store = %v", err)
			}
		}
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("a failed mount was tried again: %d mounts", mounts)
		}
		if s, _ := readStats(gt.statsPath); s.Attached || !strings.Contains(s.AttachError, "not the cache disk") {
			t.Fatalf("stats = %+v", s)
		}
		synctest.Wait()
		if sent := gt.reports.all(); len(sent) != 1 || sent[0].Attached || !strings.Contains(sent[0].AttachError, "not the cache disk") {
			t.Fatalf("stats sent at the failure = %+v", sent)
		}

		gt.restart(t)
		if _, err := gt.gate.Store(t.Context()); err == nil || !strings.Contains(err.Error(), "not the cache disk") {
			t.Fatalf("after a restart, Store = %v", err)
		}
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("a restarted cache serve mounted again: %d mounts", mounts)
		}
		synctest.Wait()
		if n := len(gt.reports.all()); n != 1 {
			t.Fatalf("a restarted cache serve sent the failure again: %d sends", n)
		}
	})
}

func TestAttachGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{release: make(chan struct{})})
		started := time.Now()
		_, err := gt.gate.Store(t.Context())
		if err == nil || !strings.Contains(err.Error(), "no new disk appeared") {
			t.Fatalf("Store = %v", err)
		}
		if waited := time.Since(started); waited != deviceWait {
			t.Fatalf("gave up after %s, want %s", waited, deviceWait)
		}
		if _, err2 := gt.gate.Store(t.Context()); err2 == nil || err2.Error() != err.Error() {
			t.Fatalf("a second call = %v", err2)
		}
	})
}

func TestCallerStopsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{release: make(chan struct{})})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if _, err := gt.gate.Store(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Store = %v", err)
		}
		close(gt.disk.release)
		if st, err := gt.gate.Store(t.Context()); err != nil || st == nil {
			t.Fatalf("after the attach: %v, %v", st, err)
		}
	})
}

func TestRestartKeepsTheMountedDisk(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{})
	if _, err := gt.gate.Store(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, _ := readStats(gt.statsPath)

	gt.restart(t)
	if st, err := gt.gate.Store(t.Context()); err != nil || st == nil {
		t.Fatalf("after a restart: %v, %v", st, err)
	}
	if mounts, _ := gt.disk.count(); mounts != 1 {
		t.Fatalf("a restart mounted again: %d mounts", mounts)
	}
	if after, _ := readStats(gt.statsPath); after != before {
		t.Fatalf("the restart changed the stats: %+v, was %+v", after, before)
	}
}

func TestARestartReusesAMountedDisk(t *testing.T) {
	for name, recorded := range map[string]string{
		"unfinished attach": unfinished,
		"failed attach":     "the cache disk is not attached: mkdir /mnt/warpbuild-cache/bazel: permission denied",
		"failed disk":       "the cache disk failed: read /mnt/warpbuild-cache/bazel/cas/ab/abc: input/output error",
	} {
		for _, mounted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, mounted %v", name, mounted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					gt := newGateTest(t, &fakeDisk{mounted: mounted})
					before := Stats{AttachMS: 700, AttachError: recorded}
					if err := writeStats(gt.statsPath, before); err != nil {
						t.Fatal(err)
					}
					gt.restart(t)

					st, err := gt.gate.Store(t.Context())
					synctest.Wait()

					reuses := mounted && recorded == unfinished
					want := before
					if reuses {
						want.Attached, want.AttachError = true, ""
					}
					switch after, _ := readStats(gt.statsPath); {
					case reuses && (err != nil || st == nil):
						t.Fatalf("a restart did not reuse the disk left mounted mid-attach: %v", err)
					case !reuses && (err == nil || err.Error() != recorded):
						t.Fatalf("Store = %v, want the recorded failure to stand", err)
					case after != want:
						t.Fatalf("stats after the restart = %+v, want %+v", after, want)
					}
					if mounts, _ := gt.disk.count(); mounts != 0 {
						t.Fatalf("a restart mounted the disk: %d mounts", mounts)
					}
					if sent := gt.reports.all(); len(sent) != 0 {
						t.Fatalf("a restart sent %+v", sent)
					}
				})
			})
		}
	}
}

func TestStoppingFailsLaterCalls(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{})
	gt.gate.wait(time.Second)
	if _, err := gt.gate.Store(t.Context()); err == nil {
		t.Fatal("a call after the stop got a store")
	}
	if mounts, _ := gt.disk.count(); mounts != 0 {
		t.Fatalf("stopping mounted the disk: %d mounts", mounts)
	}
}

func TestAnAttachInProgressCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gt := newGateTest(t, &fakeDisk{release: make(chan struct{})})
		done := make(chan error, 1)
		go func() {
			_, err := gt.gate.Store(t.Context())
			done <- err
		}()
		synctest.Wait()
		if mounts, _ := gt.disk.count(); mounts != 1 {
			t.Fatalf("the attach never reached the disk: %d mounts", mounts)
		}
		if s, _ := readStats(gt.statsPath); s.idle() || s.AttachError != unfinished {
			t.Fatalf("stats during the attach = %+v", s)
		}
		close(gt.disk.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if s, _ := readStats(gt.statsPath); !s.Attached || s.AttachError != "" {
			t.Fatalf("stats after the attach = %+v", s)
		}
	})
}

func TestIdle(t *testing.T) {
	for s, want := range map[Stats]bool{
		{}:                             true,
		{Writer: true, TrimDays: 30}:   true,
		{Hits: 1}:                      false,
		{BytesWritten: 1}:              false,
		{AttachMS: 5}:                  false,
		{AttachError: "timeout"}:       false,
		{Attached: true}:               false,
		{Misses: 1, EntriesTrimmed: 2}: false,
		{Tools: ToolStats{Turbo: Counts{Misses: 1}}}: false,
		{Tools: ToolStats{Nx: Counts{Misses: 1}}}:    false,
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
		{AttachError: "timeout"}: false,
		{Hits: 1}:                true,
		{Misses: 1}:              true,
		{BytesRead: 1}:           true,
		{BytesWritten: 1}:        true,
		{Tools: ToolStats{Turbo: Counts{Hits: 1}}}:         true,
		{Tools: ToolStats{Turbo: Counts{Misses: 1}}}:       true,
		{Tools: ToolStats{Turbo: Counts{BytesRead: 1}}}:    true,
		{Tools: ToolStats{Turbo: Counts{BytesWritten: 1}}}: true,
		{Tools: ToolStats{Nx: Counts{Hits: 1}}}:            true,
		{Tools: ToolStats{Nx: Counts{BytesWritten: 1}}}:    true,
	} {
		if got := s.used(); got != want {
			t.Errorf("%+v used = %v", s, got)
		}
	}
}

func TestADiskFailureIsRecorded(t *testing.T) {
	gt := newGateTest(t, &fakeDisk{})
	st, err := gt.gate.Store(t.Context())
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
	if _, err := gt.gate.Store(t.Context()); err == nil || err.Error() != want {
		t.Fatalf("after a restart, Store = %v", err)
	}
}

// An earlier job, root in its VM, saved a disk whose store folder is a link to a folder of the next VM.
func plantedDisk(t *testing.T, disk *fakeDisk) (outside string) {
	t.Helper()
	disk.dir = filepath.Join(t.TempDir(), "mnt")
	outside = filepath.Join(t.TempDir(), "tmp", "in-use")
	for _, dir := range []string{disk.dir, filepath.Dir(outside)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, []byte("the job's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(filepath.Dir(outside)), filepath.Join(disk.dir, store.BazelDir)); err != nil {
		t.Fatal(err)
	}

	return outside
}

func TestAttachMakesADiskAgainWhenTheStoreCannotOpen(t *testing.T) {
	disk := &fakeDisk{}
	outside := plantedDisk(t, disk)
	gt := newGateTest(t, disk)

	st, err := gt.gate.Store(t.Context())

	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, outside) {
		t.Fatal("the attach removed a file that is not on the cache disk")
	}
	if info, err := os.Lstat(filepath.Join(disk.dir, store.BazelDir)); err != nil || !info.IsDir() {
		t.Fatalf("the store folder after the attach: %v, %v", info, err)
	}
	if mounts, _ := disk.count(); mounts != 2 || disk.renews != 1 {
		t.Fatalf("%d mounts and %d renews, want the disk made again once", mounts, disk.renews)
	}
	data := []byte("a blob")
	if stored, err := st.Put(digest.Of(data), data); err != nil || !stored {
		t.Fatalf("Put on the disk made again = %v, %v", stored, err)
	}
	if s, err := readStats(gt.statsPath); err != nil || !s.Attached || s.AttachError != "" {
		t.Fatalf("stats = %+v, %v", s, err)
	}
	if !strings.Contains(gt.logs.String(), "is not a folder; making the cache disk again, empty") {
		t.Fatalf("logs:\n%s", gt.logs)
	}
}

func TestAnAttachThatCannotMakeTheDiskAgainFails(t *testing.T) {
	disk := &fakeDisk{renewErr: errors.New("mkfs.ext4: exit status 1")}
	outside := plantedDisk(t, disk)
	gt := newGateTest(t, disk)

	_, err := gt.gate.Store(t.Context())

	want := "the cache disk is not attached: mkfs.ext4: exit status 1"
	if err == nil || err.Error() != want {
		t.Fatalf("Store = %v, want %q", err, want)
	}
	if !exists(t, outside) {
		t.Fatal("the attach removed a file that is not on the cache disk")
	}
	if s, err := readStats(gt.statsPath); err != nil || s.Attached || s.AttachError != want {
		t.Fatalf("stats = %+v, %v", s, err)
	}
}

// A disk filled to its last block before it had the archives' folders is not made again for want of them.
func TestAnAttachServesBazelFromADiskWithNoRoomForTheArchives(t *testing.T) {
	disk := &fakeDisk{}
	gt := newGateTest(t, disk)
	gt.gate.open = func(dir string, failed func(error)) (*store.Caches, error) {
		st, err := store.Open(filepath.Join(dir, store.BazelDir), failed)

		return &store.Caches{Bazel: st}, err
	}

	if st, err := gt.gate.Store(t.Context()); err != nil || st == nil {
		t.Fatalf("Store = %v, %v", st, err)
	}
	for name, tool := range map[string]toolArchives{"turbo": gt.gate.turbo(), "nx": gt.gate.nx()} {
		if _, err := tool.Archives(t.Context()); !errors.Is(err, store.ErrNoSpace) {
			t.Fatalf("%s's Archives = %v", name, err)
		}
	}
	if mounts, _ := disk.count(); mounts != 1 || disk.renews != 0 {
		t.Fatalf("%d mounts and %d renews", mounts, disk.renews)
	}
	if s, err := readStats(gt.statsPath); err != nil || !s.Attached || s.AttachError != "" {
		t.Fatalf("stats = %+v, %v", s, err)
	}
}

func TestAnAttachLeavesADiskThatFailsAsItIs(t *testing.T) {
	disk := &fakeDisk{}
	gt := newGateTest(t, disk)
	late := fmt.Errorf("%w: %w", store.ErrDiskFailed, &fs.PathError{Op: "lstat", Path: "/mnt/warpbuild-cache/bazel", Err: syscall.EIO})
	gt.gate.open = func(string, func(error)) (*store.Caches, error) { return nil, late }

	_, err := gt.gate.Store(t.Context())

	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Store = %v", err)
	}
	if mounts, _ := disk.count(); mounts != 1 || disk.renews != 0 {
		t.Fatalf("%d mounts and %d renews: a disk whose layers were late was formatted", mounts, disk.renews)
	}
	if s, err := readStats(gt.statsPath); err != nil || s.Attached || !strings.Contains(s.AttachError, "input/output error") {
		t.Fatalf("stats = %+v, %v", s, err)
	}
}
