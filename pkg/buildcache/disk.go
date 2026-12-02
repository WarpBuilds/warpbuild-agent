package buildcache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Disk interface {
	Mounted() (bool, error)
	Mount(ctx context.Context) error
	Usage() (float64, error)
	Unmount() error
}

type dirDisk struct{ dir string }

func (dirDisk) Mounted() (bool, error)        { return false, nil }
func (d dirDisk) Mount(context.Context) error { return os.MkdirAll(d.dir, 0o755) }
func (d dirDisk) Usage() (float64, error)     { return usage(d.dir) }
func (dirDisk) Unmount() error                { return nil }

type command func(ctx context.Context, name string, args ...string) (out []byte, code int, err error)

func runCommand(ctx context.Context, name string, args ...string) ([]byte, int, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out, exit.ExitCode(), nil
	}
	if err != nil {
		return out, -1, err
	}

	return out, 0, nil
}

const (
	// Every attached disk shows the same serial; sandboxd pins the cache disk to PCI slot 6.
	cacheDiskPath = "/dev/disk/by-path/pci-0000:00:06.0"
	formatTimeout = 2 * time.Minute
)

type blockDisk struct {
	dir       string
	label     string
	byPath    string
	sysBlock  string
	mountinfo string
	poll      time.Duration
	run       command
}

func newBlockDisk(dir string) *blockDisk {
	return &blockDisk{
		dir: dir, label: "wb-cache", byPath: cacheDiskPath, sysBlock: "/sys/block", mountinfo: "/proc/self/mountinfo",
		poll: 100 * time.Millisecond, run: runCommand,
	}
}

type mountEntry struct{ source, point string }

func (b *blockDisk) mounts() ([]mountEntry, error) {
	data, err := os.ReadFile(b.mountinfo)
	if err != nil {
		return nil, err
	}
	var out []mountEntry
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+3 {
			continue
		}
		out = append(out, mountEntry{source: fields[sep+2], point: fields[4]})
	}

	return out, nil
}

func (b *blockDisk) Mounted() (bool, error) {
	mounts, err := b.mounts()
	if err != nil {
		return false, err
	}

	return slices.ContainsFunc(mounts, func(m mountEntry) bool { return m.point == b.dir }), nil
}

func (b *blockDisk) inUse(dev string, mounts []mountEntry) bool {
	for _, m := range mounts {
		rest, ok := strings.CutPrefix(m.source, dev)
		part := strings.TrimPrefix(rest, "p")
		if ok && (rest == "" || part != "" && strings.Trim(part, "0123456789") == "") {
			return true
		}
	}
	holders, _ := os.ReadDir(filepath.Join(b.sysBlock, filepath.Base(dev), "holders"))

	return len(holders) > 0
}

func (b *blockDisk) await(ctx context.Context) (string, error) {
	tick := time.NewTicker(b.poll)
	defer tick.Stop()
	for {
		if target, err := os.Readlink(b.byPath); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(b.byPath), target)
			}
			if _, err := os.Stat(target); err == nil {
				return target, nil
			}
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

func (b *blockDisk) probe(ctx context.Context, dev string) (contents, string, error) {
	out, code, err := b.run(ctx, "blkid", "-p", "-o", "export", dev)
	if err != nil {
		return foreign, "", fmt.Errorf("blkid %s: %w", dev, err)
	}
	switch code {
	case 0:
	case 2: // blkid found no signature
		return blank, "", nil
	default:
		return foreign, "", fmt.Errorf("blkid %s exited %d: %s", dev, code, strings.TrimSpace(string(out)))
	}
	tags := map[string]string{}
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k != "DEVNAME" {
			tags[k] = v
			found = append(found, k+"="+v)
		}
	}
	if tags["TYPE"] == "ext4" && tags["LABEL"] == b.label {
		return ours, "", nil
	}

	return foreign, strings.Join(found, " "), nil
}

func (b *blockDisk) must(ctx context.Context, name string, args ...string) error {
	out, code, err := b.run(ctx, name, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	return nil
}

func (b *blockDisk) mkfs(ctx context.Context, dev string) error {
	return b.must(ctx, "mkfs.ext4", "-q", "-F", "-L", b.label, "-m", "0", "-E", "nodiscard,lazy_itable_init=1,lazy_journal_init=1", dev)
}

func (b *blockDisk) mount(ctx context.Context, dev string) error {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return err
	}

	return b.must(ctx, "mount", "-t", "ext4", "-o", "noatime,discard,noinit_itable", dev, b.dir)
}

func (b *blockDisk) Mount(ctx context.Context) error {
	dev, err := b.await(ctx)
	if err != nil {
		return err
	}
	mounts, err := b.mounts()
	if err != nil {
		return err
	}
	if b.inUse(dev, mounts) {
		return fmt.Errorf("%s (%s) is in use", b.byPath, dev)
	}
	// A format cut short by the job ending would leave a half-made file system behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formatTimeout)
	defer cancel()
	kind, found, err := b.probe(ctx, dev)
	if err != nil {
		return err
	}
	switch kind {
	case foreign:
		return fmt.Errorf("%s holds %s, not the cache", dev, found)
	case blank:
		if err := b.mkfs(ctx, dev); err != nil {
			return err
		}
	}
	err = b.mount(ctx, dev)
	if err == nil || kind != ours {
		return err
	}
	// It is only a cache: a file system of ours that no longer mounts is made again, empty.
	if err := b.mkfs(ctx, dev); err != nil {
		return err
	}

	return b.mount(ctx, dev)
}

func (b *blockDisk) Usage() (float64, error) { return usage(b.dir) }

func (b *blockDisk) Unmount() error {
	mounted, err := b.Mounted()
	if err != nil || !mounted {
		return err
	}
	ctx := context.Background()
	synced := b.must(ctx, "sync", "-f", b.dir)

	return errors.Join(synced, b.must(ctx, "umount", b.dir))
}
