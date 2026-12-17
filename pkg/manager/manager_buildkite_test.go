package manager

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

// It notes its arguments, its environment and its start, prints $FAKE_BUILDKITE_STDERR (or "err") on stderr, and exits
// with the code the test chose. With "wait" it runs until it gets SIGQUIT.
const fakeBuildkiteAgent = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_BUILDKITE_DIR/args"
env > "$FAKE_BUILDKITE_DIR/env"
echo out
echo "${FAKE_BUILDKITE_STDERR:-err}" >&2
if [ "$FAKE_BUILDKITE_EXIT" = wait ]; then
  trap 'echo quit >> "$FAKE_BUILDKITE_DIR/events"; exit 0' QUIT
  echo start >> "$FAKE_BUILDKITE_DIR/events"
  while :; do sleep 0.1; done
fi
echo start >> "$FAKE_BUILDKITE_DIR/events"
exit "$FAKE_BUILDKITE_EXIT"
`

// The version of a test build is "dev".
const agentUserAgent = "OpenAPI-Generator/1.0.0/go warpbuild-agentd/dev"

const buildkiteJob = `{"agent_token":"bkct_secret","job_id":"01a27ea3-9a70-4d91-a92e-3d242ab61c11","agent_name":"wr_1",` +
	`"tags":["queue=warp-ubuntu-2604-x64-4x","os=linux"],"variables":{"WARPBUILD_RUNNER_SET_ID":"rs_1"}}`

type buildkiteRun struct {
	dir   string
	home  string
	logs  string
	agent *agentImpl
	opts  *StartAgentOptions
}

// newBuildkiteRun points the agent at a fake buildkite-agent, which exits with exit ("" for no binary), and at a
// backend whose pre_hook answers preHookStatus and whose allocation_details answers allocation. The fake, the backend
// and the post-end hooks note what happens, in order, in one file.
func newBuildkiteRun(t *testing.T, exit string, preHookStatus int, allocation string) *buildkiteRun {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake buildkite-agent is a shell script")
	}
	dir := t.TempDir()
	run := &buildkiteRun{dir: dir, home: filepath.Join(dir, "home"), logs: filepath.Join(dir, "logs")}
	binary := filepath.Join(dir, "buildkite-agent")
	if exit != "" {
		if err := os.WriteFile(binary, []byte(fakeBuildkiteAgent), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	setForTest(t, &buildkiteAgent, binary)
	setForTest(t, &preHookWait, 200*time.Millisecond)
	setForTest(t, &preHookRetry, 20*time.Millisecond)
	setForTest(t, &hooks, []any{notingHook{t, dir}})
	t.Setenv("HOME", run.home)
	t.Setenv("FAKE_BUILDKITE_DIR", dir)
	t.Setenv("FAKE_BUILDKITE_EXIT", exit)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/runners_instance/{id}/pre_hook", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.PathValue("id") != "wr_1" || r.Header.Get("Authorization") != "Bearer verify-token" || string(body) != "{}" {
			t.Errorf("pre_hook for %s with %q and %q", r.PathValue("id"), r.Header.Get("Authorization"), body)
		}
		note(t, dir, "pre_hook")
		w.WriteHeader(preHookStatus)
	})
	mux.HandleFunc("GET /api/v1/runners_instance/{id}/allocation_details", func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != agentUserAgent {
			t.Errorf("allocation_details with the user agent %q", r.UserAgent())
		}
		note(t, dir, "poll")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, allocation)
	})
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)

	agent, err := NewAgent(&AgentOptions{
		ID:                      "wr_1",
		PollingSecret:           "poll",
		HostURL:                 backend.URL + "/api/v1",
		ExitFileLocation:        filepath.Join(dir, "exit.json"),
		RunnerVerificationToken: "verify-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	run.agent = agent.(*agentImpl)
	run.opts = &StartAgentOptions{Manager: &ManagerOptions{Provider: ProviderGithubCRI, GithubCRI: &GithubCRIOptions{
		StdoutFile: filepath.Join(run.logs, "runner.github.stdout.log"),
		StderrFile: filepath.Join(run.logs, "runner.github.stderr.log"),
	}}}
	return run
}

func setForTest[T any](t *testing.T, v *T, value T) {
	t.Helper()
	original := *v
	*v = value
	t.Cleanup(func() { *v = original })
}

func note(t *testing.T, dir, event string) {
	f, err := os.OpenFile(filepath.Join(dir, "events"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, event)
}

type notingHook struct {
	t   *testing.T
	dir string
}

func (notingHook) HookID() string { return CLEANUP_CALLBACK_HOOK }

func (h notingHook) PostEndHook(_ context.Context, opts *PostEndHookOptions) error {
	note(h.t, h.dir, "post_end")
	if opts.CleanupReason != "" {
		note(h.t, h.dir, "cleanup_reason="+opts.CleanupReason)
	}
	if opts.CleanupDetail != "" {
		// An event is one word.
		note(h.t, h.dir, "cleanup_detail="+strings.ReplaceAll(opts.CleanupDetail, " ", "_"))
	}
	return nil
}

// events gives what happened, in order. It is safe to call from any goroutine.
func (r *buildkiteRun) events() []string {
	data, _ := os.ReadFile(filepath.Join(r.dir, "events"))
	return strings.Fields(string(data))
}

func (r *buildkiteRun) handle(ctx context.Context, job string) error {
	var allocation warpbuild.CommonsRunnerInstanceAllocationDetails
	if err := json.Unmarshal([]byte(`{"status":"assigned","runner_application":"buildkite","buildkite_application_details":`+job+`}`), &allocation); err != nil {
		return err
	}
	return r.agent.handleBuildkiteAllocation(ctx, r.opts, &allocation)
}

// Every end of a job reaches the cleanup callback and the exit file, so that the VM is deleted and a restarted agent
// does not take the job again. Only a job that is no longer available and an agent token that Buildkite refuses give
// the cleanup callback a reason. A block without a job id or an agent token starts nothing: without a job id,
// buildkite-agent would take any job of its queue.
func TestBuildkiteJobEnds(t *testing.T) {
	ran := []string{"pre_hook", "start", "post_end"}
	for _, tc := range []struct {
		name          string
		exit          string
		stderr        string
		preHookStatus int
		job           string
		stop          bool
		events        []string
	}{
		{name: "the job passes", exit: "0", events: ran},
		{name: "the job is no longer available", exit: "27", events: []string{"pre_hook", "start", "post_end", "cleanup_reason=job_not_available"}},
		{name: "the job stays locked", exit: "28", events: ran},
		{name: "buildkite-agent fails", exit: "1", events: ran},
		{
			name:   "Buildkite refuses the agent token",
			exit:   "1",
			stderr: "buildkite-agent: fatal: POST https://agent-edge.buildkite.com/v3/register: 401 Unauthorized: The token does not allow registration to this queue",
			events: []string{"pre_hook", "start", "post_end", "cleanup_reason=agent_token_refused", "cleanup_detail=The_token_does_not_allow_registration_to_this_queue"},
		},
		{
			name: "a refused line before the last 4 KiB of stderr",
			exit: "1",
			stderr: "buildkite-agent: fatal: POST https://agent-edge.buildkite.com/v3/register: 401 Unauthorized: The token does not allow registration to this queue\n" +
				strings.Repeat("2026-12-16 20:05:00 WARN   POST https://agent-edge.buildkite.com/v3/register: 503 Service Unavailable\n", 60) +
				"buildkite-agent: fatal: POST https://agent-edge.buildkite.com/v3/register: 503 Service Unavailable",
			events: ran,
		},
		{name: "the context is cancelled during the job", exit: "wait", stop: true, events: []string{"pre_hook", "start", "quit", "post_end"}},
		{name: "the backend answers the pre_hook with 204", exit: "0", preHookStatus: http.StatusNoContent, events: ran},
		{name: "the backend refuses the pre_hook", exit: "0", preHookStatus: http.StatusInternalServerError, events: []string{"pre_hook", "post_end"}},
		{name: "buildkite-agent is not installed", events: []string{"post_end"}},
		{name: "the block has no job id", exit: "0", job: `{"agent_token":"bkct_secret","agent_name":"wr_1"}`},
		{name: "the block has no agent token", exit: "0", job: `{"job_id":"01a27ea3-9a70-4d91-a92e-3d242ab61c11","agent_name":"wr_1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newBuildkiteRun(t, tc.exit, cmp.Or(tc.preHookStatus, http.StatusOK), "")
			t.Setenv("FAKE_BUILDKITE_STDERR", tc.stderr)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.stop {
				go func() {
					for ctx.Err() == nil && !slices.Contains(run.events(), "start") {
						time.Sleep(10 * time.Millisecond)
					}
					cancel()
				}()
			}
			if err := run.handle(ctx, cmp.Or(tc.job, buildkiteJob)); err != nil {
				t.Fatal(err)
			}
			// The backend notes each try of the pre_hook.
			if got := slices.Compact(run.events()); !slices.Equal(got, tc.events) {
				t.Fatalf("events %q, want %q", got, tc.events)
			}
			data, err := os.ReadFile(run.agent.exitFileLocation)
			if tc.events == nil {
				if err == nil {
					t.Fatalf("exit file %s for a job that was not started", data)
				}
				return
			}
			var exitFile ExitFile
			if err != nil || json.Unmarshal(data, &exitFile) != nil || exitFile.MachineState != RunnerMachineStateDirty {
				t.Fatalf("exit file %q: %v", data, err)
			}
		})
	}
}

