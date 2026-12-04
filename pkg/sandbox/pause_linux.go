//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	stopGrace = 5 * time.Second
	stopPoll  = 100 * time.Millisecond

	// The backend waits 30 s for pause-prepare, then pauses anyway.
	pauseBudget       = 25 * time.Second
	dockerStopTimeout = 15 * time.Second
	holderGrace       = 3 * time.Second
	holderPoll        = 500 * time.Millisecond

	// The boot script binds the data disk's folders here and at /var/lib/docker.
	defaultDataVolume = "/home/runner"
	kernelThreadFlag  = 0x00200000 // PF_KTHREAD
)

// Seams for tests. The helper runs as runner, so every step that needs root goes through sudo, as on the Mac.
var (
	privileged = func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "sudo", append([]string{"-n"}, args...)...)
		cmd.Dir = "/"
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if err != nil {
			return out, fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		}

		return out, nil
	}
	readMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }
	procRoot      = "/proc"
)

// holderScan prints "<device> <path>" for each process's executable, folders and open files, and the maps file of
// each process that maps a file from the device given as $1. It runs as root, so it sees every process.
const holderScan = `printf '%s\n' /proc/[0-9]*/exe /proc/[0-9]*/cwd /proc/[0-9]*/root /proc/[0-9]*/fd/* |
xargs -d '\n' stat -L -c '%d %n' 2>/dev/null
grep -l -e " $1 " /proc/[0-9]*/maps 2>/dev/null
true`

// preparePause stops the writers and makes the data disk read-only, so the power-off that follows is clean and
// warpdisk saves the disk. It never fails the pause: the result says what happened.
func (s *Server) preparePause(ctx context.Context) pausePrepareResult {
	ctx, cancel := context.WithTimeout(ctx, pauseBudget)
	defer cancel()

	s.stopProcesses(ctx)

	volume := s.opts.DataVolume
	if volume == "" {
		volume = defaultDataVolume
	}
	mounts := dataDiskMounts(readMountinfo, volume)
	if len(mounts) == 0 {
		return pausePrepareResult{Detail: "stopped processes; data volume is not mounted"}
	}

	res := pausePrepareResult{HadVolume: true}
	dockerErr := stopDocker(ctx)

	var last error
	for attempt := range unmountRetries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(unmountBackoff):
			}
		}
		if ctx.Err() != nil {
			if last == nil {
				last = ctx.Err()
			}

			break
		}

		dissenter, err := stopHolders(ctx, mounts[0])
		if dissenter != "" {
			res.Forced = true
			if res.Dissenter == "" {
				res.Dissenter = dissenter
			}
		}
		if err == nil {
			err = remountReadOnly(ctx, mounts)
		}
		if err == nil {
			res.Unmounted = true

			return res
		}
		last = err
	}

	res.Detail = "data disk not made read-only: " + last.Error()
	if dockerErr != nil {
		res.Detail += "; " + dockerErr.Error()
	}

	return res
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

// stopDocker stops Docker and containerd, so the containers finish writing. Stopping the socket first keeps a
// request from starting Docker again. A unit that is not there fails, and the remount shows whether that mattered.
func stopDocker(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, dockerStopTimeout)
	defer cancel()

	var errs []error
	for _, units := range [][]string{{"docker.socket", "docker.service"}, {"containerd.service"}} {
		if _, err := privileged(ctx, append([]string{"systemctl", "stop"}, units...)...); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct {
	dev   string // major:minor
	root  string // the folder of the file system that is mounted
	point string
	ro    bool // the mount or its file system is read-only
}

func parseMountinfo(text string) []mountEntry {
	var out []mountEntry
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if sep < 6 || len(f) < sep+4 {
			continue
		}
		out = append(out, mountEntry{
			dev:   f[2],
			root:  f[3],
			point: f[4],
			ro:    slices.Contains(strings.Split(f[5], ","), "ro") || slices.Contains(strings.Split(f[sep+3], ","), "ro"),
		})
	}

	return out
}

