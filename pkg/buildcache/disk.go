package buildcache

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

var errMultiMount = errors.New("the file system has multi-mount protection on")

const (
	superblockOffset = 1024
	incompatOffset   = 0x60
	incompatMMP      = 0x100
)

type cacheDisk interface {
	Mounted() (bool, error)
	Mount(ctx context.Context) error
	Usage() (float64, error)
	Unmount(ctx context.Context) error
	// Renew unmounts the disk and makes its file system again, empty.
	Renew(ctx context.Context) error
}

type command func(ctx context.Context, name string, args ...string) (out []byte, err error)

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// The kernel refuses an exclusive open of a disk that is mounted, has a mounted partition, or backs dm, md or swap.
func openExclusive(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDONLY|os.O_EXCL, 0)
	if err != nil {
		return err
	}

	return f.Close()
}

type blockDisk struct {
	dir       string
	byPath    string
	mountinfo string
	run       command
	claim     func(dev string) error
	mountFS   func(dev, dir string) (refused bool, err error)
	warn      func(format string, args ...any)
}

func newBlockDisk(dir string, warn func(format string, args ...any)) *blockDisk {
	return &blockDisk{dir: dir, byPath: cacheDiskPath, mountinfo: mountinfoPath, run: runCommand, claim: openExclusive, mountFS: mountExt4, warn: warn}
}

func (b *blockDisk) Mounted() (bool, error) {
	data, err := os.ReadFile(b.mountinfo)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if sep := slices.Index(fields, "-"); sep >= 6 && len(fields) >= sep+3 && fields[4] == b.dir {
			return true, nil
		}
	}

	return false, nil
}

func (b *blockDisk) await(ctx context.Context) (string, error) {
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		if dev, err := filepath.EvalSymlinks(b.byPath); err == nil {
			return dev, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s did not appear: %w", b.byPath, ctx.Err())
		case <-tick.C:
		}
	}
}

type contents int

const (
	blank contents = iota
	ours
	foreign
)

// Each command gets its own time: a mount that hangs must not use up what the format after it needs.
func (b *blockDisk) command(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, formatTimeout)
	defer cancel()

	return b.run(ctx, name, args...)
}

func (b *blockDisk) probe(ctx context.Context, dev string) (contents, string, error) {
	out, err := b.command(ctx, "blkid", "-p", "-o", "export", dev)
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() == 2 { // blkid found no signature
		return blank, "", nil
	}
	if err != nil {
		return foreign, "", fmt.Errorf("blkid %s: %w: %s", dev, err, bytes.TrimSpace(out))
	}
	tags := map[string]string{}
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k != "DEVNAME" {
			tags[k] = v
			found = append(found, k+"="+v)
		}
	}
	if tags["TYPE"] == "ext4" && tags["LABEL"] == cacheLabel {
		return ours, "", nil
	}

	return foreign, strings.Join(found, " "), nil
}

// Only a disk that holds the cache or nothing is ever formatted.
func (b *blockDisk) identify(ctx context.Context, dev string) (contents, error) {
	kind, found, err := b.probe(ctx, dev)
	if err == nil && kind == foreign {
		err = fmt.Errorf("%s holds %s, not the cache", dev, found)
	}

	return kind, err
}

func (b *blockDisk) do(ctx context.Context, name string, args ...string) error {
	if out, err := b.command(ctx, name, args...); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(out))
	}

	return nil
}

func (b *blockDisk) mkfs(ctx context.Context, dev string) error {
	return b.do(ctx, "mkfs.ext4", "-q", "-F", "-L", cacheLabel, "-m", "0", "-E", "nodiscard,lazy_itable_init=1,lazy_journal_init=1", dev)
}

// The kernel waits for minutes before it mounts a file system whose superblock has multi-mount protection on, for as
// long as that superblock says. The cache's own never has it.
func multiMount(dev string) (bool, error) {
	f, err := os.Open(dev)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var incompat [4]byte
	if _, err := f.ReadAt(incompat[:], superblockOffset+incompatOffset); err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}

	return binary.LittleEndian.Uint32(incompat[:])&incompatMMP != 0, nil
}

type mounted struct {
	refused bool
	err     error
}

// mount reports refused when the kernel would not take the file system for what is on it. A read that failed is not
// that: the disk's saved layers may only be late.
func (b *blockDisk) mount(dev string) (refused bool, err error) {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return false, err
	}
	switch protected, err := multiMount(dev); {
	case err != nil:
		return false, err
	case protected:
		return true, errMultiMount
	}
	done := make(chan mounted, 1)
	go func() {
		refused, err := b.mountFS(dev, b.dir)
		done <- mounted{refused, err}
	}()
	select {
	case m := <-done:
		return m.refused, m.err
	case <-time.After(formatTimeout):
		return false, fmt.Errorf("the mount of %s did not finish in %s", dev, formatTimeout)
	}
}

func (b *blockDisk) Mount(ctx context.Context) error {
	dev, err := b.await(ctx)
	if err != nil {
		return err
	}
	switch err := b.claim(dev); {
	case errors.Is(err, syscall.EBUSY):
		return fmt.Errorf("%s (%s) is in use", b.byPath, dev)
	case err != nil:
		return err
	}
	// A format cut short by the job ending would leave a half-made file system behind.
	ctx = context.WithoutCancel(ctx)
	kind, err := b.identify(ctx, dev)
	if err != nil {
		return err
	}
	if kind == blank {
		if err := b.mkfs(ctx, dev); err != nil {
			return err
		}
	}
	refused, err := b.mount(dev)
	if err == nil || kind != ours || !refused {
		return err
	}
	// It is only a cache: a file system of ours that the kernel refuses is made again, empty.
	b.warn("%v; making the cache disk again, empty", err)
	if err := b.mkfs(ctx, dev); err != nil {
		return err
	}
	_, err = b.mount(dev)

	return err
}

func (b *blockDisk) Renew(ctx context.Context) error {
	if err := b.Unmount(ctx); err != nil {
		return err
	}
	dev, err := b.await(ctx)
	if err != nil {
		return err
	}
	if _, err := b.identify(ctx, dev); err != nil {
		return err
	}

	return b.mkfs(ctx, dev)
}

func (b *blockDisk) Usage() (float64, error) {
	u, err := disk.Usage(b.dir)
	if err != nil {
		return 0, err
	}

	return u.UsedPercent / 100, nil
}

func (b *blockDisk) Unmount(ctx context.Context) error {
	mounted, err := b.Mounted()
	if err != nil || !mounted {
		return err
	}
	synced := b.do(ctx, "sync", "-f", b.dir)

	return errors.Join(synced, b.do(ctx, "umount", b.dir))
}
