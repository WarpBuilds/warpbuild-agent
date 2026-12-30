package manager

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

// It notes its arguments, its environment and its start, prints $FAKE_BUILDKITE_STDERR (or "err") on stderr, and exits
// with the code the test chose. With "wait" it runs until it gets SIGQUIT, and with "killed" a signal stops it.
const fakeBuildkiteAgent = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_BUILDKITE_DIR/args"
env > "$FAKE_BUILDKITE_DIR/env"
if [ -n "$FAKE_BUILDKITE_BOOTSTRAP_JOB_ID" ] && [ -n "$BUILDKITE_HOOKS_PATH" ]; then
  BUILDKITE_JOB_ID="$FAKE_BUILDKITE_BOOTSTRAP_JOB_ID" /bin/sh "$BUILDKITE_HOOKS_PATH/pre-bootstrap" || exit 1
  if [ -n "$FAKE_REPLACE_MARKER" ]; then
    printf '%s' "other" > "$BUILDKITE_HOOKS_PATH/started"
  fi
fi
echo "${FAKE_BUILDKITE_STDOUT:-out}"
echo "${FAKE_BUILDKITE_STDERR:-err}" >&2
if [ "$FAKE_BUILDKITE_EXIT" = wait ]; then
  trap 'echo quit >> "$FAKE_BUILDKITE_DIR/events"; exit 0' QUIT
  echo start >> "$FAKE_BUILDKITE_DIR/events"
  while :; do sleep 0.1; done
