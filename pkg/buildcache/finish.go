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

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/loopback"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

type trimFunc func(ctx context.Context, mount string, cutoff time.Time) (deleted int64, err error)

var errTrimStuck = errors.New("the trim did not stop at its deadline")

type finisher struct {
	opts   Options
	disk   cacheDisk
	trim   trimFunc
	report func(Stats) error
	log    log.ILogger
}

func Finish(ctx context.Context, opts Options, logger log.ILogger) error {
	servePID, _ := strconv.Atoi(os.Getenv("MAINPID"))
	f := finisher{opts: opts, disk: opts.disk(logger), trim: store.TrimAll, report: opts.report, log: logger}

	return f.finish(ctx, servePID, os.Getenv("SERVICE_RESULT"))
}

func (f finisher) finish(stop context.Context, servePID int, serveResult string) error {
	// A stop only cuts the trim short; the other steps are cleanup and run within the budget.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(stop), finishBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	// ExecStop runs while cache serve still runs. systemd skips it when serve crashes, so the second branch is only a guard.
	if servePID > 0 {
		if err := stopProcess(ctx, servePID, serveStop); err != nil {
			f.log.Warnf("%v", err)
		}
	} else if serveResult != "" && serveResult != "success" {
		f.log.Infof("cache serve exited (%s); leaving the disk mounted for its restart", serveResult)
		return nil
	}
	if err := removeBlock(f.opts.Bazelrc); err != nil {
		f.log.Warnf("remove the cache from %s: %v", f.opts.Bazelrc, err)
	}

	statsPath := filepath.Join(f.opts.RunDir, statsFile)
	stats, err := readStats(statsPath)
	if err != nil {
		f.log.Warnf("read the stats: %v", err)
	}
	stats.Writer = f.opts.Writer
	trim := f.trimmable(stats)
	if trim {
		full, err := f.disk.Usage()
		if err != nil {
			f.log.Warnf("read how full the cache disk is: %v", err)
		}
		stats.TrimDays = trimDays(full)
	}
	sent := f.send(stats)
	if trim {
		trimCtx, cancelTrim := context.WithDeadline(stop, deadline.Add(-afterTrim))
		n, err := f.trimUnused(trimCtx, stats.TrimDays)
		cancelTrim()
		stats.EntriesTrimmed += n
		if errors.Is(err, store.ErrDiskFailed) {
			stats.AttachError = err.Error()
		}
		if n > 0 || !sent || stats.AttachError != "" {
			f.send(stats)
		}
	}
	if err := writeStats(statsPath, stats); err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.log.Warnf("write the stats: %v", err)
	}
	// A spent budget does not skip the unmount: it gets what is left, and at least afterTrim.
	unmountCtx, cancelUnmount := context.WithTimeout(context.WithoutCancel(ctx), max(afterTrim, time.Until(deadline)))
	defer cancelUnmount()

	return f.disk.Unmount(unmountCtx)
}

// Every attach leaves Bazel's folder on the disk, whichever tool the job ran.
func (f finisher) trimmable(s Stats) bool {
	if info, err := os.Lstat(filepath.Join(f.opts.MountDir, store.BazelDir)); err != nil || !info.IsDir() || !s.Writer {
		return false
	}
	if s.AttachError != "" {
		f.log.Warnf("not trimming: %s", s.AttachError)
		return false
	}
	if !s.used() {
		f.log.Infof("not trimming: the job made no cache calls, so its disk is not saved")
		return false
	}

	return true
}

func (f finisher) send(s Stats) bool {
	if s.idle() {
		f.log.Infof("the cache was not used; no stats to report")
		return false
	}
	if err := f.report(s); err != nil {
		f.log.Warnf("report the stats: %v", err)
		return false
	}

	return true
}

type trimmed struct {
	n   int64
	err error
}

// The trim looks at its deadline between entries. One step that hangs must not keep finish from returning: sandboxd
// kills a guest that is slow to power off, and a killed VM saves no disk.
func (f finisher) trimWithin(ctx context.Context, cutoff time.Time) (int64, error) {
	done := make(chan trimmed, 1)
	go func() {
		n, err := f.trim(ctx, f.opts.MountDir, cutoff)
		done <- trimmed{n, err}
	}()
	select {
	case r := <-done:
		return r.n, r.err
	case <-ctx.Done():
	}
	select {
	case r := <-done:
		return r.n, r.err
	case <-time.After(trimGrace):
		return 0, errTrimStuck
	}
}

func (f finisher) trimUnused(ctx context.Context, days int64) (int64, error) {
	started := time.Now()
	n, err := f.trimWithin(ctx, started.Add(-time.Duration(days)*24*time.Hour))
	took := time.Since(started).Round(time.Millisecond)
	switch {
	case errors.Is(err, store.ErrDiskFailed):
		f.log.Errorf("trimmed %d entries, then %v", n, err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		f.log.Infof("trimmed %d entries unused for %d days in %s, then stopped; a later job trims the rest", n, days, took)
	case err != nil:
		f.log.Warnf("trim: %v", err)
	default:
		f.log.Infof("trimmed %d entries unused for %d days in %s", n, days, took)
	}

	return n, err
}

func trimDays(full float64) int64 {
	switch {
	case full > 0.95:
		return store.TrimDaysFull
	case full > 0.85:
		return store.TrimDaysNearlyFull
	}

	return store.TrimDays
}

func stopProcess(ctx context.Context, pid int, grace time.Duration) error {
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
	termCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	if exited(termCtx, p) {
		return nil
	}
	_ = p.Kill()
	exited(ctx, p)

	return fmt.Errorf("cache serve (%d) did not stop within %s; killed it", pid, grace)
}

func exited(ctx context.Context, p *os.Process) bool {
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for p.Signal(syscall.Signal(0)) == nil {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}

	return true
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

	return writeAtomic(path, []byte(kept))
}

func addBlock(path string, port int) error {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rc := withoutBlock(string(b))
	if rc != "" && !strings.HasSuffix(rc, "\n") {
		rc += "\n"
	}
	rc += fmt.Sprintf("%s\n%s\ncommon --remote_cache=grpc://%s:%d\ncommon --experimental_remote_cache_eviction_retries=5\n%s\n",
		blockBegin, blockNote, loopback.Address, port, blockEnd)
	if rc == string(b) {
		return nil
	}

	return writeAtomic(path, []byte(rc))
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
