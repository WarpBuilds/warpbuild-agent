//go:build darwin

package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	unmountTimeout = 20 * time.Second
	unmountRetries = 3
	unmountBackoff = 2 * time.Second
)

// preparePause stops the writers and unmounts the data volume so the pause saves a clean disk.
func (s *Server) preparePause(ctx context.Context) pausePrepareResult {
	if s.opts.DataVolume == "" {
		return pausePrepareResult{Detail: "no data volume configured"}
	}

	mounted, err := isMountPoint(s.opts.DataVolume)
	if err != nil || !mounted {
		return pausePrepareResult{Detail: "data volume is not mounted"}
	}

	stopped := s.stopWriters()
	syscall.Sync()

	if err := os.Chdir("/"); err != nil {
		s.resumeWriters(stopped)

		return pausePrepareResult{
			HadVolume: true,
			Detail:    "could not leave the data volume: " + err.Error(),
		}
	}

	forced, err := unmount(ctx, s.opts.DataVolume)
	if err != nil {
		s.resumeWriters(stopped)

		return pausePrepareResult{
			HadVolume: true,
			Detail:    "unmount failed: " + err.Error(),
		}
	}

	syscall.Sync()

	return pausePrepareResult{Unmounted: true, HadVolume: true, Forced: forced}
}

func (s *Server) stopWriters() []int {
	var stopped []int
	for _, h := range s.procs.running() {
		if h.pid <= 0 {
			continue
		}
		if err := syscall.Kill(-h.pid, syscall.SIGSTOP); err == nil {
			stopped = append(stopped, h.pid)
		}
	}

	return stopped
}

func (s *Server) resumeWriters(pids []int) {
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGCONT)
	}
}

func unmount(ctx context.Context, path string) (bool, error) {
	var last error
	for attempt := range unmountRetries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(unmountBackoff):
			}
		}
		if err := diskutilUnmount(ctx, path); err == nil {
			return false, nil
		} else {
			last = err
		}
	}

	if err := diskutilUnmount(ctx, path, "force"); err != nil {
		return false, fmt.Errorf("%w (polite unmount: %v)", err, last)
	}

	return true, nil
}

func diskutilUnmount(ctx context.Context, path string, extra ...string) error {
	ctx, cancel := context.WithTimeout(ctx, unmountTimeout)
	defer cancel()

	args := append(append([]string{"diskutil", "unmount"}, extra...), path)
	out, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}

	return nil
}
