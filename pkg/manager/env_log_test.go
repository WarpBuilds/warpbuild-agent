package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

// The logger can be set only once in a process, so every test in this package logs to
// agentLog, where a test can read it.
var agentLog string

func TestMain(m *testing.M) {
	f, err := os.CreateTemp("", "warpbuild-agentd-*.log")
	if err != nil {
		panic(err)
	}
	f.Close()
	agentLog = f.Name()
	if _, err := log.Init(&log.InitOptions{StdoutFile: agentLog}); err != nil {
		panic(err)
	}
	code := m.Run()
	os.Remove(agentLog)
	os.Exit(code)
}

func logged(t *testing.T, run func()) string {
	t.Helper()
	before, err := os.Stat(agentLog)
	if err != nil {
		t.Fatal(err)
	}
	run()
	data, err := os.ReadFile(agentLog)
	if err != nil {
		t.Fatal(err)
	}
	return string(data[before.Size():])
}

func TestStartRunnerLogsEnvNamesNotValues(t *testing.T) {
	t.Setenv("WARPBUILD_TEST_AGENT_ENV", "agent-env-secret")
	// The github manager sets the runner's variables in this process; this restores them.
	t.Setenv("WARPBUILD_TEST_RUNNER_ENV", "")
	dir := t.TempDir()

	for _, tc := range []struct {
		name  string
		opts  *ManagerOptions
		names []string
	}{
		{
			name: "github",
			opts: &ManagerOptions{Provider: ProviderGithub, Github: &GithubOptions{
				StdoutFile: filepath.Join(dir, "github.stdout"),
				StderrFile: filepath.Join(dir, "github.stderr"),
				RunnerDir:  dir,
				Script:     "true",
				Envs:       EnvironmentVariables{{Key: "WARPBUILD_TEST_RUNNER_ENV", Value: "runner-env-secret"}},
			}},
			names: []string{"WARPBUILD_TEST_RUNNER_ENV"},
		},
		{
			name: "github windows cri",
			opts: &ManagerOptions{Provider: ProviderGithubWindowsCRI, GithubWindowsCRI: &GithubWindowsCRIOptions{
				PassAllEnvs: true,
				StdoutFile:  filepath.Join(dir, "windows.stdout"),
				StderrFile:  filepath.Join(dir, "windows.stderr"),
				CMDOptions:  &CMDOptions{CMD: "true", Dir: dir, Envs: EnvironmentVariables{{Key: "WARPBUILD_TEST_CRI_ENV", Value: "runner-env-secret"}}},
			}},
			names: []string{"WARPBUILD_TEST_AGENT_ENV", "WARPBUILD_TEST_CRI_ENV"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := logged(t, func() {
				if _, err := NewManager(tc.opts).StartRunner(t.Context(), &StartRunnerOptions{JitToken: "jit-secret"}); err != nil {
					t.Fatal(err)
				}
			})
			for _, secret := range []string{"agent-env-secret", "runner-env-secret", "jit-secret"} {
				if strings.Contains(out, secret) {
					t.Errorf("the log holds the value %q", secret)
				}
			}
			for _, name := range tc.names {
				if !strings.Contains(out, name) {
					t.Errorf("the log does not name %s", name)
				}
			}
		})
	}
}
