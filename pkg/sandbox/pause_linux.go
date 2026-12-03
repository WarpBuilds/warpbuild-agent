//go:build linux

package sandbox

import (
	"context"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	stopGrace = 5 * time.Second
	stopPoll  = 100 * time.Millisecond
)

// preparePause stops the processes the helper started so the power-off is clean.
// There is no data volume to unmount: the guest's power-off flushes the data disk.
func (s *Server) preparePause(ctx context.Context) pausePrepareResult {
	var groups []int
	for _, h := range s.procs.running() {
		if h.pid <= 0 {
			continue
		}
		if err := syscall.Kill(-h.pid, syscall.SIGTERM); err == nil {
			groups = append(groups, h.pid)
		}
	}

	deadline := time.Now().Add(stopGrace)
	for len(groups) > 0 && time.Now().Before(deadline) && ctx.Err() == nil {
		groups = aliveGroups(groups)
		if len(groups) > 0 {
			time.Sleep(stopPoll)
		}
	}

	for _, pgid := range aliveGroups(groups) {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}

	unix.Sync()

	return pausePrepareResult{Detail: "stopped processes"}
}

func aliveGroups(groups []int) []int {
	var alive []int
	for _, pgid := range groups {
		if syscall.Kill(-pgid, 0) == nil {
			alive = append(alive, pgid)
		}
	}

	return alive
}
