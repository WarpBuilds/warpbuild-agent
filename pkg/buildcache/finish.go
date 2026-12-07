package buildcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

// sandboxd kills a guest that takes over 45s to power off, and a killed VM saves no disk at all.
const (
	finishBudget = 25 * time.Second
	serveStop    = 5 * time.Second
	statsTimeout = 5 * time.Second
	trimBudget   = 20 * time.Second
	afterTrim    = 5 * time.Second

	blockBegin = "# BEGIN warpbuild bazel cache"
	blockEnd   = "# END warpbuild bazel cache"
)

func Finish(ctx context.Context, opts Options, logger log.ILogger) error {
	return finish(ctx, opts, opts.disk(), store.Trim, logger)
}

type trimFunc func(ctx context.Context, root string, cutoff time.Time) (deleted int64, finished bool, err error)

func finish(ctx context.Context, opts Options, disk Disk, trimCache trimFunc, logger log.ILogger) error {
	ctx, cancel := context.WithTimeout(ctx, finishBudget)
	defer cancel()
	// ExecStop runs while cache serve still runs. systemd skips it when serve crashes, so the second branch is only a guard.
	if pid, ok := parsePID(os.Getenv("MAINPID")); ok {
		if err := stopProcess(pid, serveStop); err != nil {
			logger.Warnf("%v", err)
		}
	} else if result := os.Getenv("SERVICE_RESULT"); result != "" && result != "success" {
		logger.Infof("cache serve exited (%s); leaving the disk mounted for its restart", result)
		return nil
	}
	if err := removeBlock(opts.Bazelrc); err != nil {
		logger.Warnf("remove the cache from %s: %v", opts.Bazelrc, err)
	}

	statsPath := filepath.Join(opts.RunDir, statsFile)
	stats, err := readStats(statsPath)
	if err != nil {
		logger.Warnf("read the stats: %v", err)
	}
	if stats.Writer, err = writer(opts.EnvFile); err != nil {
		logger.Warnf("read %s: %v", opts.EnvFile, err)
	}
	root := filepath.Join(opts.MountDir, storeDir)
	info, err := os.Stat(root)
	trim := err == nil && info.IsDir() && stats.Writer
	if trim && stats.AttachError != "" {
		logger.Warnf("not trimming: %s", stats.AttachError)
		trim = false
	}
	if trim && !stats.used() {
		logger.Infof("not trimming: the job made no cache calls, so its disk is not saved")
		trim = false
	}
	if trim {
		full, err := disk.Usage()
		if err != nil {
			logger.Warnf("read how full the cache disk is: %v", err)
		}
		stats.TrimDays = trimDays(full)
	}

	send := func() bool { return false }
	switch err := opts.Backend.validate(); {
	case stats.idle():
		logger.Infof("the cache was not used; no stats to send")
	case err != nil:
		logger.Warnf("not sending the stats: %v", err)
	default:
		send = func() bool {
			ctx, cancel := context.WithTimeout(ctx, statsTimeout)
			defer cancel()
			if err := opts.Backend.sendStats(ctx, stats); err != nil {
				logger.Warnf("send the stats: %v", err)
				return false
			}
			return true
		}
	}
	sent := send()

	if trim {
		started := time.Now()
		end := started.Add(trimBudget)
		if deadline, ok := ctx.Deadline(); ok && deadline.Add(-afterTrim).Before(end) {
			end = deadline.Add(-afterTrim)
		}
		trimCtx, cancelTrim := context.WithDeadline(ctx, end)
		n, finished, err := trimCache(trimCtx, root, started.Add(-time.Duration(stats.TrimDays)*24*time.Hour))
		cancelTrim()
		took := time.Since(started).Round(time.Millisecond)
		switch {
		case errors.Is(err, store.ErrDiskFailed):
			logger.Errorf("trimmed %d entries, then %v", n, err)
			stats.AttachError = err.Error()
		case err != nil:
			logger.Warnf("trim: %v", err)
		case !finished:
			logger.Infof("trimmed %d entries unused for %d days in %s, then stopped; a later job trims the rest", n, stats.TrimDays, took)
		default:
			logger.Infof("trimmed %d entries unused for %d days in %s", n, stats.TrimDays, took)
		}
		stats.EntriesTrimmed += n
		if n > 0 || !sent || stats.AttachError != "" {
			send()
		}
	}
	if err := writeStats(statsPath, stats); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warnf("write the stats: %v", err)
	}

	return disk.Unmount()
}

func trimDays(full float64) int64 {
	switch {
	case full > 0.95:
		return 1
	case full > 0.85:
		return 7
	}

	return 30
}

func parsePID(s string) (int, bool) {
	pid, err := strconv.Atoi(s)

	return pid, err == nil && pid > 0
}

func stopProcess(pid int, wait time.Duration) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("stop cache serve (%d): %w", pid, err)
	}
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if p.Signal(syscall.Signal(0)) != nil {
			return nil
		}
	}
	_ = p.Kill()

	return fmt.Errorf("cache serve (%d) did not stop within %s; killed it", pid, wait)
}

func writer(path string) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "WRITE" {
			return strings.Trim(v, `"'`) == "true", nil
		}
	}

	return false, nil
}

// A saved root disk would otherwise point the next job's Bazel at a dead port.
func removeBlock(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := withoutBlock(string(b))
	if kept == string(b) {
		return nil
	}

	return os.WriteFile(path, []byte(kept), 0o644)
}

// The block the setup script writes, so a restarted cache serve puts back what cache finish took out.
func addBlock(path string, port int) error {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rc := withoutBlock(string(b))
	if rc != "" && !strings.HasSuffix(rc, "\n") {
		rc += "\n"
	}
	rc += fmt.Sprintf("%s\ncommon --remote_cache=grpc://127.0.0.1:%d\ncommon --experimental_remote_cache_eviction_retries=5\n%s\n",
		blockBegin, port, blockEnd)
	if rc == string(b) {
		return nil
	}

	return writeAtomic(path, []byte(rc), 0o644)
}

func withoutBlock(rc string) string {
	var kept strings.Builder
	in := false
	for _, line := range strings.SplitAfter(rc, "\n") {
		switch strings.TrimRight(line, "\r\n") {
		case blockBegin:
			in = true
			continue
		case blockEnd:
			if in {
				in = false
				continue
			}
		}
		if !in {
			kept.WriteString(line)
		}
	}

	return kept.String()
}
