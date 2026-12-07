//go:build linux

package sandbox

import (
	"context"
	"syscall"
	"time"
)

const (
	stopGrace = 5 * time.Second
	stopPoll  = 100 * time.Millisecond

	// The backend waits 30 s for pause-prepare, then pauses anyway.
	pauseBudget = 25 * time.Second
)

// preparePause stops the processes the helper started. The power-off that follows stops the rest and flushes the
// disk, which warpdisk then saves whole. It never fails the pause: the result says what happened.
func (s *Server) preparePause(ctx context.Context) pausePrepareResult {
	ctx, cancel := context.WithTimeout(ctx, pauseBudget)
	defer cancel()

	s.stopProcesses(ctx)

	return pausePrepareResult{Detail: "stopped processes"}
}

// stopProcesses stops the processes the helper started.
func (s *Server) stopProcesses(ctx context.Context) {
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
