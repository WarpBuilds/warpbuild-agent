package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/redact"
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
	// With this reason, the backend can ask Buildkite whether the agent token is still valid.
	cleanupReasonAgentFailed = "agent_failed"
	maxCleanupDetail         = 300
	// A job's steps can also write to the stderr file of buildkite-agent, so the read of it needs a limit.
	buildkiteStderrTail = 64 << 10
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
	// unprintable matches colour codes, and the characters other than a line feed that unicode.IsPrint rejects.
	unprintable = regexp.MustCompile(`\x1b\[[\d;]*m|[^\pL\pM\pN\pP\pS \n]`)
	// Buildkite's tokens start with "bk", a few letters and "_", such as bkct_ for a cluster agent token.
	buildkiteToken = regexp.MustCompile(`bk[a-z]+_[\w.-]*`)
)

func (a *agentImpl) handleBuildkiteAllocation(ctx context.Context, opts *StartAgentOptions, allocationDetails *warpbuild.CommonsRunnerInstanceAllocationDetails) error {
	job := allocationDetails.BuildkiteApplicationDetails
	// Without a job id, buildkite-agent would take any job of its queue.
	if job.GetJobId() == "" || (!job.JobTokenRequired && job.GetAgentToken() == "") {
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
	post := &PostEndHookOptions{StartRunnerOptions: opts, ManagerOptions: m.opts}
	if err := m.run(ctx, post); err != nil {
		log.Logger().Errorf("buildkite: %v", err)
	}

	for _, hook := range GetHooks[IPostEndHook]() {
		if err := hook.PostEndHook(ctx, post); err != nil {
			log.Logger().Errorf("error running post-end hook %s: %v", hook.HookID(), err)
		}
	}

	return &StartRunnerOutput{RunCompletedSuccessfully: true}, nil
}

func (m *buildkiteManager) run(ctx context.Context, post *PostEndHookOptions) error {
	opts := post.StartRunnerOptions
	b := m.opts.Buildkite
	if _, err := os.Stat(b.Binary); err != nil {
		err = fmt.Errorf("buildkite-agent is not installed: %w", err)
		post.CleanupReason, post.CleanupDetail = cleanupReasonAgentFailed, cleanupDetailOf(err.Error())
		return err
	}
	for _, dir := range []string{b.BuildPath, b.PluginsPath, filepath.Dir(b.StdoutFile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	stdout, err := openFile(b.StdoutFile)
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderr, err := openFile(b.StderrFile)
	if err != nil {
		return err
	}
	defer stderr.Close()

	for _, hook := range GetHooks[IPreStartHook]() {
		if err := hook.PreStartHook(ctx, &PreStartHookOptions{StartRunnerOptions: opts, ManagerOptions: m.opts}); err != nil {
			return fmt.Errorf("pre-start hook %s: %w", hook.HookID(), err)
		}
	}

	// A job that is not started stays in Buildkite's queue, and the backend starts a new VM for it.
	token, err := reportJobStart(ctx, opts.AgentOptions, b.Job)
	if err != nil {
		return fmt.Errorf("the job is not started, the pre_hook failed: %w", err)
	}

	cmd := buildkiteCommand(ctx, b)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	variables := b.Job.GetVariables()
	names := slices.Sorted(maps.Keys(variables))
	cmd.Env = os.Environ()
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"="+variables[name])
	}
	start := observeBuildkiteStart(cmd, b)
	if start != nil {
		defer os.RemoveAll(filepath.Dir(start.Name()))
		defer start.Close()
	}
	cmd.Env = append(cmd.Env, "BUILDKITE_AGENT_TOKEN="+token)
	if runtime.GOOS != "windows" {
		// On the first SIGTERM, buildkite-agent waits for the job to end. On SIGQUIT, it cancels the job.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGQUIT) }
	}
	cmd.WaitDelay = buildkiteStopWait

	log.Logger().Infof("buildkite: running %s with BUILDKITE_AGENT_TOKEN and the job's variables %s", cmd, strings.Join(names, ", "))
	launched := time.Now()
	if b.Job.JobTokenRequired {
		out := &buildkiteLogWriter{out: stdout, token: []byte(token)}
		errOut := &buildkiteLogWriter{out: stderr, token: out.token}
		cmd.Stdout, cmd.Stderr = out, errOut
		err = cmd.Run()
		err = errors.Join(err, out.Flush(), errOut.Flush())
	} else {
		err = cmd.Run()
	}
	if cmd.ProcessState == nil {
		err = fmt.Errorf("could not start buildkite-agent: %w", err)
		post.CleanupReason, post.CleanupDetail = cleanupReasonAgentFailed, cleanupDetailOf(err.Error())
		return err
	}
	switch code := cmd.ProcessState.ExitCode(); code {
	case 0:
		// A canceled command can exit with code 0 after SIGQUIT.
		if err == nil {
			post.BuildkiteAgentExitedAt = time.Now().UTC()
			if start != nil {
				post.BuildkiteJobStart = readBuildkiteStart(start, b.Job.GetJobId(), *b.Job.LaunchAttempt, launched, post.BuildkiteAgentExitedAt)
			}
		}
		log.Logger().Infof("buildkite: buildkite-agent exited with code 0")
		return nil
	case buildkiteJobNotAvailable:
		log.Logger().Infof("buildkite: buildkite-agent exited with code %d: job %s is no longer available", code, b.Job.GetJobId())
		// A rejected reservation can still leave a runnable job. Let the stack check its state.
		if !b.Job.JobTokenRequired {
			post.CleanupReason = cleanupReasonJobNotAvailable
		}
		return nil
	default:
		log.Logger().Errorf("buildkite: buildkite-agent exited with code %d: %v", code, err)
		tail, err := fileTail(b.StderrFile, buildkiteStderrTail)
		post.CleanupReason, post.CleanupDetail = cleanupReasonAgentFailed, cleanupDetailOf(tail)
		return err
	}
}

type buildkiteLogWriter struct {
	out     io.Writer
	token   []byte
	pending []byte
}

func (w *buildkiteLogWriter) Write(p []byte) (int, error) {
	data := p
	if len(w.pending) != 0 {
		data = append(w.pending, p...)
	}
	if bytes.Contains(data, w.token) {
		data = bytes.ReplaceAll(data, w.token, []byte("[REDACTED]"))
	}
	// A pipe read can split a token anywhere. Hold only the suffix that could be its start.
	end := len(data)
	for i := max(0, end-len(w.token)+1); i < end; i++ {
		if bytes.HasPrefix(w.token, data[i:]) {
			end = i
			break
		}
	}
	_, err := w.out.Write(data[:end])
	w.pending = append(w.pending[:0], data[end:]...)
	return len(p), err
}

func (w *buildkiteLogWriter) Flush() error {
	_, err := w.out.Write(w.pending)
	w.pending = nil
	return err
}

// cleanupDetailOf gives the last line of text that is not empty, with only printable characters and no Buildkite token.
func cleanupDetailOf(text string) string {
	// Control characters go first, so that one cannot split a token and keep a part of it from the redaction.
	text = strings.TrimSpace(unprintable.ReplaceAllString(text, ""))
	text = text[strings.LastIndexByte(text, '\n')+1:]
	text = buildkiteToken.ReplaceAllString(text, "[REDACTED]")
	if runes := []rune(text); len(runes) > maxCleanupDetail {
		text = string(runes[:maxCleanupDetail])
	}
	return strings.TrimSpace(text)
}

// fileTail gives the whole lines in the last size bytes of a file.
func fileTail(name string, size int64) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(info.Size()-size, 0)
	tail, err := io.ReadAll(io.NewSectionReader(f, start, size))
	if start > 0 {
		// The first line is cut, and the rest of a cut token would pass the redaction.
		_, tail, _ = bytes.Cut(tail, []byte("\n"))
	}
	return string(tail), err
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

type buildkiteGrant struct {
	JobID     string    `json:"buildkite_job_id"`
	Token     string    `json:"buildkite_job_acquisition_token"`
	ExpiresAt time.Time `json:"buildkite_token_expires_at"`
}

// Only the runner manager requests a job token. Telemetry also reads allocation details.
func reportJobStart(ctx context.Context, agent *AgentOptions, job *warpbuild.CommonsBuildkiteApplicationDetails) (string, error) {
	body := []byte("{}")
	var grant *buildkiteGrant
	if job.JobTokenRequired {
		if job.GetAgentToken() != "" || job.LaunchAttempt == nil || *job.LaunchAttempt < 0 || job.GetAgentName() != agent.ID || agent.RunnerVerificationToken == "" {
			return "", errors.New("invalid Buildkite job token request")
		}
		var err error
		body, err = json.Marshal(struct {
			Attempt int    `json:"buildkite_launch_attempt"`
			JobID   string `json:"buildkite_job_id"`
		}{*job.LaunchAttempt, job.GetJobId()})
		if err != nil {
			return "", err
		}
		grant = &buildkiteGrant{}
	}

	ctx, cancel := context.WithTimeout(ctx, preHookWait)
	defer cancel()
	header := http.Header{"Authorization": {"Bearer " + agent.RunnerVerificationToken}}
	for {
		resp, err := postRunnerInstance(ctx, agent, "pre_hook", header, body, grant)
		if err == nil {
			if grant == nil {
				return job.GetAgentToken(), nil
			}
			if grant.JobID != job.GetJobId() || !grant.ExpiresAt.After(time.Now()) ||
				!strings.HasPrefix(grant.Token, "bkjat_") || len(grant.Token) <= len("bkjat_") || strings.ContainsAny(grant.Token, "\x00\r\n\t ") {
				return "", errors.New("invalid or expired Buildkite job token")
			}
			return grant.Token, nil
		}
		delay := preHookRetry
		if grant != nil && resp != nil {
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode/100 != 5 {
				return "", err
			}
			if after := resp.Header.Get("Retry-After"); after != "" {
				if wait, parseErr := time.ParseDuration(after + "s"); parseErr == nil {
					delay = max(delay, wait)
				} else if when, parseErr := http.ParseTime(after); parseErr == nil {
					delay = max(delay, time.Until(when))
				}
			}
		}
		log.Logger().Warnf("buildkite: pre_hook failed: %v", err)
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(delay):
		}
	}
}

