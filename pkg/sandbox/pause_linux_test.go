//go:build linux

package sandbox

import (
	"context"
	"io"
	"net/http"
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
