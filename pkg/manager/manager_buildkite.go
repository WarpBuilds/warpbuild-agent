package manager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

type BuildkiteOptions struct {
	Binary      string `json:"binary"`
	BuildPath   string `json:"build_path"`
	PluginsPath string `json:"plugins_path"`
	StdoutFile  string `json:"stdout_file"`
	StderrFile  string `json:"stderr_file"`
	// Job holds the agent token, so it stays out of JSON.
	Job *warpbuild.CommonsBuildkiteApplicationDetails `json:"-"`
}

const (
	buildkiteStdoutLogName = "runner.buildkite.stdout.log"
	buildkiteStderrLogName = "runner.buildkite.stderr.log"
	// buildkite-agent exits with this code when the job is finished, cancelled or taken by another agent.
	buildkiteJobNotAvailable = 27
	// Buildkite sends no event for a job that is cancelled before a VM takes it. With this reason, the backend can close
	// the job's row.
	cleanupReasonJobNotAvailable = "job_not_available"
)

var (
	// buildkiteAgent is where the runner images install buildkite-agent.
	buildkiteAgent = func() string {
		if runtime.GOOS == "windows" {
			return `C:\buildkite-agent\bin\buildkite-agent.exe`
		}
		return "/usr/local/bin/buildkite-agent"
	}()
	// imageEnvironment holds the Linux image's variables, such as the PATH to its tools.
	imageEnvironment = "/etc/environment"
	// The backend deletes a VM that has not called the pre_hook within 2 minutes of its assignment.
	preHookWait  = time.Minute
	preHookRetry = 2 * time.Second
	// By default, buildkite-agent gives a cancelled job 10 seconds to stop and 5 more to send its log.
	buildkiteStopWait = 30 * time.Second
)

func (a *agentImpl) handleBuildkiteAllocation(ctx context.Context, opts *StartAgentOptions, allocationDetails *warpbuild.CommonsRunnerInstanceAllocationDetails) error {
	job := allocationDetails.BuildkiteApplicationDetails
	// Without a job id, buildkite-agent would take any job of its queue.
	if job.GetJobId() == "" || job.GetAgentToken() == "" {
		log.Logger().Warnf("assigned allocation missing Buildkite application details; retrying in %s", Interval)
		return nil
	}

	m := NewManager(&ManagerOptions{Provider: ProviderBuildkite, Buildkite: newBuildkiteOptions(job, runnerLogDir(opts.Manager))})
	startRunnerOutput, err := m.StartRunner(ctx, &StartRunnerOptions{AgentOptions: a.opts})
	if err != nil {
		return err
	}
	return a.writeExitFile(ctx, startRunnerOutput)
}

func newBuildkiteOptions(job *warpbuild.CommonsBuildkiteApplicationDetails, logDir string) *BuildkiteOptions {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == "/" {
		home = os.TempDir()
	}
	buildPath := filepath.Join(home, "work")
	if runtime.GOOS == "windows" {
		// The GitHub runner's work folder on Windows. Its path is short, for the Windows limit on path length.
		buildPath = `C:\a`
	}
	return &BuildkiteOptions{
		Binary:      buildkiteAgent,
		BuildPath:   buildPath,
		PluginsPath: filepath.Join(home, ".warpbuild", "buildkite", "plugins"),
		StdoutFile:  filepath.Join(logDir, buildkiteStdoutLogName),
		StderrFile:  filepath.Join(logDir, buildkiteStderrLogName),
		Job:         job,
	}
}

// runnerLogDir is the folder of the runner's log files in the settings.
func runnerLogDir(m *ManagerOptions) string {
	switch {
	case m.GithubCRI != nil:
		return filepath.Dir(m.GithubCRI.StdoutFile)
	case m.GithubWindowsCRI != nil:
		return filepath.Dir(m.GithubWindowsCRI.StdoutFile)
	case m.Github != nil:
		return filepath.Dir(m.Github.StdoutFile)
	}
	return os.TempDir()
}

type buildkiteManager struct {
	opts *ManagerOptions
}

var _ IManager = &buildkiteManager{}

func newBuildkiteManager(opts *ManagerOptions) IManager {
	return &buildkiteManager{opts: opts}
}

// StartRunner runs buildkite-agent for one job. Every end of the job is a completed run: an agent that started again
// would get the same job.
func (m *buildkiteManager) StartRunner(ctx context.Context, opts *StartRunnerOptions) (*StartRunnerOutput, error) {
	reason, err := m.run(ctx, opts)
	if err != nil {
		log.Logger().Errorf("buildkite: %v", err)
	}

	for _, hook := range GetHooks[IPostEndHook]() {
		if err := hook.PostEndHook(ctx, &PostEndHookOptions{StartRunnerOptions: opts, ManagerOptions: m.opts, CleanupReason: reason}); err != nil {
			log.Logger().Errorf("error running post-end hook %s: %v", hook.HookID(), err)
		}
	}

	return &StartRunnerOutput{RunCompletedSuccessfully: true}, nil
}