// buildkite-agent prints the error that stops it as its last line on stderr. Only a refused registration (401 or 403)
// is an agent token that Buildkite refused, and only when buildkite-agent ended with a code that is not 0 and not 27.
// The detail is Buildkite's text: one line of at most 200 printable characters, with no Buildkite token in it.
func TestBuildkiteTokenRefused(t *testing.T) {
	const register = "buildkite-agent: fatal: POST https://agent-edge.buildkite.com/v3/register: "
	for _, tc := range []struct {
		name   string
		exit   int
		stderr string
		reason string
		detail string
	}{
		{
			name:   "the token does not allow the queue",
			exit:   1,
			stderr: "2026-12-16 20:05:00 INFO   Registering agent with Buildkite...\n" + register + "401 Unauthorized: The token does not allow registration to this queue\n",
			reason: "agent_token_refused",
			detail: "The token does not allow registration to this queue",
		},
		{name: "a 403 with no text", exit: 1, stderr: register + "403 Forbidden\n", reason: "agent_token_refused"},
		{
			name:   "a 401 from a call after the registration",
			exit:   1,
			stderr: "buildkite-agent: fatal: POST https://agent-edge.buildkite.com/v3/connect: 401 Unauthorized: Invalid access token\n",
		},
		{name: "a registration that fails with a different status", exit: 1, stderr: register + "503 Service Unavailable\n"},
		{name: "exit code 0 gives no reason", exit: 0, stderr: register + "401 Unauthorized: x\n"},
		{
			name:   "a job that is no longer available wins over a refused line",
			exit:   27,
			stderr: register + "401 Unauthorized: x\n",
			reason: "job_not_available",
		},
		{
			name:   "a token on the line, split by a control character",
			exit:   1,
			stderr: register + "401 Unauthorized: The token bkct_0123\x1b456789abcdef is revoked\r\n",
			reason: "agent_token_refused",
			detail: "The token [REDACTED] is revoked",
		},
		{
			name:   "a text longer than 200 characters",
			exit:   1,
			stderr: register + "401 Unauthorized: " + strings.Repeat("é", 201) + "\n",
			reason: "agent_token_refused",
			detail: strings.Repeat("é", 200),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, detail := buildkiteCleanup(tc.exit, []byte(tc.stderr))
			if reason != tc.reason || detail != tc.detail {
				t.Fatalf("reason %q, detail %q; want %q, %q", reason, detail, tc.reason, tc.detail)
			}
		})
	}
}