// dataDiskMounts returns every mount of the disk mounted at volume, the whole disk first, or nothing when volume is
// not a mount of its own disk.
func dataDiskMounts(read func() ([]byte, error), volume string) []mountEntry {
	text, err := read()
	if err != nil {
		return nil
	}
	entries := parseMountinfo(string(text))

	var dev, rootDev string
	for _, e := range entries {
		switch e.point {
		case volume:
			dev = e.dev
		case "/":
			rootDev = e.dev
		}
	}
	if dev == "" || dev == rootDev {
		return nil
	}

	var mounts []mountEntry
	for _, e := range entries {
		if e.dev == dev {
			mounts = append(mounts, e)
		}
	}
	slices.SortStableFunc(mounts, func(a, b mountEntry) int {
		return boolRank(a.root != "/") - boolRank(b.root != "/")
	})

	return mounts
}

func boolRank(b bool) int {
	if b {
		return 1
	}

	return 0
}

// stopHolders stops the processes that still use the disk: SIGTERM, a short wait, then SIGKILL. It returns the
// name of the first one.
func stopHolders(ctx context.Context, disk mountEntry) (string, error) {
	holders, err := findHolders(ctx, disk.dev)
	if err != nil || len(holders) == 0 {
		return "", err
	}
	dissenter := procName(holders[0])

	signalAll(ctx, "TERM", holders)
	deadline := time.Now().Add(holderGrace)
	for len(holders) > 0 && time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(holderPoll)
		if holders, err = findHolders(ctx, disk.dev); err != nil {
			return dissenter, err
		}
	}
	if len(holders) > 0 {
		signalAll(ctx, "KILL", holders)
	}

	return dissenter, nil
}

func signalAll(ctx context.Context, sig string, pids []int) {
	args := []string{"kill", "-s", sig, "--"}
	for _, pid := range pids {
		args = append(args, strconv.Itoa(pid))
	}
	_, _ = privileged(ctx, args...)
}

// findHolders lists the processes with a file, folder or mapping on the disk, leaving out the helper, PID 1 and
// kernel threads.
func findHolders(ctx context.Context, dev string) ([]int, error) {
	var major, minor uint32
	if _, err := fmt.Sscanf(dev, "%d:%d", &major, &minor); err != nil {
		return nil, fmt.Errorf("bad device %q", dev)
	}
	out, err := privileged(ctx, "sh", "-c", holderScan, "sh", fmt.Sprintf("%02x:%02x", major, minor))
	if err != nil {
		return nil, err
	}

	return parseHolders(string(out), unix.Mkdev(major, minor)), nil
}

func parseHolders(out string, dev uint64) []int {
	var pids []int
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		var path string
		switch {
		case len(f) == 2 && f[0] == strconv.FormatUint(dev, 10):
			path = f[1]
		case len(f) == 1 && strings.HasSuffix(f[0], "/maps"):
			path = f[0]
		default:
			continue
		}
		parts := strings.Split(path, "/")
		if len(parts) < 3 {
			continue
		}
		pid, err := strconv.Atoi(parts[2])
		if err != nil || pid <= 1 || pid == os.Getpid() || slices.Contains(pids, pid) || isKernelThread(pid) {
			continue
		}
		pids = append(pids, pid)
	}
	slices.Sort(pids)

	return pids
}

func isKernelThread(pid int) bool {
	stat, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// The flags are the seventh field after the command, which is in parentheses.
	rest := string(stat[strings.LastIndexByte(string(stat), ')')+1:])
	f := strings.Fields(rest)
	if len(f) < 7 {
		return false
	}
	flags, err := strconv.ParseUint(f[6], 10, 64)

	return err == nil && flags&kernelThreadFlag != 0
}

func procName(pid int) string {
	comm, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "comm"))
	if name := strings.TrimSpace(string(comm)); err == nil && name != "" {
		return name
	}

	return "pid " + strconv.Itoa(pid)
}

// remountReadOnly flushes the disk and remounts it read-only, the whole disk first and then its folders' binds.
func remountReadOnly(ctx context.Context, mounts []mountEntry) error {
	if err := syncDisks(ctx); err != nil {
		return err
	}
	for _, m := range mounts {
		mctx, cancel := context.WithTimeout(ctx, unmountTimeout)
		_, err := privileged(mctx, "mount", "-o", "remount,ro", m.point)
		cancel()
		if err != nil {
			return err
		}
	}

	after := dataDiskMounts(readMountinfo, mounts[0].point)
	if len(after) == 0 {
		return fmt.Errorf("%s is no longer mounted", mounts[0].point)
	}
	for _, m := range after {
		if !m.ro {
			return fmt.Errorf("%s is still writable", m.point)
		}
	}

	return nil
}

func syncDisks(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		unix.Sync()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("sync: %w", ctx.Err())
	}
}
