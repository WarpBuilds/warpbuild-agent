//go:build !windows

package hooks

import (
	"os/exec"
	"strings"
	"testing"
)

// The log line for a stopped cache server says why it stopped.
func TestStopReason(t *testing.T) {
	killed := exec.Command("sh", "-c", "kill -9 $$")
	err := killed.Run()
	if got := stopReason(killed.ProcessState, err); !strings.Contains(got, "SIGKILL") || !strings.Contains(got, "out of memory") {
		t.Fatalf("killed: %q", got)
	}
	exited := exec.Command("sh", "-c", "exit 2")
	err = exited.Run()
	if got := stopReason(exited.ProcessState, err); got != "exit code 2" {
		t.Fatalf("exit: %q", got)
	}
	missing := exec.Command("/no/such/program")
	err = missing.Run()
	if got := stopReason(missing.ProcessState, err); !strings.HasPrefix(got, "it did not start") {
		t.Fatalf("not started: %q", got)
	}
}

// Only the last bytes the server wrote are kept for the log line.
func TestTailWriterKeepsTheEnd(t *testing.T) {
	tail := &tailWriter{max: 5}
	tail.Write([]byte("panic: "))
	tail.Write([]byte("boom"))
	if got := tail.String(); got != " boom" {
		t.Fatalf("got %q", got)
	}
}
