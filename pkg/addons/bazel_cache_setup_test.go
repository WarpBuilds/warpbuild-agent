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
	begin         = "# BEGIN warpbuild bazel cache"
	end           = "# END warpbuild bazel cache"
	otherRC       = "build --jobs=8\n"
	fakePort      = "41234"
	fakeTurboPort = "41235"
	fakeNxPort    = "41236"
	unitPath      = "run/systemd/system/warpbuild-bazel-cache.service"
)

// The agentd of the release that brought the Bazel cache: its cache serve names no tools.
const newAgentd = `#!/bin/sh
[ "$*" = "cache serve --help" ] && printf 'Serve REAPI on 127.0.0.1\n\nUsage:\n  agentd cache serve [flags]\n'
exit 0
`

// What cache serve --help prints for its --tools flag. The command's own test holds it to this line.
const toolsFlagHelp = "      --tools strings   the build tools to serve, of bazel, turbo and nx (default [bazel])"

func agentdServing(flagHelp string) string {
	return `#!/bin/sh
[ "$*" = "cache serve --help" ] && cat <<'HELP'
Serve the tools' caches on 127.0.0.1; mount the repo's cache disk on the first data call

Usage:
  agentd cache serve [flags]

Flags:
  -h, --help            help for serve
` + flagHelp + `
HELP
exit 0
`
}

var (
	toolsAgentd = agentdServing(toolsFlagHelp)
	// The agentd of the releases that brought Turborepo's cache.
	turboAgentd = agentdServing("      --tools strings   the build tools to serve, of bazel and turbo (default [bazel])")
)

const oldAgentd = `#!/bin/sh
printf 'Manages runner lifecycle\n\nUsage:\n  agentd [flags]\n'
exit 0
`

