//go:build linux

package sandbox

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	procrpc "github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/process"
)

func TestPausePrepareStopsRunningProcesses(t *testing.T) {
	ts := testServer(t, Options{})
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
