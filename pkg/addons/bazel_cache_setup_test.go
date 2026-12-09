package addons_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/reapi"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	begin   = "# BEGIN warpbuild bazel cache"
	end     = "# END warpbuild bazel cache"
	otherRC = "build --jobs=8\n"
)

type noDisk struct{}

func (noDisk) Store(context.Context) (*store.Store, error) {
	return nil, errors.New("no disk in this test")
}

type counts struct{}

func (counts) Hit()        {}
func (counts) Miss()       {}
func (counts) Read(int64)  {}
func (counts) Wrote(int64) {}

func cacheServer(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := reapi.New(noDisk{}, counts{}).GRPC()
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)

	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

func unavailable(t *testing.T) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "14")
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)

	return strconv.Itoa(srv.Listener.Addr().(*net.TCPAddr).Port)
}

func closedPort(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	return port
}

const newAgentd = `#!/bin/sh
[ "$*" = "cache serve --help" ] && printf 'Serve REAPI on 127.0.0.1\n\nUsage:\n  agentd cache serve [flags]\n'
exit 0
`

const oldAgentd = `#!/bin/sh
printf 'Manages runner lifecycle\n\nUsage:\n  agentd [flags]\n'
exit 0
`

const fakeSystemctl = `#!/bin/sh
echo "$*" >>"$FAKE_SYSTEMCTL_LOG"
if [ "$1" = mask ] && [ -n "${FAKE_MASK_FAIL:-}" ]; then
  echo "Failed to mask unit: Access denied" >&2
  exit 1
fi
if [ "$1" = start ]; then
  [ -n "${FAKE_START_FAIL:-}" ] && exit 1
  if [ -n "${FAKE_PORT:-}" ]; then
    mkdir -p "$WARPBUILD_BAZEL_CACHE_ROOT/run/warpbuild-bazel-cache"
    printf '%s\n' "$FAKE_PORT" >"$WARPBUILD_BAZEL_CACHE_ROOT/run/warpbuild-bazel-cache/port"
  fi
fi
exit 0
`

type host struct {
	t      *testing.T
	root   string
	agentd string
	log    string
}

func newHost(t *testing.T, rc string) *host {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the setup script runs on Linux")
	}
	for _, tool := range []string{"bash", "curl", "sed", "install"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	if out, _ := exec.Command("curl", "-V").Output(); !strings.Contains(string(out), "HTTP2") {
		t.Skip("curl has no HTTP/2")
	}
	h := &host{t: t, root: t.TempDir()}
	bin := t.TempDir()
	h.agentd = filepath.Join(bin, "warpbuild-agentd")
	h.log = filepath.Join(bin, "systemctl.log")
	h.write(h.agentd, newAgentd, 0o755)
	h.write(filepath.Join(bin, "systemctl"), fakeSystemctl, 0o755)
	if err := os.MkdirAll(filepath.Join(h.root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rc != "" {
		h.write(filepath.Join(h.root, "etc", "bazel.bazelrc"), rc, 0o644)
	}

	return h
}

func (h *host) write(path, content string, mode os.FileMode) {
	h.t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) read(rel string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, rel))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}

	return string(b)
}

func (h *host) systemctl() string {
	b, _ := os.ReadFile(h.log)
	return string(b)
}

func (h *host) run(env map[string]string) string {
	h.t.Helper()
	script, err := filepath.Abs("../../tools/addons/bazel_cache_setup_linux.sh")
	if err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + h.t.TempDir(),
		"WARPBUILD_BAZEL_CACHE_ROOT=" + h.root, "WARPBUILD_BAZEL_CACHE_SUDO=",
		"WARPBUILD_BAZEL_CACHE_AGENTD=" + h.agentd,
		"WARPBUILD_BAZEL_CACHE_SYSTEMCTL=" + filepath.Join(filepath.Dir(h.agentd), "systemctl"),
		"WARPBUILD_BAZEL_CACHE_WAIT_SECONDS=1", "FAKE_SYSTEMCTL_LOG=" + h.log,
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("the setup script failed: %v\n%s", err, out)
	}

	return string(out)
}

func block(port string) string {
	return begin + "\ncommon --remote_cache=grpc://127.0.0.1:" + port + "\ncommon --experimental_remote_cache_eviction_retries=5\n" + end + "\n"
}