fi
echo start >> "$FAKE_BUILDKITE_DIR/events"
[ "$FAKE_BUILDKITE_EXIT" = killed ] && kill -9 $$
exit "$FAKE_BUILDKITE_EXIT"
`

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
	setForTest(t, &hooks, []any{notingHook{t, dir, time.Now()}})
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
	t         *testing.T
	dir       string
	beforeRun time.Time
}

func (notingHook) HookID() string { return CLEANUP_CALLBACK_HOOK }

func (h notingHook) PostEndHook(_ context.Context, opts *PostEndHookOptions) error {
	note(h.t, h.dir, "post_end")
	if at := opts.BuildkiteAgentExitedAt; !at.IsZero() {
		if at.Before(h.beforeRun) || at.After(time.Now()) {
			h.t.Errorf("buildkite-agent exit time %v is outside the run", at)
		}
		note(h.t, h.dir, "agent_exited_at")
	}
	if opts.CleanupReason != "" {
		note(h.t, h.dir, "cleanup_reason="+opts.CleanupReason)
	}
	if opts.CleanupDetail != "" {
		// An event is one word, and the folder has a different name in each run.
		note(h.t, h.dir, "cleanup_detail="+strings.NewReplacer(" ", "_", h.dir, "$DIR").Replace(opts.CleanupDetail))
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
// does not take the job again. The cleanup callback gets a reason when the job is no longer available and when
// buildkite-agent fails, then with the last line of its stderr: at most 300 printable characters, with no Buildkite
// token in them. A block without a job id or an agent token starts nothing: without a job id, buildkite-agent would take
// any job of its queue.
func TestBuildkiteJobEnds(t *testing.T) {
	ran := []string{"pre_hook", "start", "post_end"}
	exited := append(slices.Clone(ran), "agent_exited_at")
	failed := func(detail string) []string {
		return append(slices.Clone(ran), "cleanup_reason=agent_failed", "cleanup_detail="+detail)
	}
	for _, tc := range []struct {
		name          string
		exit          string
		stderr        string
		preHookStatus int
		job           string
		stop          bool
		events        []string
	}{
		{name: "buildkite-agent exits normally", exit: "0", events: exited},
		{name: "the job is no longer available", exit: "27", events: []string{"pre_hook", "start", "post_end", "cleanup_reason=job_not_available"}},
		{name: "buildkite-agent fails", exit: "1", stderr: "first\n" + strings.Repeat(" ", buildkiteStderrTail) + "\nthe last line \r\n\x1b[0m\n\n", events: failed("the_last_line")},
		{name: "a token with a colour code and a control character in it", exit: "1", stderr: "token bkct_01\x1b[31m23\a45 is revoked", events: failed("token_[REDACTED]_is_revoked")},
		{name: "a token that the start of the tail cuts", exit: "1", stderr: "bkct_0123" + strings.Repeat("a", buildkiteStderrTail), events: append(slices.Clone(ran), "cleanup_reason=agent_failed")},
		{name: "a last line longer than 300 characters", exit: "1", stderr: strings.Repeat("é", 301), events: failed(strings.Repeat("é", 300))},
		{name: "a signal stops buildkite-agent, which printed nothing", exit: "killed", stderr: "\n", events: append(slices.Clone(ran), "cleanup_reason=agent_failed")},
		{name: "the context is cancelled during the job", exit: "wait", stop: true, events: []string{"pre_hook", "start", "quit", "post_end"}},
		{name: "the backend answers the pre_hook with 204", exit: "0", preHookStatus: http.StatusNoContent, events: exited},
		{name: "the backend refuses the pre_hook", exit: "0", preHookStatus: http.StatusInternalServerError, events: []string{"pre_hook", "post_end"}},
		{name: "buildkite-agent is not installed", events: []string{"post_end", "cleanup_reason=agent_failed", "cleanup_detail=buildkite-agent_is_not_installed:_stat_$DIR/buildkite-agent:_no_such_file_or_directory"}},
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

type buildkiteCleanupCapture struct {
	PostEndHookOptions
}

func (*buildkiteCleanupCapture) HookID() string { return CLEANUP_CALLBACK_HOOK }

func (c *buildkiteCleanupCapture) PostEndHook(_ context.Context, post *PostEndHookOptions) error {
	c.PostEndHookOptions = *post
	return nil
}

func TestBuildkiteJobStartRequiresMatchingBootstrapAndCleanExit(t *testing.T) {
	const id = "01a27ea3-9a70-4d91-a92e-3d242ab61c11"
	for _, tc := range []struct {
		name, observed, exit                            string
		attempt                                         int
		wantStart, existingHooks, replaceMarker, config bool
	}{
		{name: "start accepted", observed: id, exit: "0", wantStart: true},
		{name: "replacement", observed: id, exit: "0", attempt: 2, wantStart: true},
		{name: "job cannot overwrite the observation", observed: id, exit: "0", wantStart: true, replaceMarker: true},
		{name: "existing image configuration", observed: id, exit: "0", config: true},
		{name: "Buildkite refused start but agent exited zero", exit: "0"},
		{name: "wrong job", observed: "other", exit: "0"},
		{name: "agent failed after bootstrap", observed: id, exit: "1"},
		{name: "acquisition rejected", observed: id, exit: "27"},
		{name: "existing agent hook still runs", observed: id, exit: "0", existingHooks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newBuildkiteRun(t, tc.exit, http.StatusOK, "")
			capture := new(buildkiteCleanupCapture)
			setForTest(t, &hooks, []any{capture})
			t.Setenv("FAKE_BUILDKITE_BOOTSTRAP_JOB_ID", tc.observed)
			if tc.replaceMarker {
				t.Setenv("FAKE_REPLACE_MARKER", "1")
			}
			if tc.config {
				if err := os.WriteFile(filepath.Join(run.dir, "buildkite-agent.cfg"), []byte("hooks-path=/image/hooks\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.existingHooks {
				t.Setenv("BUILDKITE_HOOKS_PATH", run.dir)
				if err := os.WriteFile(filepath.Join(run.dir, "pre-bootstrap"), []byte("#!/bin/sh\necho existing >> \"$FAKE_BUILDKITE_DIR/events\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"buildkite_job_id":%q,"buildkite_job_acquisition_token":"bkjat_secrettest","buildkite_token_expires_at":%q}`, id, time.Now().Add(time.Minute).Format(time.RFC3339))
			}))
			t.Cleanup(server.Close)
			run.agent.opts.HostURL = server.URL + "/api/v1"
			job := strings.Replace(buildkiteJob, `"agent_token":"bkct_secret"`, fmt.Sprintf(`"job_token_required":true,"launch_attempt":%d`, tc.attempt), 1)
			before := time.Now()
			if err := run.handle(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			if tc.existingHooks && !slices.Contains(run.events(), "existing") {
				t.Fatal("existing pre-bootstrap hook was displaced")
			}
			if (tc.exit == "0") == capture.BuildkiteAgentExitedAt.IsZero() {
				t.Fatal("unexpected agent exit time")
			}
			got := capture.BuildkiteJobStart
			if tc.wantStart != (got != nil) {
				t.Fatalf("got start %v, want start %t", got, tc.wantStart)
			}
			if got != nil && (got.JobID != id || got.LaunchAttempt != tc.attempt || got.StartedAt.Before(before) ||
				!got.StartedAt.Before(capture.BuildkiteAgentExitedAt) || got.StartedAt.Location() != time.UTC) {
				t.Fatal("cleanup has an observation outside this launch")
			}
			env, _ := os.ReadFile(filepath.Join(run.dir, "env"))
			for line := range strings.SplitSeq(string(env), "\n") {
				if dir, ok := strings.CutPrefix(line, "BUILDKITE_HOOKS_PATH="); ok && !tc.existingHooks {
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Fatal("private hook folder remains after the job")
					}
				}
			}
		})
	}
}

func TestRunnerHookErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "runner is unavailable\n bkct_secret bkjat_private verify-secret poll-secret", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	agent := &AgentOptions{HostURL: server.URL, ID: "vm", PollingSecret: "poll-secret", RunnerVerificationToken: "verify-secret"}
	for _, route := range []string{"pre_hook", "cleanup_hook"} {
		_, err := PostRunnerInstance(t.Context(), agent, route, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "runner is unavailable") {
			t.Errorf("%s lost the backend diagnostic", route)
			continue
		}
		for _, secret := range []string{"bkct_secret", "bkjat_private", agent.PollingSecret, agent.RunnerVerificationToken} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s exposed a credential", route)
			}
		}
	}
	resp, err := postRunnerInstance(t.Context(), agent, "pre_hook", nil, nil, &buildkiteGrant{})
	if resp == nil || resp.StatusCode != 503 || err == nil || err.Error() != "HTTP 503" {
		t.Error("a token request must preserve the retry status and hide the response")
	}
}

func TestRunnerHookDetail(t *testing.T) {
	agent := &AgentOptions{PollingSecret: "poll-secret"}
	if got := runnerHookDetail(agent, strings.NewReader("image unavailable")); got != "image unavailable" {
		t.Errorf("unexpected hook detail %q", got)
	}
	if got := runnerHookDetail(agent, strings.NewReader(strings.Repeat("x", 1020)+agent.PollingSecret)); got != "" {
		t.Error("a truncated credential must not reach the log")
	}
}

func TestRunnerHookRequestErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	agent := &AgentOptions{HostURL: "https://example.invalid/?token=private", ID: "vm"}
	_, err := PostRunnerInstance(ctx, agent, "cleanup_hook", nil, nil)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private") {
		t.Error("cleanup should keep the transport error without the query")
	}
	_, err = postRunnerInstance(ctx, agent, "pre_hook", nil, nil, &buildkiteGrant{})
	if err == nil || err.Error() != "runner request failed" {
		t.Error("a token request must hide transport details")
	}

	agent.HostURL = "https://[invalid?token=private"
	_, err = PostRunnerInstance(t.Context(), agent, "pre_hook", nil, nil)
	if _, ok := errors.AsType[*url.Error](err); !ok || strings.Contains(err.Error(), "private") {
		t.Error("the normal pre-hook should keep the parse error without the query")
	}
	_, err = postRunnerInstance(t.Context(), agent, "pre_hook", nil, nil, &buildkiteGrant{})
	if err == nil || err.Error() != "invalid runner endpoint" {
		t.Error("a token request must hide endpoint details")
	}
}

