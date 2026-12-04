//go:build darwin || linux

package sandbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"

	rpc "github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/process"
)

const (
	outputBufferSize = 64
	ptyReadChunk     = 16 * 1024
	pipeReadChunk    = 32 * 1024
)

type subscriber struct {
	ch   chan *rpc.ProcessEvent
	done chan struct{}
	once sync.Once
}

func (s *subscriber) cancel() {
	s.once.Do(func() { close(s.done) })
}

// A send blocks until every reader takes the event or unsubscribes, so slow readers pace the process.
type broadcaster struct {
	mu     sync.Mutex
	subs   map[int]*subscriber
	nextID int
	closed bool
}

func newBroadcaster() *broadcaster {
	return &broadcaster{subs: make(map[int]*subscriber)}
}

func (b *broadcaster) subscribe() (int, <-chan *rpc.ProcessEvent, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, nil, false
	}
	id := b.nextID
	b.nextID++
	sub := &subscriber{ch: make(chan *rpc.ProcessEvent, outputBufferSize), done: make(chan struct{})}
	b.subs[id] = sub

	return id, sub.ch, true
}

func (b *broadcaster) unsubscribe(id int) {
	b.mu.Lock()
	sub, ok := b.subs[id]
	delete(b.subs, id)
	b.mu.Unlock()
	if ok {
		sub.cancel()
	}
}

func (b *broadcaster) send(ev *rpc.ProcessEvent) {
	b.sendFunc(func() *rpc.ProcessEvent { return ev })
}

func (b *broadcaster) sendFunc(build func() *rpc.ProcessEvent) {
	b.mu.Lock()
	subs := make([]*subscriber, 0, len(b.subs))
	for _, sub := range b.subs {
		subs = append(subs, sub)
	}
	b.mu.Unlock()
	if len(subs) == 0 {
		return
	}

	ev := build()
	for _, sub := range subs {
		select {
		case sub.ch <- ev:
		case <-sub.done:
		}
	}
}

// Only call once no send can be in flight: after the output pumps and the End send return.
func (b *broadcaster) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
}

type procHandler struct {
	pid    int
	tag    string
	config *rpc.ProcessConfig

	cmd *exec.Cmd
	tty *os.File

	stdinMu sync.Mutex
	stdin   io.WriteCloser

	events *broadcaster

	endEvent atomic.Pointer[rpc.ProcessEvent_EndEvent]

	cancelProc context.CancelFunc
	outWG      sync.WaitGroup
}

type spawnOptions struct {
	Config  *rpc.ProcessConfig
	PTY     *rpc.PTY
	Tag     string
	Stdin   bool
	User    *user.User
	Timeout time.Duration
	Events  *broadcaster
}

func expandPath(p string, u *user.User) string {
	if p == "" {
		return u.HomeDir
	}
	if p == "~" {
		return u.HomeDir
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(u.HomeDir, p[2:])
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}

	return filepath.Join(u.HomeDir, p)
}

func buildEnv(cfg *rpc.ProcessConfig, u *user.User) []string {
	var env []string
	if runtime.GOOS == "linux" {
		env = imageEnv(imageEnvFile)
	}
	env = append(env,
		"PATH="+os.Getenv("PATH"),
		"HOME="+u.HomeDir,
		"USER="+u.Username,
		"LOGNAME="+u.Username,
	)
	for k, v := range cfg.GetEnvs() {
		env = append(env, k+"="+v)
	}

	return env
}

// imageEnvFile holds the Linux image's variables (JAVA_HOME and the like), which a CI job sees.
var imageEnvFile = "/etc/environment"

// imageEnv reads KEY=VALUE lines from path, dropping quotes; never the helper's own environment.
func imageEnv(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var env []string
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		env = append(env, k+"="+strings.Trim(v, `"'`))
	}

	return env
}

