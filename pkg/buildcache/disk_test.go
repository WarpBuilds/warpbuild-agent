package buildcache

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

const rootMount = "22 1 252:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw,discard\n"

type exitCode int

func (c exitCode) Error() string { return "exit status " + strconv.Itoa(int(c)) }
func (c exitCode) ExitCode() int { return int(c) }

type fakeHost struct {
	t    *testing.T
	root string
	disk *blockDisk

	mu         sync.Mutex
	calls      []string
	blkid      string
	blkidErr   error
	claimErr   error
	failMount  int
	hangMount  int
	failSync   bool
	failUmount bool
	mkfsCtxErr error
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{t: t, root: root, blkidErr: exitCode(2)}
	h.disk = &blockDisk{
		dir: filepath.Join(root, "mnt", "warpbuild-cache"), byPath: filepath.Join(root, "dev", "disk", "by-path", "pci-0000:00:06.0"),
		mountinfo: filepath.Join(root, "mountinfo"), run: h.run, claim: h.claim,
	}
	if err := os.MkdirAll(filepath.Dir(h.disk.byPath), 0o755); err != nil {
		t.Fatal(err)
	}
	h.setMounts(rootMount)
	h.addDisk("vda")

	return h
}

func (h *fakeHost) dev(name string) string { return filepath.Join(h.root, "dev", name) }

func (h *fakeHost) setMounts(mountinfo string) {
	h.t.Helper()
	if err := os.WriteFile(h.disk.mountinfo, []byte(mountinfo), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) addDisk(name string) {
	h.t.Helper()
	if err := os.WriteFile(h.dev(name), nil, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) plug() {
	h.t.Helper()
	h.addDisk("vdc")
	if err := os.Symlink("../../vdc", h.disk.byPath); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) claim(string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.claimErr
}

func (h *fakeHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	call := strings.Join(append([]string{name}, args...), " ")
	h.calls = append(h.calls, strings.ReplaceAll(call, h.root, ""))
	hang := name == "mount" && h.hangMount > 0
	if hang {
		h.hangMount--
	}
	h.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch name {
	case "mkfs.ext4":
		h.mkfsCtxErr = ctx.Err()
	case "blkid":
		return []byte(h.blkid), h.blkidErr
	case "sync":
		if h.failSync {
			return []byte("sync: error syncing '/mnt/warpbuild-cache': Input/output error"), exitCode(1)
		}
	case "umount":
		if h.failUmount {
			return []byte("umount: /mnt/warpbuild-cache: target is busy."), exitCode(32)
		}
		return nil, os.WriteFile(h.disk.mountinfo, []byte(rootMount), 0o644)
	case "mount":
		if h.failMount > 0 {
			h.failMount--
			return []byte("mount: wrong fs type, bad option, bad superblock"), exitCode(32)
		}
		return nil, os.MkdirAll(args[len(args)-1], 0o755)
	}

	return nil, nil
}

func (h *fakeHost) ran() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.calls...)
}

func (h *fakeHost) mountIn(t *testing.T, wait time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()

	return h.disk.Mount(ctx)
}

const (
	blkidVDC = "blkid -p -o export /dev/vdc"
	mkfsVDC  = "mkfs.ext4 -q -F -L wb-cache -m 0 -E nodiscard,lazy_itable_init=1,lazy_journal_init=1 /dev/vdc"
	mountVDC = "mount -t ext4 -o noatime,nodev,nosuid,noexec,nosymfollow,discard,noinit_itable,errors=remount-ro /dev/vdc /mnt/warpbuild-cache"
)

func TestTheCacheDiskIsAtPCISlot6(t *testing.T) {
	if b := newBlockDisk("/mnt/warpbuild-cache"); b.byPath != "/dev/disk/by-path/pci-0000:00:06.0" {
		t.Fatalf("the cache disk is looked for at %s", b.byPath)
	}
}

func TestMountWaitsForTheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		h.addDisk("vdb")
		mounted := make(chan error, 1)
		go func() { mounted <- h.mountIn(t, deviceWait) }()
		synctest.Wait()
		h.plug()
		if err := <-mounted; err != nil {
			t.Fatal(err)
		}
		if got, want := h.ran(), []string{blkidVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
			t.Fatalf("ran %q, want %q", got, want)
		}
	})
}

func TestMountTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		h.addDisk("vdc")
		err := h.mountIn(t, deviceWait)
		if err == nil || !strings.Contains(err.Error(), "pci-0000:00:06.0 did not appear") {
			t.Fatalf("Mount = %v", err)
		}
		if got := h.ran(); len(got) != 0 {
			t.Fatalf("ran %q", got)
		}
	})
}

func TestMountKeepsTheCache(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr = "DEVNAME=/dev/vdc\nLABEL=wb-cache\nUUID=8c1f\nVERSION=1.0\nTYPE=ext4\nUSAGE=filesystem\n", nil
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestMountRemakesACacheThatWillNotMount(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr, h.failMount = "LABEL=wb-cache\nTYPE=ext4\n", nil, 1
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

// A superblock an earlier job wrote can make the mount wait for minutes (multi-mount protection, for one).
func TestAMountThatHangsLeavesTheFormatItsOwnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		h.plug()
		h.blkid, h.blkidErr, h.hangMount = "LABEL=wb-cache\nTYPE=ext4\n", nil, 1
		started := time.Now()
		if err := h.disk.Mount(t.Context()); err != nil {
			t.Fatalf("Mount = %v", err)
		}
		if took := time.Since(started); took != formatTimeout {
			t.Fatalf("the mount that hangs was given %s, want %s", took, formatTimeout)
		}
		if h.mkfsCtxErr != nil {
			t.Fatalf("the format ran on a context that was already done: %v", h.mkfsCtxErr)
		}
		if got, want := h.ran(), []string{blkidVDC, mountVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
			t.Fatalf("ran %q, want %q", got, want)
		}
	})
}

