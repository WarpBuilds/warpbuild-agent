//go:build linux

package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"

	procrpc "github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/process"
)

// No test may run sudo on the machine it runs on.
func init() {
	privileged = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("sudo is off in tests") }
}

func TestPausePrepareStopsRunningProcesses(t *testing.T) {
	ts := testServer(t, Options{DataVolume: filepath.Join(t.TempDir(), "not-mounted")})
	c := procClient(t, ts, "")

	start := func(script string) int {
		t.Helper()
		stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
			Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", script}},
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		if !stream.Receive() {
			t.Fatalf("no start event: %v", stream.Err())
		}

		return int(stream.Msg().GetEvent().GetStart().GetPid())
	}

	polite := start("sleep 60")
	stubborn := start("trap '' TERM; sleep 60")

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/pause-prepare", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "stopped processes") {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}

	for _, pid := range []int{polite, stubborn} {
		deadline := time.Now().Add(2 * time.Second)
		for syscall.Kill(-pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if err := syscall.Kill(-pid, 0); err == nil {
			t.Errorf("process group %d still running after pause-prepare", pid)
		}
	}
}

// The sandbox layout: the data disk at /run/warpbuild-sticky-disk, and two of its folders bound at /home/runner and
// /var/lib/docker.
const testMountinfo = `22 1 252:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
30 22 252:16 / /run/warpbuild-sticky-disk rw,noatime shared:2 - ext4 /dev/vdb rw,discard
31 22 252:16 /aaa /home/runner rw,noatime shared:2 - ext4 /dev/vdb rw,discard
32 22 252:16 /bbb /var/lib/docker rw,noatime shared:2 - ext4 /dev/vdb rw,discard
`

var testDiskDev = strconv.FormatUint(unix.Mkdev(252, 16), 10)

// fakeGuest stands in for sudo and /proc/self/mountinfo. holders lists the processes the scan finds, and stubborn
// ones stay until SIGKILL.
type fakeGuest struct {
	calls      []string
	holders    []string
	stubborn   bool
	mountFails int
	readOnly   bool
	sudoBroken bool
}

func (g *fakeGuest) install(t *testing.T) {
	t.Helper()
	oldPriv, oldRead, oldRoot := privileged, readMountinfo, procRoot
	t.Cleanup(func() { privileged, readMountinfo, procRoot = oldPriv, oldRead, oldRoot })

	procRoot = t.TempDir()
	writeProc(t, 4242, "vim", 0)
	writeProc(t, 77, "kworker/0:1", kernelThreadFlag)

	readMountinfo = func() ([]byte, error) {
		if g.readOnly {
			return []byte(strings.ReplaceAll(testMountinfo, "rw,discard", "ro,discard")), nil
		}

		return []byte(testMountinfo), nil
	}
	privileged = func(_ context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		if args[0] == "sh" {
			call = "scan " + args[len(args)-1]
		}
		g.calls = append(g.calls, call)
		if g.sudoBroken {
			return nil, errors.New("sudo: a password is required")
		}
		switch args[0] {
		case "sh":
			return []byte(strings.Join(g.holders, "\n")), nil
		case "kill":
			if args[2] == "KILL" || !g.stubborn {
				g.holders = nil
			}
		case "mount":
			if g.mountFails > 0 {
				g.mountFails--

				return nil, errors.New("mount: /run/warpbuild-sticky-disk: mount point is busy")
			}
			g.readOnly = true
		}

		return nil, nil
	}
}

func writeProc(t *testing.T, pid int, comm string, flags int) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (" + comm + ") S 1 1 1 0 -1 " + strconv.Itoa(flags) + " 0 0\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func preparePauseWith(t *testing.T, g *fakeGuest) pausePrepareResult {
	t.Helper()
	g.install(t)
	srv, err := newServer(Options{DataVolume: "/home/runner"})
	if err != nil {
		t.Fatal(err)
	}

	return srv.preparePause(context.Background())
}

func indexOf(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func TestDataDiskMountsFindsTheDiskAndItsBinds(t *testing.T) {
	read := func() ([]byte, error) { return []byte(testMountinfo), nil }

	var points []string
	for _, m := range dataDiskMounts(read, "/var/lib/docker") {
		points = append(points, m.point)
	}
	want := []string{"/run/warpbuild-sticky-disk", "/home/runner", "/var/lib/docker"}
	if !slices.Equal(points, want) {
		t.Errorf("mounts = %v, want %v", points, want)
	}

	if m := dataDiskMounts(read, "/opt"); m != nil {
		t.Errorf("a folder that is not a mount gave %v", m)
	}
	onRoot := testMountinfo + "40 22 252:1 /home /home/other rw - ext4 /dev/vda1 rw\n"
	if m := dataDiskMounts(func() ([]byte, error) { return []byte(onRoot), nil }, "/home/other"); m != nil {
		t.Errorf("a bind of the root disk gave %v", m)
	}
}

func TestPausePrepareStopsDockerThenRemountsReadOnly(t *testing.T) {
	g := &fakeGuest{}
	res := preparePauseWith(t, g)

	if !res.Unmounted || !res.HadVolume || res.Forced || res.Dissenter != "" {
		t.Fatalf("result = %+v, want unmounted with no force", res)
	}
	docker, containerd, mount := indexOf(g.calls, "systemctl stop docker.socket docker.service"),
		indexOf(g.calls, "systemctl stop containerd.service"), indexOf(g.calls, "mount")
	if docker < 0 || containerd < 0 || mount < 0 || docker > mount || containerd > mount {
		t.Fatalf("calls = %q, want Docker and containerd stopped before the remount", g.calls)
	}
	if indexOf(g.calls, "mount -o remount,ro /run/warpbuild-sticky-disk") != mount {
		t.Errorf("calls = %q, want the whole disk remounted first", g.calls)
	}
	if indexOf(g.calls, "scan fc:10") < 0 {
		t.Errorf("calls = %q, want a scan for maps of device fc:10", g.calls)
	}
}

func TestPausePrepareKillsHoldersAndNamesTheFirst(t *testing.T) {
	self := strconv.Itoa(os.Getpid())
	g := &fakeGuest{stubborn: true, holders: []string{
		testDiskDev + " /proc/1/cwd",
		testDiskDev + " /proc/" + self + "/fd/7",
		testDiskDev + " /proc/77/cwd",
		"2049 /proc/500/fd/1",
		testDiskDev + " /proc/4242/fd/3",
		"/proc/4242/maps",
		"/proc/5000/maps",
	}}
	res := preparePauseWith(t, g)

	if !res.Unmounted || !res.Forced || res.Dissenter != "vim" {
		t.Fatalf("result = %+v, want forced with dissenter vim", res)
	}
	term, kill := indexOf(g.calls, "kill -s TERM -- 4242 5000"), indexOf(g.calls, "kill -s KILL -- 4242 5000")
	if term < 0 || kill < term || kill > indexOf(g.calls, "mount") {
		t.Fatalf("calls = %q, want TERM then KILL to 4242 and 5000 only, before the remount", g.calls)
	}
}

func TestPausePrepareRetriesABusyRemount(t *testing.T) {
	g := &fakeGuest{mountFails: 1}
	res := preparePauseWith(t, g)

	if !res.Unmounted {
		t.Fatalf("result = %+v, want unmounted on the second try", res)
	}
	if n := len(slices.DeleteFunc(slices.Clone(g.calls), func(c string) bool {
		return c != "mount -o remount,ro /run/warpbuild-sticky-disk"
	})); n != 2 {
		t.Errorf("calls = %q, want the disk remounted twice", g.calls)
	}
}

func TestPausePrepareNeverFailsThePause(t *testing.T) {
	g := &fakeGuest{sudoBroken: true}
	start := time.Now()
	res := preparePauseWith(t, g)

	if res.Unmounted || !res.HadVolume || !strings.Contains(res.Detail, "password is required") {
		t.Fatalf("result = %+v, want had volume, not unmounted, with the reason", res)
	}
	if took := time.Since(start); took > pauseBudget {
		t.Errorf("took %s, over the %s budget", took, pauseBudget)
	}
}

// A command sees the image's /etc/environment, as a CI job does, with the helper's PATH and the user's HOME on top,
// and never the helper's own environment.
func TestBuildEnvKeepsTheImageEnvironment(t *testing.T) {
	f := filepath.Join(t.TempDir(), "environment")
	if err := os.WriteFile(f, []byte("PATH=\"/image/bin\"\nJAVA_HOME=\"/usr/lib/jvm/x\"\n# note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := imageEnvFile
	imageEnvFile = f
	t.Cleanup(func() { imageEnvFile = old })
	t.Setenv("HOME", "/root")
	t.Setenv("WARP_LEAKY_SECRET", "x")
	u := &user.User{Username: "runner", HomeDir: "/home/runner"}
	cmd := exec.Command("env")
	cmd.Env = buildEnv(&procrpc.ProcessConfig{}, u)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"JAVA_HOME=/usr/lib/jvm/x\n", "HOME=/home/runner\n"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the command's environment lacks %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"HOME=/root\n", "WARP_LEAKY_SECRET", "PATH=/image/bin\n"} {
		if strings.Contains(string(out), banned) {
			t.Errorf("the command's environment has %q", banned)
		}
	}
}