// The agent token reaches buildkite-agent only through its environment: never its command line, never the agent's
// own environment. A Linux job also gets the image's variables, as the GitHub runner does from its start script.
func TestBuildkiteAgentGetsTheJob(t *testing.T) {
	run := newBuildkiteRun(t, "0", http.StatusOK, "")
	image := filepath.Join(run.dir, "environment")
	if err := os.WriteFile(image, []byte("WARPBUILD_TEST_IMAGE=\"$HOME/tools\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setForTest(t, &imageEnvironment, image)
	t.Setenv("WARPBUILD_TEST_AGENT", "kept")

	if err := run.handle(t.Context(), buildkiteJob); err != nil {
		t.Fatal(err)
	}

	buildPath := filepath.Join(run.home, "work")
	pluginsPath := filepath.Join(run.home, ".warpbuild", "buildkite", "plugins")
	wantArgs := []string{
		"start",
		"--acquire-job", "01a27ea3-9a70-4d91-a92e-3d242ab61c11",
		"--name", "wr_1",
		"--tags", "queue=warp-ubuntu-2604-x64-4x,os=linux",
		"--build-path", buildPath,
		"--plugins-path", pluginsPath,
		"--no-color",
	}
	args, _ := os.ReadFile(filepath.Join(run.dir, "args"))
	if got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"); !slices.Equal(got, wantArgs) {
		t.Errorf("arguments %q, want %q", got, wantArgs)
	}
	env, _ := os.ReadFile(filepath.Join(run.dir, "env"))
	wantEnv := []string{"BUILDKITE_AGENT_TOKEN=bkct_secret", "WARPBUILD_RUNNER_SET_ID=rs_1", "WARPBUILD_TEST_AGENT=kept"}
	if runtime.GOOS == "linux" {
		wantEnv = append(wantEnv, "WARPBUILD_TEST_IMAGE="+filepath.Join(run.home, "tools"))
	}
	for _, want := range wantEnv {
		if !slices.Contains(strings.Split(string(env), "\n"), want) {
			t.Errorf("the environment of buildkite-agent lacks %s", want)
		}
	}
	if slices.ContainsFunc(os.Environ(), func(v string) bool { return strings.Contains(v, "bkct_secret") }) {
		t.Error("the agent's own environment holds the agent token")
	}
	for _, dir := range []string{buildPath, pluginsPath} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("folder %s: %v", dir, err)
		}
	}
	for name, want := range map[string]string{"runner.buildkite.stdout.log": "out\n", "runner.buildkite.stderr.log": "err\n"} {
		if got, err := os.ReadFile(filepath.Join(run.logs, name)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// The agent token, the job's variable values and the verification token never reach the agent's log.
func TestBuildkiteLogHasNoValues(t *testing.T) {
	for _, tc := range []struct {
		name          string
		preHookStatus int
	}{
		{name: "the job passes", preHookStatus: http.StatusOK},
		{name: "the backend refuses the pre_hook", preHookStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newBuildkiteRun(t, "0", tc.preHookStatus, "")
			out := logged(t, func() {
				if err := run.handle(t.Context(), buildkiteJob); err != nil {
					t.Fatal(err)
				}
			})
			for _, value := range []string{"bkct_secret", "rs_1", "verify-token"} {
				if strings.Contains(out, value) {
					t.Errorf("the log holds %q", value)
				}
			}
		})
	}
}

// Only runner_application "buildkite" starts buildkite-agent, also when another application's allocation carries a
// Buildkite block. An empty application, from an old backend, takes the GitHub path. An application that the agent
// does not know takes no path, and the agent polls again.
func TestBuildkiteDispatch(t *testing.T) {
	const githubPath = "assigned allocation missing GitHub runner application details"
	for _, tc := range []struct {
		application string
		started     bool
		err         string
		logs        string
	}{
		{application: "buildkite", started: true},
		{application: "github", logs: githubPath},
		{application: "", logs: githubPath},
		{application: "claude_agent", err: "missing claude_agent_application_details"},
		{application: "gitlab", logs: "assigned allocation has an unknown runner application"},
	} {
		t.Run(cmp.Or(tc.application, "no application"), func(t *testing.T) {
			allocation := `{"status":"assigned","runner_application":"` + tc.application + `","buildkite_application_details":` + buildkiteJob + `}`
			run := newBuildkiteRun(t, "0", http.StatusOK, allocation)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			var err error
			out := logged(t, func() {
				go func() { done <- run.agent.StartAgent(ctx, run.opts) }()
				// A handler that keeps polling has passed the job by.
				for {
					select {
					case err = <-done:
						return
					case <-time.After(10 * time.Millisecond):
						events := run.events()
						if slices.Contains(events, "post_end") || strings.Count(strings.Join(events, " "), "poll") >= 2 {
							cancel()
						}
					}
				}
			})
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("StartAgent: %v, want %q", err, tc.err)
			}
			if started := slices.Contains(run.events(), "start"); started != tc.started {
				t.Fatalf("started %v, events %q", started, run.events())
			}
			if !strings.Contains(out, tc.logs) {
				t.Fatalf("the log lacks %q", tc.logs)
			}
		})
	}
}
