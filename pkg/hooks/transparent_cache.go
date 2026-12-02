package hooks

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
	"github.com/warpbuilds/warpbuild-agent/pkg/tcache"
)

const TRANSPARENT_CACHE_HOOK = "TRANSPARENT_CACHE_HOOK"

// The marker file sits next to the job hook (prerun.sh), which reads it. It exists only when the
// agent has patched the runner.
const transparentCacheMarker = ".warpbuild-transparent-cache"

// jobHookFunction is the name of the function in prerun.sh that points a job at the cache server.
const jobHookFunction = "transparent_cache_setup"

// A cache server that runs for less than quickFailure has failed quickly. After quickFailures of
// those in a row it is started in forward-only mode.
const (
	quickFailure  = 30 * time.Second
	quickFailures = 3
)

type TransparentCacheHook struct{}

var _ manager.IPreStartHook = &TransparentCacheHook{}

func init() {
	manager.RegisterHook[manager.IPreStartHook](&TransparentCacheHook{})
}

// HookID implements manager.IPreStartHook.
func (*TransparentCacheHook) HookID() string {
	return TRANSPARENT_CACHE_HOOK
}

// PreStartHook patches the runner, starts the cache server and writes the marker file.
// It never returns an error: if anything fails the runner starts stock and uses GitHub's cache.
func (*TransparentCacheHook) PreStartHook(ctx context.Context, opts *manager.PreStartHookOptions) error {
	var runnerDir string
	var envs manager.EnvironmentVariables
	switch mo := opts.ManagerOptions; {
	case mo.Github != nil:
		runnerDir, envs = mo.Github.RunnerDir, mo.Github.Envs
	case mo.GithubCRI != nil && mo.GithubCRI.CMDOptions != nil:
		runnerDir, envs = mo.GithubCRI.RunnerDir, mo.GithubCRI.CMDOptions.Envs
	default:
		return nil
	}
	var jobHook string
	for _, env := range envs {
		if env.Key == "ACTIONS_RUNNER_HOOK_JOB_STARTED" {
			jobHook = env.Value
		}
	}
	marker := filepath.Join(filepath.Dir(jobHook), transparentCacheMarker)

	// The job hook is what tells the job where the cache server is. It is downloaded apart from
	// the agent, so it can be an older one that does not know about this.
	tc := opts.StartRunnerOptions.AgentOptions.TransparentCache
	off := ""
	switch script, err := os.ReadFile(jobHook); {
	case tc == nil:
		off = "it is not enabled"
	case jobHook == "":
		off = "no job hook is configured"
	case err != nil || !bytes.Contains(script, []byte(jobHookFunction)):
		off = "the job hook script does not support it"
	case tc.GitHubResultsURL == "":
		// With a patched runner, the job gets GitHub's address from the job hook only. The hook
		// reads it from the runner's log, and this is what it uses when the log does not have it.
		off = "the backend sent no backup for GitHub's results address"
	}
	if off != "" {
		if tc != nil {
			log.Logger().Errorf("transparent cache: off, %s. Using GitHub's cache", off)
		}
		// The disk may come from a VM that had it on, as a snapshot does: put the runner back and
		// drop the marker, so the job hook does nothing.
		if jobHook != "" {
			os.Remove(marker)
		}
		if err := tcache.UnpatchRunner(runnerDir); err != nil {
			log.Logger().Infof("transparent cache: is off, and the runner could not be checked for a patch: %v", err)
		}
		return nil
	}

	// Marker first, patch second. A patched runner with no marker breaks artifact calls, because
	// nobody sets ACTIONS_RESULTS_URL. A marker with a stock runner is harmless: the runner
	// overwrites what the job hook sets.
	content := fmt.Sprintf("port=%d\naddress=%s\nrunner_dir=%s\ngithub_results_url=%s\n", tc.Port, tcache.VMAddress(), runnerDir, tc.GitHubResultsURL)
	if err := os.WriteFile(marker, []byte(content), 0644); err != nil {
		log.Logger().Errorf("transparent cache: marker not written, using GitHub's cache: %v", err)
		return nil
	}
	if err := tcache.PatchRunner(runnerDir); err != nil {
		log.Logger().Errorf("transparent cache: runner not patched, using GitHub's cache: %v", err)
		os.Remove(marker)
		return nil
	}

	// The server is a child of the agent, not of the runner, so the runner's end-of-job clean-up
	// cannot kill it. Every cache and artifact call of the job goes through it, so it is started
	// again if it ever stops, with a longer wait each time. While it is down at job start, the
	// job hook falls back to GitHub.
	//
	// A server that stops soon after its start, quickFailures times in a row, is not going to
	// work on this VM. From then on it is started in forward-only mode: it passes every call on
	// to GitHub, so a job that is already running goes on with GitHub's cache.
	// The server keeps GitHub's address next to the marker, where the agent can write. One that a
	// server of an earlier job kept, as on a saved disk, is not this job's.
	githubURLFile := filepath.Join(filepath.Dir(jobHook), ".warpbuild-transparent-cache-github-url")
	_ = os.Remove(githubURLFile)
	if exe, err := os.Executable(); err != nil {
		log.Logger().Errorf("transparent cache: failed to start the cache server: %v", err)
	} else {
		go func() {
			failures, forwardOnly := 0, false
			for {
				cmd := exec.Command(exe, "--launch-transparent-cache", "--settings", tc.SettingsFile)
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				cmd.Env = append(os.Environ(), tcache.GitHubURLFileEnv+"="+githubURLFile)
				if forwardOnly {
					cmd.Env = append(cmd.Env, tcache.ForwardOnlyEnv+"=1")
				}
				started := time.Now()
				err := cmd.Start()
				if err == nil {
					done := make(chan struct{})
					go watchHealth(fmt.Sprintf("http://127.0.0.1:%d/_warpbuild/health", tc.Port), cmd.Process, done)
					err = cmd.Wait()
					close(done)
				}
				if time.Since(started) < quickFailure {
					failures++
				} else {
					failures = 1
				}
				if failures >= quickFailures && !forwardOnly {
					forwardOnly = true
					log.Logger().Errorf("transparent cache: the cache server stopped %d times in a row, from now on it only forwards to GitHub", failures)
				}
				log.Logger().Errorf("transparent cache: the cache server stopped, starting it again: %v", err)
				time.Sleep(min(time.Second<<min(failures-1, 4), 10*time.Second))
			}
		}()
	}
	log.Logger().Infof("transparent cache: runner patched, marker at %s", marker)
	return nil
}

// The agent asks the cache server every healthEvery if it still answers. A server that has not
// answered healthMisses times in a row is stuck, so it is stopped and started again like one that
// crashed. A crash needs no check: the agent learns of it at once.
var (
	healthEvery   = 10 * time.Second
	healthTimeout = 5 * time.Second
	healthMisses  = 3
)

// watchHealth stops the process when it no longer answers at url, until done is closed.
func watchHealth(url string, process *os.Process, done <-chan struct{}) {
	client := &http.Client{Timeout: healthTimeout, Transport: &http.Transport{Proxy: nil}}
	ticker := time.NewTicker(healthEvery)
	defer ticker.Stop()
	misses := 0
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				misses = 0
				continue
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		misses++
		if misses >= healthMisses {
			log.Logger().Errorf("transparent cache: the cache server did not answer %d checks in a row, stopping it: %v", misses, err)
			_ = process.Kill()
			return
		}
	}
}
