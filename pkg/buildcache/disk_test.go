package buildcache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	mountErr   error
	refused    bool
	hangMount  chan struct{}
	hang       string
	failSync   bool
	failUmount bool
	warned     []string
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
		mountinfo: filepath.Join(root, "mountinfo"), run: h.run, claim: h.claim, mountFS: h.mount,
		warn: func(format string, args ...any) { h.warned = append(h.warned, fmt.Sprintf(format, args...)) },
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

// mount fails once with mountErr, the way a late layer or a refused file system fails the first mount only.
func (h *fakeHost) mount(dev, dir string) (bool, error) {
	h.mu.Lock()
	h.calls = append(h.calls, strings.ReplaceAll("mount "+dev+" "+dir, h.root, ""))
	hang, err, refused := h.hangMount, h.mountErr, h.refused
	h.mountErr = nil
	h.mu.Unlock()
	if hang != nil {
		<-hang
	}
	if err != nil {
		return refused, err
	}

	return false, os.MkdirAll(dir, 0o755)
}

func (h *fakeHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	call := strings.Join(append([]string{name}, args...), " ")
	h.calls = append(h.calls, strings.ReplaceAll(call, h.root, ""))
	hang := name == h.hang
	h.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch name {
	case "mkfs.ext4":
		// A new file system has no multi-mount protection.
		return nil, os.WriteFile(args[len(args)-1], nil, 0o644)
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
	mountVDC = "mount /dev/vdc /mnt/warpbuild-cache"
)

func TestTheCacheDiskIsAtPCISlot6(t *testing.T) {
	if b := newBlockDisk("/mnt/warpbuild-cache", nil); b.byPath != "/dev/disk/by-path/pci-0000:00:06.0" {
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

func TestMountRemakesACacheTheKernelRefuses(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr = "LABEL=wb-cache\nTYPE=ext4\n", nil
	h.mountErr, h.refused = &fs.PathError{Op: "mount", Path: h.dev("vdc"), Err: syscall.EINVAL}, true
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	if len(h.warned) != 1 || !strings.Contains(h.warned[0], "invalid argument; making the cache disk again, empty") {
		t.Fatalf("a cache was made again without a word: %q", h.warned)
	}
}

// The disk's saved layers are still being fetched when it is mounted, so a block the mount needs can fail to read.
func TestMountLeavesACacheItCouldNotRead(t *testing.T) {
	h := newFakeHost(t)
	h.plug()
	h.blkid, h.blkidErr = "LABEL=wb-cache\nTYPE=ext4\n", nil
	h.mountErr = &fs.PathError{Op: "mount", Path: h.dev("vdc"), Err: syscall.EIO}
	err := h.mountIn(t, time.Second)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Mount = %v", err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q: a cache whose layer was late was formatted", got, want)
	}
}

func superblock(incompat uint32) []byte {
	b := make([]byte, superblockOffset+incompatOffset+4)
	binary.LittleEndian.PutUint32(b[superblockOffset+incompatOffset:], incompat)

	return b
}

// With multi-mount protection on, the kernel waits before it mounts, for as long as the superblock says.
func TestMountRemakesACacheWithMultiMountProtection(t *testing.T) {
	for name, tc := range map[string]struct {
		incompat uint32
		want     []string
	}{
		"on":  {0x2c2 | incompatMMP, []string{blkidVDC, mkfsVDC, mountVDC}},
		"off": {0x2c2, []string{blkidVDC, mountVDC}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.plug()
			h.blkid, h.blkidErr = "LABEL=wb-cache\nTYPE=ext4\n", nil
			if err := os.WriteFile(h.dev("vdc"), superblock(tc.incompat), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := h.mountIn(t, time.Second); err != nil {
				t.Fatal(err)
			}
			if got := h.ran(); !slices.Equal(got, tc.want) {
				t.Fatalf("ran %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAMountThatHangsIsGivenUpOnAndNothingIsFormatted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		h.plug()
		h.blkid, h.blkidErr, h.hangMount = "LABEL=wb-cache\nTYPE=ext4\n", nil, make(chan struct{})
		defer close(h.hangMount)
		started := time.Now()
		err := h.disk.Mount(t.Context())
		if err == nil || !strings.Contains(err.Error(), "did not finish") {
			t.Fatalf("Mount = %v", err)
		}
		if took := time.Since(started); took != formatTimeout {
			t.Fatalf("the mount that hangs was given %s, want %s", took, formatTimeout)
		}
		if got, want := h.ran(), []string{blkidVDC, mountVDC}; !slices.Equal(got, want) {
			t.Fatalf("ran %q, want %q", got, want)
		}
	})
}

func TestADiskCommandThatHangsIsGivenUpOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		h.plug()
		h.hang = "blkid"
		started := time.Now()
		err := h.disk.Mount(t.Context())
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != formatTimeout {
			t.Fatalf("Mount = %v after %s", err, time.Since(started))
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