func startProcess(opts spawnOptions) (*procHandler, error) {
	cfg := opts.Config
	if cfg.GetCmd() == "" {
		return nil, fmt.Errorf("cmd is required")
	}

	cwd := expandPath(cfg.GetCwd(), opts.User)
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("working directory %q does not exist", cwd)
	}

	// not the request ctx: the process must outlive a dropped connection and stay reattachable
	procCtx, cancelProc := context.Background(), context.CancelFunc(func() {})
	if opts.Timeout > 0 {
		procCtx, cancelProc = context.WithTimeout(context.Background(), opts.Timeout)
	}

	cmd := exec.CommandContext(procCtx, cfg.GetCmd(), cfg.GetArgs()...)
	cmd.Dir = cwd
	cmd.Env = buildEnv(cfg, opts.User)

	h := &procHandler{
		tag:        opts.Tag,
		config:     cfg,
		cmd:        cmd,
		events:     opts.Events,
		cancelProc: cancelProc,
	}

	fail := func(err error) (*procHandler, error) {
		cancelProc()
		cmd.Cancel = nil
		closePipes(cmd)

		return nil, err
	}

	if opts.PTY != nil {
		size := &pty.Winsize{Cols: uint16(opts.PTY.GetSize().GetCols()), Rows: uint16(opts.PTY.GetSize().GetRows())}
		tty, err := pty.StartWithSize(cmd, size)
		if err != nil {
			return fail(fmt.Errorf("start pty: %w", err))
		}
		h.tty = tty
		h.outWG.Add(1)
		go h.pump(tty, ptyReadChunk, func(b []byte) *rpc.ProcessEvent {
			return dataEvent(&rpc.ProcessEvent_DataEvent{Output: &rpc.ProcessEvent_DataEvent_Pty{Pty: b}})
		})
	} else {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return fail(err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return fail(err)
		}
		if opts.Stdin {
			in, err := cmd.StdinPipe()
			if err != nil {
				return fail(err)
			}
			h.stdin = in
		}
		if err := cmd.Start(); err != nil {
			return fail(fmt.Errorf("start process: %w", err))
		}
		h.outWG.Add(2)
		go h.pump(stdout, pipeReadChunk, func(b []byte) *rpc.ProcessEvent {
			return dataEvent(&rpc.ProcessEvent_DataEvent{Output: &rpc.ProcessEvent_DataEvent_Stdout{Stdout: b}})
		})
		go h.pump(stderr, pipeReadChunk, func(b []byte) *rpc.ProcessEvent {
			return dataEvent(&rpc.ProcessEvent_DataEvent{Output: &rpc.ProcessEvent_DataEvent_Stderr{Stderr: b}})
		})
	}

	h.pid = cmd.Process.Pid

	return h, nil
}

func dataEvent(d *rpc.ProcessEvent_DataEvent) *rpc.ProcessEvent {
	return &rpc.ProcessEvent{Event: &rpc.ProcessEvent_Data{Data: d}}
}

func (h *procHandler) pump(r io.Reader, chunk int, wrap func([]byte) *rpc.ProcessEvent) {
	defer h.outWG.Done()
	buf := make([]byte, chunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			h.events.sendFunc(func() *rpc.ProcessEvent {
				cp := make([]byte, n)
				copy(cp, buf[:n])

				return wrap(cp)
			})
		}
		if err != nil {
			return
		}
	}
}

func (h *procHandler) wait(onExit func(*rpc.ProcessEvent_EndEvent)) {
	h.outWG.Wait()
	err := h.cmd.Wait()

	if h.tty != nil {
		h.tty.Close()
	}

	var errMsg *string
	if err != nil {
		msg := err.Error()
		errMsg = &msg
	}

	end := &rpc.ProcessEvent_EndEvent{
		Error:    errMsg,
		ExitCode: int32(h.cmd.ProcessState.ExitCode()),
		Exited:   h.cmd.ProcessState.Exited(),
		Status:   h.cmd.ProcessState.String(),
	}
	h.endEvent.Store(end)

	h.events.send(&rpc.ProcessEvent{Event: &rpc.ProcessEvent_End{End: end}})

	if onExit != nil {
		onExit(end)
	}
	h.events.close()

	h.reapGroup()
	h.cancelProc()
}

func (h *procHandler) reapGroup() {
	if h.pid <= 0 {
		return
	}
	_ = syscall.Kill(-h.pid, syscall.SIGKILL)
}

func (h *procHandler) signal(sig syscall.Signal) error {
	if h.cmd.Process == nil {
		return fmt.Errorf("process is not running")
	}

	return h.cmd.Process.Signal(sig)
}

func (h *procHandler) resize(size *rpc.PTY_Size) error {
	if h.tty == nil {
		return fmt.Errorf("process has no pty")
	}

	return pty.Setsize(h.tty, &pty.Winsize{Cols: uint16(size.GetCols()), Rows: uint16(size.GetRows())})
}

func (h *procHandler) writeStdin(b []byte) error {
	h.stdinMu.Lock()
	defer h.stdinMu.Unlock()
	if h.tty != nil {
		return fmt.Errorf("process has a pty; write to the pty instead")
	}
	if h.stdin == nil {
		return fmt.Errorf("process has no stdin")
	}
	_, err := h.stdin.Write(b)

	return err
}

func (h *procHandler) writeTTY(b []byte) error {
	if h.tty == nil {
		return fmt.Errorf("process has no pty")
	}
	_, err := h.tty.Write(b)

	return err
}

func (h *procHandler) closeStdin() error {
	h.stdinMu.Lock()
	defer h.stdinMu.Unlock()
	if h.tty != nil {
		return fmt.Errorf("cannot close stdin on a pty process; send Ctrl+D (0x04) instead")
	}
	if h.stdin == nil {
		return nil
	}
	err := h.stdin.Close()
	h.stdin = nil

	return err
}

func (h *procHandler) info() *rpc.ProcessInfo {
	info := &rpc.ProcessInfo{Config: h.config, Pid: uint32(h.pid)}
	if h.tag != "" {
		tag := h.tag
		info.Tag = &tag
	}

	return info
}

func closePipes(cmd *exec.Cmd) {
	for _, c := range []io.Closer{asCloser(cmd.Stdout), asCloser(cmd.Stderr), asCloser(cmd.Stdin)} {
		if c != nil {
			_ = c.Close()
		}
	}
}

func asCloser(v any) io.Closer {
	c, _ := v.(io.Closer)

	return c
}
