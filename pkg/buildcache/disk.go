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
)

var errMultiMount = errors.New("the file system has multi-mount protection on")

const (
	superblockOffset = 1024
	magicOffset      = 0x38
	incompatOffset   = 0x60
	labelOffset      = 0x78
	labelSize        = 16
	ext4Magic        = 0xEF53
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

// blkid finds no signature on a disk it could not read, and a disk with no signature is formatted. So the superblock is
// read here first: a read that fails ends the attach, and what carries the cache's label is the kernel's to judge.
func (b *blockDisk) probe(ctx context.Context, dev string) (contents, string, error) {
	sb, err := readSuperblock(dev)
	if err != nil {
		return foreign, "", err
	}
	if sb.cache {
		return ours, "", nil
	}
	out, err := b.command(ctx, "blkid", "-p", "-o", "export", dev)
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() == 2 { // blkid found no signature
		return blank, "", nil
	}
	if err != nil {
		return foreign, "", fmt.Errorf("blkid %s: %w: %s", dev, err, bytes.TrimSpace(out))
	}
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k != "DEVNAME" {
			found = append(found, k+"="+v)
		}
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

type superblock struct {
	cache bool
	// The kernel waits for minutes before it mounts a file system with multi-mount protection on, for as long as its
	// superblock says. The cache's own never has it.
	multiMount bool
}

func readSuperblock(dev string) (superblock, error) {
	f, err := os.Open(dev)
	if err != nil {
		return superblock{}, err
	}
	defer f.Close()
	var raw [labelOffset + labelSize]byte
	if _, err := f.ReadAt(raw[:], superblockOffset); err != nil {
		if errors.Is(err, io.EOF) {
			return superblock{}, nil
		}
		return superblock{}, err
	}
	ext4 := binary.LittleEndian.Uint16(raw[magicOffset:]) == ext4Magic
	label := string(bytes.TrimRight(raw[labelOffset:], "\x00"))

	return superblock{
		cache:      ext4 && label == cacheLabel,
		multiMount: ext4 && binary.LittleEndian.Uint32(raw[incompatOffset:])&incompatMMP != 0,
	}, nil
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
	switch sb, err := readSuperblock(dev); {
	case err != nil:
		return false, err
	case sb.multiMount:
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
	return usedShare(b.dir)
}

func (b *blockDisk) Unmount(ctx context.Context) error {
	mounted, err := b.Mounted()
	if err != nil || !mounted {
		return err
	}
	synced := b.do(ctx, "sync", "-f", b.dir)

	return errors.Join(synced, b.do(ctx, "umount", b.dir))
}