func TestBuildkiteJobToken(t *testing.T) {
	const jobID = "01a27ea3-9a70-4d91-a92e-3d242ab61c11"
	const token = "bkjat_test.abc-def"
	allocation := strings.Replace(buildkiteJob, `"agent_token":"bkct_secret"`, `"job_token_required":true,"launch_attempt":0`, 1)
	response := func(id, value string, expiry time.Time) string {
		return fmt.Sprintf(`{"buildkite_job_id":%q,"buildkite_job_acquisition_token":%q,"buildkite_token_expires_at":%q}`, id, value, expiry.Format(time.RFC3339))
	}
	expires := time.Now().Add(15 * time.Minute)
	valid := response(jobID, token, expires)
	for _, tc := range []struct {
		name      string
		job       string
		statuses  []int
		body      string
		exit      string
		attempt   int
		wantStart bool
	}{
		{name: "retry the same assignment after throttling and a transient failure", statuses: []int{429, 503, 200}, body: valid, wantStart: true},
		{name: "rejected acquisition does not cancel the job", statuses: []int{200}, body: valid, exit: "27", wantStart: true},
		{name: "a later launch uses its attempt and redacts the token on failure", statuses: []int{200}, body: valid, attempt: 2, exit: "1", wantStart: true},
		{name: "refuse a mixed credential", job: strings.Replace(allocation, `"launch_attempt":0`, `"launch_attempt":0,"agent_token":"bkct_secret"`, 1)},
		{name: "an omitted attempt is not attempt zero", job: strings.Replace(allocation, `,"launch_attempt":0`, "", 1)},
		{name: "do not retry a refused claim", statuses: []int{409}},
		{name: "an old pre_hook cannot supply a credential", statuses: []int{204}},
		{name: "refuse a token for a different job", statuses: []int{200}, body: response("other-job", token, expires)},
		{name: "refuse a cluster token", statuses: []int{200}, body: response(jobID, "bkct_secret", expires)},
		{name: "reject malformed expiry without logging it", statuses: []int{200}, body: strings.Replace(valid, expires.Format(time.RFC3339), "private-error-text", 1)},
		{name: "refuse an expired token", statuses: []int{200}, body: response(jobID, token, time.Now().Add(-time.Minute))},
		{name: "refuse an oversized response even if it starts with valid JSON", statuses: []int{200}, body: valid + strings.Repeat(" ", 64<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newBuildkiteRun(t, cmp.Or(tc.exit, "0"), http.StatusOK, "")
			setForTest(t, &preHookWait, 2*time.Second)
			t.Setenv("FAKE_BUILDKITE_STDOUT", "started with "+token)
			t.Setenv("FAKE_BUILDKITE_STDERR", "failed with "+token)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.statuses) {
					t.Error("unexpected pre_hook request")
					w.WriteHeader(409)
					return
				}
				var request struct {
					JobID   string `json:"buildkite_job_id"`
					Attempt *int   `json:"buildkite_launch_attempt"`
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/runners_instance/wr_1/pre_hook" ||
					r.Header.Get("Authorization") != "Bearer verify-token" || json.NewDecoder(r.Body).Decode(&request) != nil ||
					request.JobID != jobID || request.Attempt == nil || *request.Attempt != tc.attempt {
					t.Error("the claim did not identify this VM, job and launch")
				}
				w.WriteHeader(tc.statuses[i])
				if tc.statuses[i] >= 400 {
					fmt.Fprint(w, "private-error-text ", token)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			run.agent.opts.HostURL = server.URL + "/api/v1"
			job := strings.Replace(cmp.Or(tc.job, allocation), `"launch_attempt":0`, fmt.Sprintf(`"launch_attempt":%d`, tc.attempt), 1)
			logs := logged(t, func() {
				if err := run.handle(t.Context(), job); err != nil {
					t.Fatal(err)
				}
			})
			if int(calls.Load()) != len(tc.statuses) {
				t.Errorf("got %d requests, want %d", calls.Load(), len(tc.statuses))
			}
			events := run.events()
			if slices.Contains(events, "start") != tc.wantStart || !slices.Contains(events, "post_end") || slices.Contains(events, "cleanup_reason=job_not_available") {
				t.Error("unexpected launch or cleanup")
			}
			if tc.exit == "1" && !slices.Contains(events, "cleanup_detail=failed_with_[REDACTED]") {
				t.Error("expected a sanitized cleanup detail")
			}
			if tc.wantStart {
				env, _ := os.ReadFile(filepath.Join(run.dir, "env"))
				if !slices.Contains(strings.Split(string(env), "\n"), "BUILDKITE_AGENT_TOKEN="+token) {
					t.Error("buildkite-agent did not receive its job token")
				}
				for name, want := range map[string]string{
					buildkiteStdoutLogName: "started with [REDACTED]\n",
					buildkiteStderrLogName: "failed with [REDACTED]\n",
				} {
					if data, err := os.ReadFile(filepath.Join(run.logs, name)); err != nil || string(data) != want {
						t.Errorf("expected a redacted %s", name)
					}
				}
			}
			args, _ := os.ReadFile(filepath.Join(run.dir, "args"))
			state, _ := os.ReadFile(run.agent.exitFileLocation)
			exposed := logs + string(args) + string(state) + strings.Join(events, " ") + os.Getenv("BUILDKITE_AGENT_TOKEN")
			for _, secret := range []string{token, "bkct_secret", "verify-token", "private-error-text"} {
				if strings.Contains(exposed, secret) {
					t.Error("the credential or response text escaped the child environment")
				}
			}
		})
	}
}

func TestBuildkiteLogSplitToken(t *testing.T) {
	const token = "bkjat_test.abc-def"
	const input = "bkjat_another " + token + token + " trailing bkj"
	const want = "bkjat_another [REDACTED][REDACTED] trailing bkj"
	for size := 1; size <= len(input); size++ {
		var log strings.Builder
		w := &buildkiteLogWriter{out: &log, token: []byte(token)}
		for chunk := range slices.Chunk([]byte(input), size) {
			if n, err := w.Write(chunk); err != nil || n != len(chunk) {
				t.Fatalf("write with chunk size %d returned %d, %v", size, n, err)
			}
		}
		if err := w.Flush(); err != nil || log.String() != want {
			t.Errorf("incorrect redaction with chunk size %d", size)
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

func TestBuildkitePoolCapability(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test changes executable permissions")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "buildkite-agent")
	setForTest(t, &buildkiteAgent, binary)
	if err := os.WriteFile(binary, []byte(fakeBuildkiteAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, jwt, want string
		mode            os.FileMode
	}{
		{"ready", "verify", "job-token-v1", 0o755},
		{"no credential for pre_hook", "", "", 0o755},
		{"not executable", "verify", "", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(binary, tc.mode); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/runners_instance/runner/allocation_details" || r.Header.Get("X-POLLING-SECRET") != "poll" {
					t.Error("unexpected allocation poll")
				}
				if got := r.Header.Get("X-WarpBuild-Buildkite"); got != tc.want {
					t.Errorf("capability %q, want %q", got, tc.want)
				}
				cancel()
			}))
			defer server.Close()
			manager, err := NewAgent(&AgentOptions{
				ID: "runner", PollingSecret: "poll", HostURL: server.URL,
				ExitFileLocation: filepath.Join(dir, "exit"), RunnerVerificationToken: tc.jwt,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.StartAgent(ctx, &StartAgentOptions{}); err != nil || !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("manager did not poll: %v, %v", err, ctx.Err())
			}
		})
	}
}
