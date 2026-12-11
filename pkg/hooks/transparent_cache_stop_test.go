//go:build !windows

package hooks

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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

// The job's last hook asks the cache server on this VM directly, also in a job that sets a proxy,
// and warns in the job log about the saves that failed.
func TestJobCompletedHookWaitsPastAProxy(t *testing.T) {
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "pending=0 failed=1") }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	script, err := os.ReadFile("../../tools/github/hooks/" + jobCompletedHook)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, jobCompletedHook), script, 0o755)
	os.WriteFile(filepath.Join(dir, transparentCacheMarker), []byte("port="+u.Port()+"\n"), 0o644)

	cmd := exec.Command("bash", filepath.Join(dir, jobCompletedHook))
	cmd.Env = append(os.Environ(), "http_proxy=http://127.0.0.1:1", "no_proxy=", "NO_PROXY=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "::warning::WarpBuild cache: 1 cache save(s)") {
		t.Fatalf("the hook printed %q, %v", out, err)
	}
}