func TestMountRefusesWhatIsNotTheCache(t *testing.T) {
	for name, blkid := range map[string]string{
		"cloud-init seed": "LABEL=cidata\nTYPE=vfat\n",
		"partition table": "PTUUID=1234\nPTTYPE=gpt\n",
		"other ext4":      "LABEL=data\nTYPE=ext4\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.plug()
			h.blkid, h.blkidErr = blkid, nil
			err := h.mountIn(t, time.Second)
			if err == nil || !strings.Contains(err.Error(), "not the cache") {
				t.Fatalf("Mount = %v", err)
			}
			if got := h.ran(); !slices.Equal(got, []string{blkidVDC}) {
				t.Fatalf("ran %q", got)
			}
		})
	}
}

func TestMountWhenBlkidFails(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr = "blkid: error: /dev/vdc: Input/output error", exitCode(4)
	err := h.mountIn(t, time.Second)
	if err == nil || !strings.Contains(err.Error(), "exit status 4: blkid: error") {
		t.Fatalf("Mount = %v", err)
	}
	if got := h.ran(); !slices.Equal(got, []string{blkidVDC}) {
		t.Fatalf("ran %q", got)
	}
}

func TestMountRefusesADiskInUse(t *testing.T) {
	for name, tc := range map[string]struct {
		errno syscall.Errno
		says  string
	}{
		"mounted or held": {syscall.EBUSY, "is in use"},
		"not openable":    {syscall.EACCES, "permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.plug()
			h.claimErr = &fs.PathError{Op: "open", Path: h.dev("vdc"), Err: tc.errno}
			err := h.mountIn(t, time.Second)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Mount = %v", err)
			}
			if got := h.ran(); len(got) != 0 {
				t.Fatalf("ran %q", got)
			}
		})
	}
}

func TestUnmount(t *testing.T) {
	h := newFakeHost(t)
	if mounted, err := h.disk.Mounted(); err != nil || mounted {
		t.Fatalf("Mounted = %v, %v", mounted, err)
	}
	if err := h.disk.Unmount(t.Context()); err != nil || len(h.ran()) != 0 {
		t.Fatalf("Unmount of nothing = %v, ran %q", err, h.ran())
	}
	h.setMounts(rootMount + "41 22 252:32 / " + h.disk.dir + " rw,noatime - ext4 /dev/vdc rw\n")
	if mounted, err := h.disk.Mounted(); err != nil || !mounted {
		t.Fatalf("Mounted = %v, %v", mounted, err)
	}
	if err := h.disk.Unmount(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache"}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestUnmountAfterSyncFails(t *testing.T) {
	h := newFakeHost(t)
	h.setMounts(rootMount + "41 22 252:32 / " + h.disk.dir + " rw,noatime - ext4 /dev/vdc rw\n")
	h.failSync = true
	err := h.disk.Unmount(t.Context())
	if err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("Unmount = %v", err)
	}
	if got, want := h.ran(), []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache"}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestRenewMakesTheCacheAgain(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr = "LABEL=wb-cache\nTYPE=ext4\n", nil
	h.setMounts(rootMount + "41 22 252:32 / " + h.disk.dir + " rw,noatime - ext4 /dev/vdc rw\n")
	if err := h.disk.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache", blkidVDC, mkfsVDC}
	if got := h.ran(); !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestRenewLeavesADiskItMayNotFormat(t *testing.T) {
	for name, tc := range map[string]struct {
		blkid      string
		failSync   bool
		failUmount bool
		says       string
		ran        []string
	}{
		"still mounted": {"LABEL=wb-cache\nTYPE=ext4\n", false, true, "target is busy", []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache"}},
		"failing":       {"LABEL=wb-cache\nTYPE=ext4\n", true, false, "Input/output error", []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache"}},
		"not the cache": {"TYPE=xfs\n", false, false, "not the cache", []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache", blkidVDC}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.plug()
			h.blkid, h.blkidErr, h.failSync, h.failUmount = tc.blkid, nil, tc.failSync, tc.failUmount
			h.setMounts(rootMount + "41 22 252:32 / " + h.disk.dir + " rw,noatime - ext4 /dev/vdc rw\n")
			err := h.disk.Renew(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Renew = %v", err)
			}
			if got := h.ran(); !slices.Equal(got, tc.ran) {
				t.Fatalf("ran %q, want %q", got, tc.ran)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	full, err := (&blockDisk{dir: t.TempDir()}).Usage()
	if err != nil || full <= 0 || full > 1 {
		t.Fatalf("Usage = %v, %v", full, err)
	}
	if _, err := (&blockDisk{dir: filepath.Join(t.TempDir(), "missing")}).Usage(); err == nil {
		t.Fatal("Usage of a missing folder")
	}
}
