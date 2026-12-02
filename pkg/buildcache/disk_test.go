package buildcache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const rootMount = "22 1 252:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw,discard\n"

type fakeHost struct {
	t    *testing.T
	root string
	disk *blockDisk

	mu        sync.Mutex
	calls     []string
	blkid     string
	blkidCode int
	failMount int
	failSync  bool
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	root := t.TempDir()
	h := &fakeHost{t: t, root: root, blkidCode: 2}
	h.disk = &blockDisk{
		dir: filepath.Join(root, "mnt", "warpbuild-cache"), label: "wb-cache",
		byPath: filepath.Join(root, "dev", "disk", "by-path", "pci-0000:00:06.0"), sysBlock: filepath.Join(root, "sys", "block"),
		mountinfo: filepath.Join(root, "mountinfo"), poll: 10 * time.Millisecond, run: h.run,
	}
	for _, d := range []string{h.disk.sysBlock, filepath.Dir(h.disk.byPath)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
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
	if err := os.MkdirAll(filepath.Join(h.disk.sysBlock, name, "holders"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.dev(name), nil, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) plug(name string) {
	h.t.Helper()
	h.addDisk(name)
	if err := os.Symlink("../../"+name, h.disk.byPath); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) run(_ context.Context, name string, args ...string) ([]byte, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	call := strings.Join(append([]string{name}, args...), " ")
	h.calls = append(h.calls, strings.ReplaceAll(call, h.root, ""))
	switch name {
	case "blkid":
		return []byte(h.blkid), h.blkidCode, nil
	case "sync":
		if h.failSync {
			return []byte("sync: error syncing '/mnt/warpbuild-cache': Input/output error"), 1, nil
		}
	case "mount":
		if h.failMount > 0 {
			h.failMount--
			return []byte("mount: wrong fs type, bad option, bad superblock"), 32, nil
		}
		return nil, 0, os.MkdirAll(args[len(args)-1], 0o755)
	}

	return nil, 0, nil
}

func (h *fakeHost) ran() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.calls...)
}

func (h *fakeHost) mountIn(t *testing.T, wait time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	return h.disk.Mount(ctx)
}

const (
	blkidVDC = "blkid -p -o export /dev/vdc"
	mkfsVDC  = "mkfs.ext4 -q -F -L wb-cache -m 0 -E nodiscard,lazy_itable_init=1,lazy_journal_init=1 /dev/vdc"
	mountVDC = "mount -t ext4 -o noatime,discard,noinit_itable /dev/vdc /mnt/warpbuild-cache"
)

func TestTheCacheDiskIsAtPCISlot6(t *testing.T) {
	if b := newBlockDisk("/mnt/warpbuild-cache"); b.byPath != "/dev/disk/by-path/pci-0000:00:06.0" {
		t.Fatalf("the cache disk is looked for at %s", b.byPath)
	}
}

func TestMountWaitsForTheDisk(t *testing.T) {
	h := newFakeHost(t)
	h.addDisk("vdb")
	go func() {
		time.Sleep(50 * time.Millisecond)
		h.plug("vdc")
	}()
	if err := h.mountIn(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestMountTimesOut(t *testing.T) {
	h := newFakeHost(t)
	h.addDisk("vdc")
	err := h.mountIn(t, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "pci-0000:00:06.0 did not appear") {
		t.Fatalf("Mount = %v", err)
	}
	if got := h.ran(); len(got) != 0 {
		t.Fatalf("ran %q", got)
	}
}

func TestMountKeepsTheCache(t *testing.T) {
	h := newFakeHost(t)
	h.plug("vdc")
	h.blkid, h.blkidCode = "DEVNAME=/dev/vdc\nLABEL=wb-cache\nUUID=8c1f\nVERSION=1.0\nTYPE=ext4\nUSAGE=filesystem\n", 0
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestMountRemakesACacheThatWillNotMount(t *testing.T) {
	h := newFakeHost(t)
	h.plug("vdc")
	h.blkid, h.blkidCode, h.failMount = "LABEL=wb-cache\nTYPE=ext4\n", 0, 1
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatal(err)
	}
	if got, want := h.ran(), []string{blkidVDC, mountVDC, mkfsVDC, mountVDC}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestMountRefusesWhatIsNotTheCache(t *testing.T) {
	for name, blkid := range map[string]string{
		"cloud-init seed": "LABEL=cidata\nTYPE=vfat\n",
		"partition table": "PTUUID=1234\nPTTYPE=gpt\n",
		"other ext4":      "LABEL=data\nTYPE=ext4\n",
	} {
		h := newFakeHost(t)
		h.plug("vdc")
		h.blkid, h.blkidCode = blkid, 0
		err := h.mountIn(t, time.Second)
		if err == nil || !strings.Contains(err.Error(), "not the cache") {
			t.Fatalf("%s: %v", name, err)
		}
		if got := h.ran(); !slices.Equal(got, []string{blkidVDC}) {
			t.Fatalf("%s: ran %q", name, got)
		}
	}
}

func TestMountRefusesADiskInUse(t *testing.T) {
	for name, setup := range map[string]func(h *fakeHost){
		"mounted": func(h *fakeHost) { h.setMounts(rootMount + "40 22 252:32 / /data rw - ext4 " + h.dev("vdc") + " rw\n") },
		"partition mounted": func(h *fakeHost) {
			h.setMounts(rootMount + "40 22 252:33 / /data rw - ext4 " + h.dev("vdc1") + " rw\n")
		},
		"holder on it": func(h *fakeHost) {
			if err := os.MkdirAll(filepath.Join(h.disk.sysBlock, "vdc", "holders", "dm-0"), 0o755); err != nil {
				h.t.Fatal(err)
			}
		},
	} {
		h := newFakeHost(t)
		h.plug("vdc")
		setup(h)
		err := h.mountIn(t, time.Second)
		if err == nil || !strings.Contains(err.Error(), "is in use") {
			t.Fatalf("%s: Mount = %v", name, err)
		}
		if got := h.ran(); len(got) != 0 {
			t.Fatalf("%s: ran %q", name, got)
		}
	}
	h := newFakeHost(t)
	h.plug("vdc")
	h.addDisk("vdca")
	h.setMounts(rootMount + "40 22 252:48 / /data rw - ext4 " + h.dev("vdca") + " rw\n")
	if err := h.mountIn(t, time.Second); err != nil {
		t.Fatalf("another disk whose name starts the same is mounted: %v", err)
	}
}

func TestUnmount(t *testing.T) {
	h := newFakeHost(t)
	if mounted, err := h.disk.Mounted(); err != nil || mounted {
		t.Fatalf("Mounted = %v, %v", mounted, err)
	}
	if err := h.disk.Unmount(); err != nil || len(h.ran()) != 0 {
		t.Fatalf("Unmount of nothing = %v, ran %q", err, h.ran())
	}
	h.setMounts(rootMount + "41 22 252:32 / " + h.disk.dir + " rw,noatime - ext4 /dev/vdc rw\n")
	if mounted, err := h.disk.Mounted(); err != nil || !mounted {
		t.Fatalf("Mounted = %v, %v", mounted, err)
	}
	if err := h.disk.Unmount(); err != nil {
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
	err := h.disk.Unmount()
	if err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("Unmount = %v", err)
	}
	if got, want := h.ran(), []string{"sync -f /mnt/warpbuild-cache", "umount /mnt/warpbuild-cache"}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestUsage(t *testing.T) {
	full, err := usage(t.TempDir())
	if err != nil || full <= 0 || full > 1 {
		t.Fatalf("usage = %v, %v", full, err)
	}
	if _, err := usage(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("usage of a missing folder")
	}
}