func (m *buildkiteManager) run(ctx context.Context, opts *StartRunnerOptions) (cleanupReason string, err error) {
	b := m.opts.Buildkite
	if _, err := os.Stat(b.Binary); err != nil {
		return "", fmt.Errorf("buildkite-agent is not installed: %w", err)
	}
	for _, dir := range []string{b.BuildPath, b.PluginsPath, filepath.Dir(b.StdoutFile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	stdout, err := openFile(b.StdoutFile)
	if err != nil {
		return "", err
	}
	defer stdout.Close()
	stderr, err := openFile(b.StderrFile)
	if err != nil {
		return "", err
	}
	defer stderr.Close()

	for _, hook := range GetHooks[IPreStartHook]() {
		if err := hook.PreStartHook(ctx, &PreStartHookOptions{StartRunnerOptions: opts, ManagerOptions: m.opts}); err != nil {
			return "", fmt.Errorf("pre-start hook %s: %w", hook.HookID(), err)
		}
	}

	// A job that is not started stays in Buildkite's queue, and the backend starts a new VM for it.
	if err := reportJobStart(ctx, opts.AgentOptions); err != nil {
		return "", fmt.Errorf("the job is not started, the pre_hook failed: %w", err)
	}

	cmd := buildkiteCommand(ctx, b)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	variables := b.Job.GetVariables()
	names := slices.Sorted(maps.Keys(variables))
	cmd.Env = os.Environ()
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"="+variables[name])
	}
	cmd.Env = append(cmd.Env, "BUILDKITE_AGENT_TOKEN="+b.Job.GetAgentToken())
	if runtime.GOOS != "windows" {
		// On the first SIGTERM, buildkite-agent waits for the job to end. On SIGQUIT, it cancels the job.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGQUIT) }
	}
	cmd.WaitDelay = buildkiteStopWait

	log.Logger().Infof("buildkite: running %s with BUILDKITE_AGENT_TOKEN and the job's variables %s", cmd, strings.Join(names, ", "))
	err = cmd.Run()
	if cmd.ProcessState == nil {
		return "", fmt.Errorf("could not start buildkite-agent: %w", err)
	}
	switch code := cmd.ProcessState.ExitCode(); code {
	case 0:
		log.Logger().Infof("buildkite: buildkite-agent exited with code 0")
	case buildkiteJobNotAvailable:
		log.Logger().Infof("buildkite: buildkite-agent exited with code %d: job %s is no longer available", code, b.Job.GetJobId())
		return cleanupReasonJobNotAvailable, nil
	default:
		log.Logger().Errorf("buildkite: buildkite-agent exited with code %d: %v", code, err)
	}
	return "", nil
}

func buildkiteCommand(ctx context.Context, b *BuildkiteOptions) *exec.Cmd {
	args := []string{
		"start",
		"--acquire-job", b.Job.GetJobId(),
		"--name", b.Job.GetAgentName(),
		"--tags", strings.Join(b.Job.GetTags(), ","),
		"--build-path", b.BuildPath,
		"--plugins-path", b.PluginsPath,
		"--no-color",
	}
	if runtime.GOOS != "linux" {
		return exec.CommandContext(ctx, b.Binary, args...)
	}
	// Bash, not a Go parser, so that $HOME in the image's variables expands.
	script := `set -a; . "$1"; set +a; shift; exec "$@"`
	return exec.CommandContext(ctx, "/bin/bash", append([]string{"-c", script, "buildkite-agent", imageEnvironment, b.Binary}, args...)...)
}

// reportJobStart calls the pre_hook, which tells the backend that the VM runs its job.
func reportJobStart(ctx context.Context, agent *AgentOptions) error {
	ctx, cancel := context.WithTimeout(ctx, preHookWait)
	defer cancel()
	header := http.Header{"Authorization": {"Bearer " + agent.RunnerVerificationToken}}
	for {
		_, err := PostRunnerInstance(ctx, agent, "pre_hook", header, []byte("{}"))
		if err == nil {
			return nil
		}
		log.Logger().Warnf("buildkite: pre_hook failed: %v", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(preHookRetry):
		}
	}
}

// PostRunnerInstance posts a JSON body to <HostURL>/runners_instance/<ID>/<route>. It sends the Accept and User-Agent
// of the generated client, so that the backend and anything in front of it see the same client in every call. Any
// 2xx answer is a success, and the answer's body is closed.
func PostRunnerInstance(ctx context.Context, agent *AgentOptions, route string, header http.Header, body []byte) (*http.Response, error) {
	endpoint := fmt.Sprintf("%s/runners_instance/%s/%s", agent.HostURL, url.PathEscape(agent.ID), route)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", warpbuild.NewConfiguration().UserAgent)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(answer))
	}
	return resp, nil
}