func TestBazelCacheSetupWritesConfig(t *testing.T) {
	port := cacheServer(t)
	h := newHost(t, otherRC)

	h.run(map[string]string{"FAKE_PORT": port, "WARPBUILD_BAZEL_CACHE_WRITE": "true"})
	out := h.run(map[string]string{"FAKE_PORT": port, "WARPBUILD_BAZEL_CACHE_WRITE": "true"})

	if got, want := h.read("etc/bazel.bazelrc"), otherRC+block(port); got != want {
		t.Fatalf("bazelrc:\n%s\nwant:\n%s", got, want)
	}
	if got := h.read("etc/warpbuild/bazel-cache.env"); got != "WRITE=true\n" {
		t.Fatalf("env file = %q", got)
	}
	unit := h.read("run/systemd/system/warpbuild-bazel-cache.service")
	for _, line := range []string{
		"ExecStart=" + h.agentd + " cache serve",
		"ExecStop=" + h.agentd + " cache finish",
		"Restart=on-failure",
		"TimeoutStopSec=30",
		`After=network-online.target mnt-warpbuild\x2dcache.mount`,
	} {
		if !strings.Contains(unit, line+"\n") {
			t.Errorf("the unit lacks %q:\n%s", line, unit)
		}
	}
	calls := "daemon-reload\nmask --runtime --now fstrim.timer fstrim.service\nstart warpbuild-bazel-cache.service\n"
	if got, want := h.systemctl(), strings.Repeat(calls, 2); got != want {
		t.Fatalf("systemctl calls:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(out, "configured at 127.0.0.1:"+port+"; this job's cache is saved") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestBazelCacheSetupReadOnly(t *testing.T) {
	port := cacheServer(t)
	for _, write := range []string{"false", "yes", ""} {
		h := newHost(t, "")
		out := h.run(map[string]string{"FAKE_PORT": port, "WARPBUILD_BAZEL_CACHE_WRITE": write})
		if got := h.read("etc/warpbuild/bazel-cache.env"); got != "WRITE=false\n" {
			t.Fatalf("WRITE=%q: env file = %q", write, got)
		}
		if got := h.read("etc/bazel.bazelrc"); got != block(port) {
			t.Fatalf("WRITE=%q: bazelrc = %q", write, got)
		}
		if !strings.Contains(out, "read only") {
			t.Fatalf("WRITE=%q: output:\n%s", write, out)
		}
	}
}

func TestBazelCacheSetupWhenFstrimWillNotStop(t *testing.T) {
	port := cacheServer(t)
	h := newHost(t, otherRC)
	out := h.run(map[string]string{"FAKE_PORT": port, "FAKE_MASK_FAIL": "1"})
	if !strings.Contains(out, "WARNING: could not stop fstrim") || !strings.Contains(out, "Access denied") || !strings.Contains(out, "configured at") {
		t.Fatalf("output:\n%s", out)
	}
	if got := h.read("etc/bazel.bazelrc"); got != otherRC+block(port) {
		t.Fatalf("bazelrc:\n%s", got)
	}
}

func TestBazelCacheSetupReplacesTheBlock(t *testing.T) {
	port := cacheServer(t)
	h := newHost(t, otherRC+block("1")+"test --test_output=errors")
	h.run(map[string]string{"FAKE_PORT": port})
	if got, want := h.read("etc/bazel.bazelrc"), otherRC+"test --test_output=errors\n"+block(port); got != want {
		t.Fatalf("bazelrc:\n%s\nwant:\n%s", got, want)
	}
}

func TestBazelCacheSetupSkips(t *testing.T) {
	good := cacheServer(t)
	cases := map[string]struct {
		env     map[string]string
		agentd  string
		started bool
		says    string
	}{
		"no agentd":           {env: map[string]string{"FAKE_PORT": good, "WARPBUILD_BAZEL_CACHE_AGENTD": "/nonexistent/warpbuild-agentd"}, says: "not found"},
		"agentd before M1":    {env: map[string]string{"FAKE_PORT": good}, agentd: oldAgentd, says: "has no cache command"},
		"unit does not start": {env: map[string]string{"FAKE_PORT": good, "FAKE_START_FAIL": "1"}, started: true, says: "did not start"},
		"no port":             {env: map[string]string{}, started: true, says: "wrote no port"},
		"nothing listens":     {env: map[string]string{"FAKE_PORT": closedPort(t)}, started: true, says: "did not answer"},
		"unavailable":         {env: map[string]string{"FAKE_PORT": unavailable(t)}, started: true, says: "grpc-status: 14"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, rc := range []string{otherRC, otherRC + block("1")} {
				h := newHost(t, rc)
				if tc.agentd != "" {
					h.write(h.agentd, tc.agentd, 0o755)
				}

				out := h.run(tc.env)

				if !strings.Contains(out, "Bazel remote cache not configured") || !strings.Contains(out, tc.says) {
					t.Fatalf("output:\n%s", out)
				}
				if got := h.read("etc/bazel.bazelrc"); got != otherRC {
					t.Fatalf("bazelrc:\n%s", got)
				}
				if stopped := strings.Contains(h.systemctl(), "stop warpbuild-bazel-cache.service\n"); stopped != tc.started {
					t.Fatalf("systemctl calls:\n%s", h.systemctl())
				}
			}
		})
	}
}

func TestBazelCacheSetupSkipsWhenBackendCoreSaysSo(t *testing.T) {
	good := cacheServer(t)
	for _, rc := range []string{otherRC, otherRC + block("1")} {
		h := newHost(t, rc)

		out := h.run(map[string]string{"FAKE_PORT": good, "WARPBUILD_BAZEL_CACHE_SKIP": "org_not_allowed"})

		if !strings.Contains(out, "[bazel-cache] Bazel remote cache not configured: org_not_allowed\n") {
			t.Fatalf("output:\n%s", out)
		}
		if got := h.read("etc/bazel.bazelrc"); got != otherRC {
			t.Fatalf("bazelrc:\n%s", got)
		}
		if calls := h.systemctl(); calls != "" {
			t.Fatalf("systemctl calls:\n%s", calls)
		}
		for _, f := range []string{"run/systemd/system/warpbuild-bazel-cache.service", "etc/warpbuild/bazel-cache.env"} {
			if got := h.read(f); got != "" {
				t.Fatalf("wrote %s:\n%s", f, got)
			}
		}
	}
}