// A start that succeeds stands for a cache serve that sent READY, which it does only after writing a port file for
// each tool it serves: Bazel's alone when it is given no --tools.
const fakeSystemctl = `#!/bin/sh
echo "$*" >>"$FAKE_SYSTEMCTL_LOG"
if [ "$1" = mask ] && [ -n "${FAKE_MASK_FAIL:-}" ]; then
  echo "Failed to mask unit: Access denied" >&2
  exit 1
fi
if [ "$1" = start ]; then
  [ -n "${FAKE_START_FAIL:-}" ] && exit 1
  run="$WARPBUILD_BAZEL_CACHE_ROOT/run/warpbuild-bazel-cache"
  mkdir -p "$run"
  flags="$(sed -n 's/^ExecStart=.* cache serve//p' "$WARPBUILD_BAZEL_CACHE_ROOT/run/systemd/system/warpbuild-bazel-cache.service")"
  case "$flags" in "" | *bazel*) echo ` + fakePort + ` >"$run/port" ;; esac
  case "$flags" in *turbo*) [ -n "${FAKE_NO_TURBO_PORT:-}" ] || echo ` + fakeTurboPort + ` >"$run/turbo-port" ;; esac
  case "$flags" in *nx*) [ -n "${FAKE_NO_NX_PORT:-}" ] || echo ` + fakeNxPort + ` >"$run/nx-port" ;; esac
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

const (
	turboEnv = "TURBO_API=http://127.0.0.1:" + fakeTurboPort + "\nTURBO_TOKEN=warpbuild\nTURBO_TEAM=warpbuild\n"
	nxEnv    = "NX_SELF_HOSTED_REMOTE_CACHE_SERVER=http://127.0.0.1:" + fakeNxPort + "\n"
)

// githubEnv is the file GitHub's runner reads a job's environment from, as a hook finds it: there, and maybe not empty.
func githubEnv(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "set_env")
	if err := os.WriteFile(path, []byte("WARPBUILD_GITHUB_RESULTS_URL=https://results.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestBuildCacheSetupWiresTheToolsTheLabelsAskedFor(t *testing.T) {
	const kept = "WARPBUILD_GITHUB_RESULTS_URL=https://results.example\n"
	bazelLine := "[bazel-cache] Bazel remote cache configured at 127.0.0.1:" + fakePort + " for Bazel 6.3 or later; this job's cache is saved\n"
	turboLine := "[turbo-cache] Turborepo remote cache configured at 127.0.0.1:" + fakeTurboPort + "; this job's cache is saved\n"
	nxLine := "[nx-cache] Nx remote cache configured at 127.0.0.1:" + fakeNxPort + "; this job's cache is saved\n"
	for name, tc := range map[string]struct {
		tools, agentd, flags, out, env string
		unset                          bool
	}{
		"all three":                        {tools: "bazel,turbo,nx", agentd: toolsAgentd, flags: " --tools bazel,turbo,nx", out: bazelLine + turboLine + nxLine, env: kept + turboEnv + nxEnv},
		"Bazel and Turborepo":              {tools: "bazel,turbo", agentd: toolsAgentd, flags: " --tools bazel,turbo", out: bazelLine + turboLine, env: kept + turboEnv},
		"Turborepo and Nx":                 {tools: "nx,turbo", agentd: toolsAgentd, flags: " --tools turbo,nx", out: turboLine + nxLine, env: kept + turboEnv + nxEnv},
		"Turborepo alone":                  {tools: "turbo", agentd: toolsAgentd, flags: " --tools turbo", out: turboLine, env: kept + turboEnv},
		"Nx alone":                         {tools: "nx", agentd: toolsAgentd, flags: " --tools nx", out: nxLine, env: kept + nxEnv},
		"Bazel alone":                      {tools: "bazel", agentd: toolsAgentd, flags: " --tools bazel", out: bazelLine, env: kept},
		"none named, by an older backend":  {unset: true, agentd: toolsAgentd, flags: " --tools bazel", out: bazelLine, env: kept},
		"a tool this script does not know": {tools: "bazel,gradle", agentd: toolsAgentd, flags: " --tools bazel", out: bazelLine, env: kept},
		"both, on an agentd that serves only Bazel": {
			tools: "bazel,turbo", agentd: newAgentd, env: kept,
			out: "[turbo-cache] Turborepo remote cache not configured: AGENTD does not serve it\n" + bazelLine,
		},
		"all three, on an agentd that serves Bazel and Turborepo": {
			tools: "bazel,turbo,nx", agentd: turboAgentd, flags: " --tools bazel,turbo", env: kept + turboEnv,
			out: "[nx-cache] Nx remote cache not configured: AGENTD does not serve it\n" + bazelLine + turboLine,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, otherRC)
			h.write(h.agentd, tc.agentd, 0o755)
			env := map[string]string{"WARPBUILD_BAZEL_CACHE_WRITE": "true", "GITHUB_ENV": githubEnv(t)}
			if !tc.unset {
				env["WARPBUILD_BUILD_CACHE_TOOLS"] = tc.tools
			}

			out := h.run(env)

			if want := strings.ReplaceAll(tc.out, "AGENTD", h.agentd); out != want {
				t.Fatalf("output:\n%s\nwant:\n%s", out, want)
			}
			if unit := h.read(unitPath); !strings.Contains(unit, "\nExecStart="+h.agentd+" cache serve"+tc.flags+"\n") {
				t.Fatalf("unit:\n%s\nwant cache serve%s", unit, tc.flags)
			}
			if got := readFile(t, env["GITHUB_ENV"]); got != tc.env {
				t.Fatalf("the job's environment file:\n%s\nwant:\n%s", got, tc.env)
			}
			if got := h.read("etc/bazel.bazelrc"); got != otherRC {
				t.Fatalf("the script changed the bazelrc, which cache serve writes:\n%s", got)
			}
		})
	}
}

// An agentd that cannot serve the one tool asked for is not started: its cache serve would set Bazel's cache up, which
// stops a Bazel older than 6.3 in a job that asked for nothing of Bazel's.
func TestBuildCacheSetupStartsNothingItWasNotAskedFor(t *testing.T) {
	for tool, says := range map[string]string{"turbo": "[turbo-cache] Turborepo", "nx": "[nx-cache] Nx"} {
		for name, rc := range bazelrcs {
			t.Run(tool+", "+name, func(t *testing.T) {
				h := newHost(t, rc)
				env := map[string]string{"WARPBUILD_BUILD_CACHE_TOOLS": tool, "GITHUB_ENV": githubEnv(t)}

				out := h.run(env)

				if want := says + " remote cache not configured: " + h.agentd + " does not serve it\n"; out != want {
					t.Fatalf("output:\n%s\nwant:\n%s", out, want)
				}
				if calls, unit := h.systemctl(), h.read(unitPath); calls != "" || unit != "" {
					t.Fatalf("systemctl calls:\n%s\nunit:\n%s", calls, unit)
				}
				if got := h.read("etc/bazel.bazelrc"); got != otherRC {
					t.Fatalf("bazelrc:\n%s", got)
				}
				if got := readFile(t, env["GITHUB_ENV"]); strings.Contains(got, "TURBO") || strings.Contains(got, "NX_") {
					t.Fatalf("the job's environment file:\n%s", got)
				}
			})
		}
	}
}

func TestBuildCacheSetupTellsEveryToolWhyThereIsNoCache(t *testing.T) {
	for name, tc := range map[string]struct {
		env     map[string]string
		reason  string
		started bool
	}{
		"backend-core says so":       {env: map[string]string{"WARPBUILD_BAZEL_CACHE_SKIP": "timed_out"}, reason: "timed_out"},
		"unit does not become ready": {env: map[string]string{"FAKE_START_FAIL": "1"}, reason: "warpbuild-bazel-cache.service did not become ready", started: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, otherRC+block("1"))
			h.write(h.agentd, toolsAgentd, 0o755)
			env := map[string]string{"WARPBUILD_BUILD_CACHE_TOOLS": "bazel,turbo,nx", "GITHUB_ENV": githubEnv(t)}
			for k, v := range tc.env {
				env[k] = v
			}

			out := h.run(env)

			want := "[bazel-cache] Bazel remote cache not configured: " + tc.reason + "\n[turbo-cache] Turborepo remote cache not configured: " + tc.reason +
				"\n[nx-cache] Nx remote cache not configured: " + tc.reason + "\n"
			if out != want {
				t.Fatalf("output:\n%s\nwant:\n%s", out, want)
			}
			if got := h.read("etc/bazel.bazelrc"); got != otherRC {
				t.Fatalf("bazelrc:\n%s", got)
			}
			if got := readFile(t, env["GITHUB_ENV"]); strings.Contains(got, "TURBO") || strings.Contains(got, "NX_") {
				t.Fatalf("the job's environment file:\n%s", got)
			}
			if stopped := strings.Contains(h.systemctl(), "stop warpbuild-bazel-cache.service\n"); stopped != tc.started {
				t.Fatalf("systemctl calls:\n%s", h.systemctl())
			}
		})
	}
}

// Turborepo and Nx learn of their caches from the job's environment alone, so a job that cannot be told has none.
// Bazel's is set up all the same.
func TestBuildCacheSetupWithoutAWayToTellTurborepoOrNx(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone", "set_env")
	for name, tc := range map[string]struct {
		env  map[string]string
		says string
	}{
		"no environment file is named":      {says: "the job's environment file cannot be written"},
		"the environment file is not there": {env: map[string]string{"GITHUB_ENV": missing}, says: "the job's environment file cannot be written"},
		"cache serve left no port":          {env: map[string]string{"GITHUB_ENV": githubEnv(t), "FAKE_NO_TURBO_PORT": "1", "FAKE_NO_NX_PORT": "1"}, says: "cache serve named no port"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, otherRC)
			h.write(h.agentd, toolsAgentd, 0o755)
			env := map[string]string{"WARPBUILD_BUILD_CACHE_TOOLS": "bazel,turbo,nx"}
			for k, v := range tc.env {
				env[k] = v
			}

			out := h.run(env)

			if !strings.Contains(out, "[turbo-cache] Turborepo remote cache not configured: "+tc.says+"\n") ||
				!strings.Contains(out, "[nx-cache] Nx remote cache not configured: "+tc.says+"\n") ||
				!strings.Contains(out, "[bazel-cache] Bazel remote cache configured at 127.0.0.1:"+fakePort) {
				t.Fatalf("output:\n%s", out)
			}
			if strings.Contains(h.systemctl(), "stop") {
				t.Fatalf("systemctl calls:\n%s", h.systemctl())
			}
			if _, err := os.Stat(missing); err == nil {
				t.Fatal("the script made the environment file")
			}
		})
	}
}

func TestBuildCacheSetupStopsAServerNoToolWasToldOf(t *testing.T) {
	h := newHost(t, otherRC)
	h.write(h.agentd, toolsAgentd, 0o755)

	out := h.run(map[string]string{"WARPBUILD_BUILD_CACHE_TOOLS": "turbo,nx"})

	if want := "[turbo-cache] Turborepo remote cache not configured: the job's environment file cannot be written\n" +
		"[nx-cache] Nx remote cache not configured: the job's environment file cannot be written\n"; out != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out, want)
	}
	if calls := h.systemctl(); !strings.HasSuffix(calls, "start warpbuild-bazel-cache.service\nstop warpbuild-bazel-cache.service\n") {
		t.Fatalf("systemctl calls:\n%s", calls)
	}
}

func TestBuildCacheSetupTellsAReadOnlyJobSo(t *testing.T) {
	h := newHost(t, "")
	h.write(h.agentd, toolsAgentd, 0o755)
	out := h.run(map[string]string{"WARPBUILD_BUILD_CACHE_TOOLS": "turbo,nx", "GITHUB_ENV": githubEnv(t)})
	if want := "[turbo-cache] Turborepo remote cache configured at 127.0.0.1:" + fakeTurboPort + "; read only: this job's writes are not saved\n" +
		"[nx-cache] Nx remote cache configured at 127.0.0.1:" + fakeNxPort + "; read only: this job's writes are not saved\n"; out != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out, want)
	}
	if unit := h.read(unitPath); !strings.Contains(unit, "\nEnvironment=WARPBUILD_BAZEL_CACHE_WRITE=false\n") {
		t.Fatalf("unit:\n%s", unit)
	}
}
