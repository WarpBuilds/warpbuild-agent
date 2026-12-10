//go:build !windows

package hooks

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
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

// A pre-start hook's variable reaches the runner on both kinds of manager, and a variable the
// runner already has is kept. The caller is told if the runner has its value: saves are answered
// early only when the runner's end-of-job hook is ours.
func TestAddRunnerEnv(t *testing.T) {
	cri := &manager.ManagerOptions{GithubCRI: &manager.GithubCRIOptions{CMDOptions: &manager.CMDOptions{
		Envs: manager.EnvironmentVariables{{Key: "KEEP", Value: "theirs"}},
	}}}
	if !addRunnerEnv(cri, "NEW", "x") || addRunnerEnv(cri, "KEEP", "ours") {
		t.Fatal("cri: want true for a variable that was added, false for one that was kept")
	}
	got := cri.GithubCRI.CMDOptions.Envs
	if len(got) != 2 || got[0].Value != "theirs" || got[1] != (manager.EnvironmentVariable{Key: "NEW", Value: "x"}) {
		t.Fatalf("cri: %v", got)
	}

	t.Setenv("TCACHE_TEST_HOOK", "")
	github := &manager.ManagerOptions{Github: &manager.GithubOptions{}}
	if !addRunnerEnv(github, "TCACHE_TEST_HOOK", "y") || os.Getenv("TCACHE_TEST_HOOK") != "y" {
		t.Fatal("github: the variable was not set")
	}
	if addRunnerEnv(github, "TCACHE_TEST_HOOK", "ours") || os.Getenv("TCACHE_TEST_HOOK") != "y" {
		t.Fatal("github: want false, and the variable kept, when the runner already has one")
	}
}
