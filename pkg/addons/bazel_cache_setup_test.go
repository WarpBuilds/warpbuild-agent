package addons_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	begin    = "# BEGIN warpbuild bazel cache"
	end      = "# END warpbuild bazel cache"
	otherRC  = "build --jobs=8\n"
	fakePort = "41234"
	unitPath = "run/systemd/system/warpbuild-bazel-cache.service"
)

const newAgentd = `#!/bin/sh
[ "$*" = "cache serve --help" ] && printf 'Serve REAPI on 127.0.0.1\n\nUsage:\n  agentd cache serve [flags]\n'
exit 0
`

const oldAgentd = `#!/bin/sh
printf 'Manages runner lifecycle\n\nUsage:\n  agentd [flags]\n'
exit 0
`

// A start that succeeds stands for a cache serve that sent READY, which it does only after writing the port file.
const fakeSystemctl = `#!/bin/sh
echo "$*" >>"$FAKE_SYSTEMCTL_LOG"
if [ "$1" = mask ] && [ -n "${FAKE_MASK_FAIL:-}" ]; then
  echo "Failed to mask unit: Access denied" >&2
  exit 1
fi
if [ "$1" = start ]; then
  [ -n "${FAKE_START_FAIL:-}" ] && exit 1
  mkdir -p "$WARPBUILD_BAZEL_CACHE_ROOT/run/warpbuild-bazel-cache"
  echo ` + fakePort + ` >"$WARPBUILD_BAZEL_CACHE_ROOT/run/warpbuild-bazel-cache/port"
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
	for _, tool := range []string{"bash", "sed", "install"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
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
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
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
	return begin + "\n# Needs Bazel 6.3 or later. To turn this off, remove bazel.cache=true from runs-on.\ncommon --remote_cache=grpc://127.0.0.1:" + port +
		"\ncommon --experimental_remote_cache_eviction_retries=5\n" + end + "\n"
}

var bazelrcs = map[string]string{"no block": otherRC, "a leftover block": otherRC + block("1")}

func TestBazelCacheSetupWritesConfig(t *testing.T) {
	h := newHost(t, otherRC)

	h.run(map[string]string{"WARPBUILD_BAZEL_CACHE_WRITE": "true"})
	out := h.run(map[string]string{"WARPBUILD_BAZEL_CACHE_WRITE": "true"})

	unit := h.read(unitPath)
	for _, line := range []string{
		"Type=notify",
		"Environment=WARPBUILD_BAZEL_CACHE_WRITE=true",
		"ExecStart=" + h.agentd + " cache serve",
		"ExecStop=" + h.agentd + " cache finish",
		"Restart=on-failure",
		"TimeoutStartSec=1",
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
	if !strings.Contains(out, "configured at 127.0.0.1:"+fakePort+" for Bazel 6.3 or later; this job's cache is saved") {
		t.Fatalf("output:\n%s", out)
	}
	if got := h.read("etc/bazel.bazelrc"); got != otherRC {
		t.Fatalf("the script changed the bazelrc, which cache serve writes:\n%s", got)
	}
}

func TestBazelCacheSetupReadOnly(t *testing.T) {
	for _, write := range []string{"false", "yes", ""} {
		t.Run("WRITE="+write, func(t *testing.T) {
			h := newHost(t, "")
			out := h.run(map[string]string{"WARPBUILD_BAZEL_CACHE_WRITE": write})
			if unit := h.read(unitPath); !strings.Contains(unit, "\nEnvironment=WARPBUILD_BAZEL_CACHE_WRITE=false\n") {
				t.Fatalf("unit:\n%s", unit)
			}
			if !strings.Contains(out, "read only") {
				t.Fatalf("output:\n%s", out)
			}
			if got := h.read("etc/bazel.bazelrc"); got != "" {
				t.Fatalf("the script wrote a bazelrc:\n%s", got)
			}
		})
	}
}

func TestBazelCacheSetupWhenFstrimWillNotStop(t *testing.T) {
	h := newHost(t, otherRC)
	out := h.run(map[string]string{"FAKE_MASK_FAIL": "1"})
	if !strings.Contains(out, "WARNING: could not stop fstrim") || !strings.Contains(out, "Access denied") || !strings.Contains(out, "configured at") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestBazelCacheSetupLeavesTheBlockToServe(t *testing.T) {
	rc := otherRC + block("1") + "test --test_output=errors"
	h := newHost(t, rc)
	h.run(nil)
	if got := h.read("etc/bazel.bazelrc"); got != rc {
		t.Fatalf("bazelrc:\n%s\nwant it as it was:\n%s", got, rc)
	}
}

func TestBazelCacheSetupSkips(t *testing.T) {
	abort := filepath.Join(t.TempDir(), "abort.sh")
	if err := os.WriteFile(abort, []byte("install() { exit 3; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		env     map[string]string
		agentd  string
		started bool
		says    string
	}{
		"no agentd":                  {env: map[string]string{"WARPBUILD_BAZEL_CACHE_AGENTD": "/nonexistent/warpbuild-agentd"}, says: "not found"},
		"agentd before M1":           {agentd: oldAgentd, says: "has no cache command"},
		"unit does not become ready": {env: map[string]string{"FAKE_START_FAIL": "1"}, started: true, says: "warpbuild-bazel-cache.service did not become ready"},
		"setup aborts":               {env: map[string]string{"BASH_ENV": abort}, says: "setup aborted (exit 3)"},
	}
	for name, tc := range cases {
		for rcName, rc := range bazelrcs {
			t.Run(name+", "+rcName, func(t *testing.T) {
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
			})
		}
	}
}

func TestBazelCacheSetupKeepsABazelrcItCannotRead(t *testing.T) {
	rc := otherRC + block("1")
	h := newHost(t, rc)
	path := filepath.Join(h.root, "etc", "bazel.bazelrc")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("this user can read any file")
	}

	out := h.run(map[string]string{"FAKE_START_FAIL": "1"})

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Bazel remote cache not configured: warpbuild-bazel-cache.service did not become ready") {
		t.Fatalf("output:\n%s", out)
	}
	if got := h.read("etc/bazel.bazelrc"); got != rc {
		t.Fatalf("bazelrc:\n%s", got)
	}
}

func TestBazelCacheSetupSkipsWhenBackendCoreSaysSo(t *testing.T) {
	for name, rc := range bazelrcs {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, rc)

			out := h.run(map[string]string{"WARPBUILD_BAZEL_CACHE_SKIP": "org_not_allowed"})

			if !strings.Contains(out, "[bazel-cache] Bazel remote cache not configured: org_not_allowed\n") {
				t.Fatalf("output:\n%s", out)
			}
			if got := h.read("etc/bazel.bazelrc"); got != otherRC {
				t.Fatalf("bazelrc:\n%s", got)
			}
			if calls := h.systemctl(); calls != "" {
				t.Fatalf("systemctl calls:\n%s", calls)
			}
			if got := h.read(unitPath); got != "" {
				t.Fatalf("wrote the unit:\n%s", got)
			}
		})
	}
}
