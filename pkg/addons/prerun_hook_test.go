package addons_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// It keeps the request's body and answers with the response the test chose.
const fakeWget = `#!/bin/sh
for arg in "$@"; do
  case "$arg" in --post-file=*) cp "${arg#--post-file=}" "$FAKE_WGET_BODY" ;; esac
done
while [ $# -gt 1 ]; do
  [ "$1" = -O ] && cp "$FAKE_WGET_RESPONSE" "$2"
  shift
done
exit 0
`

func runPreHook(t *testing.T, response string) (out string, body map[string]any) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("prerun.sh runs on Linux and macOS")
	}
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	script, err := filepath.Abs("../../tools/github/hooks/prerun.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin, work := t.TempDir(), t.TempDir()
	sent, answer := filepath.Join(work, "sent.json"), filepath.Join(work, "answer.json")
	for path, content := range map[string]string{filepath.Join(bin, "wget"): fakeWget, answer: response, filepath.Join(work, "set_env"): ""} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = work
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + t.TempDir(),
		"RUNNER_NAME=warp-runner-1", "WARPBUILD_RUNNER_VERIFICATION_TOKEN=token", "WARPBUILD_HOST_URL=https://backend.example",
		"GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=1", "GITHUB_REPOSITORY=acme/shop", "GITHUB_REPOSITORY_ID=123",
		"GITHUB_REF=refs/heads/main", "GITHUB_REF_TYPE=branch", "GITHUB_ENV=" + filepath.Join(work, "set_env"),
		"FAKE_WGET_BODY=" + sent, "FAKE_WGET_RESPONSE=" + answer,
	}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("prerun.sh failed: %v\n%s", err, b)
	}
	raw, err := os.ReadFile(sent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("the hook's report is not JSON: %v\n%s", err, raw)
	}

	return string(b), body
}

// The backend sends the cache setup script only what the VM's copy of it can set up, and this is how it knows.
func TestPreHookNamesTheBuildCacheToolsItsSetupScriptKnows(t *testing.T) {
	_, body := runPreHook(t, `{}`)
	if got, want := body["build_cache_tools"], []any{"bazel", "turbo", "nx"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("build_cache_tools = %v, want %v", got, want)
	}
	if body["repository_id"] != "123" || body["vcs_workflow_run_id"] != "42" {
		t.Fatalf("the report: %v", body)
	}
	// The hook and the setup script travel in one bundle, so the hook names what that script goes through.
	script, err := os.ReadFile("../../tools/addons/bazel_cache_setup_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "\nfor tool in bazel turbo nx; do\n") {
		t.Error("the setup script no longer goes through bazel, turbo and nx, the tools the hook names")
	}
}

func TestPreHookPrintsTheBackendsNotices(t *testing.T) {
	const unsupported = "turbo.cache=true is not supported on this runner; the job runs without it"
	for name, tc := range map[string]struct {
		response string
		lines    []string
	}{
		"two notices": {response: `{"notices":["` + unsupported + `","bazel.cache=true is not supported on this runner; the job runs without it"]}`,
			lines: []string{unsupported, "bazel.cache=true is not supported on this runner; the job runs without it"}},
		"none":                  {response: `{}`},
		"null":                  {response: `{"notices":null}`},
		"not a list":            {response: `{"notices":"soon"}`},
		"an answer of no JSON":  {response: `<html>502</html>`},
		"beside a setup script": {response: `{"notices":["` + unsupported + `"],"setup_scripts":[]}`, lines: []string{unsupported}},
	} {
		t.Run(name, func(t *testing.T) {
			out, _ := runPreHook(t, tc.response)
			got := []string{}
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "not supported") || line == "null" || line == "soon" {
					got = append(got, line)
				}
			}
			if !reflect.DeepEqual(got, append([]string{}, tc.lines...)) {
				t.Fatalf("the hook printed %q, want %q; all of it:\n%s", got, tc.lines, out)
			}
			if !strings.Contains(out, "completed successfully") {
				t.Fatalf("output:\n%s", out)
			}
		})
	}
}