// PostRunnerInstance posts a JSON body to <HostURL>/runners_instance/<ID>/<route>. It sends the Accept and User-Agent
// of the generated client, so that the backend and anything in front of it see the same client in every call. Any
// 2xx answer is a success, and the answer's body is closed.
func PostRunnerInstance(ctx context.Context, agent *AgentOptions, route string, header http.Header, body []byte) (*http.Response, error) {
	return postRunnerInstance(ctx, agent, route, header, body, nil)
}

func postRunnerInstance(ctx context.Context, agent *AgentOptions, route string, header http.Header, body []byte, grant *buildkiteGrant) (*http.Response, error) {
	endpoint := fmt.Sprintf("%s/runners_instance/%s/%s", agent.HostURL, url.PathEscape(agent.ID), route)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		if grant != nil {
			return nil, errors.New("invalid runner endpoint")
		}
		return nil, redact.URLError(err)
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", warpbuild.NewConfiguration().UserAgent)
	client := &http.Client{Timeout: 10 * time.Second}
	if grant != nil {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	resp, err := client.Do(req)
	if err != nil {
		if grant != nil {
			return nil, errors.New("runner request failed")
		}
		return nil, redact.URLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		if grant == nil {
			if detail := runnerHookDetail(agent, resp.Body); detail != "" {
				return resp, fmt.Errorf("HTTP %d: %s", resp.StatusCode, detail)
			}
		}
		return resp, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if grant != nil {
		// Neither the reply nor JSON decoder errors may reach the log.
		const limit = 16 << 10
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, errors.New("interrupted pre_hook response")
		}
		if len(data) > limit || json.Unmarshal(data, grant) != nil {
			return resp, errors.New("invalid pre_hook response")
		}
	}
	return resp, nil
}

// A partial response can cut a credential in half before we redact it.
func runnerHookDetail(agent *AgentOptions, body io.Reader) string {
	const limit = 1024
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(data) > limit {
		return ""
	}
	detail := string(data)
	for _, secret := range []string{agent.RunnerVerificationToken, agent.PollingSecret} {
		if secret != "" {
			detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
		}
	}
	return cleanupDetailOf(strings.ReplaceAll(detail, "\n", " "))
}
