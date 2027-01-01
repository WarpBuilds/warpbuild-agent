package manager

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Buildkite runs pre-bootstrap after the start API succeeds but before user code.
// A missing observation must never prevent the job from running.
func observeBuildkiteStart(cmd *exec.Cmd, b *BuildkiteOptions) *os.File {
	if !b.Job.JobTokenRequired || buildkiteHooksConfigured(cmd.Env, b.Binary) {
		return nil
	}
	dir, err := os.MkdirTemp(filepath.Dir(b.PluginsPath), "hooks-")
	if err != nil {
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, bootstrapHookName), []byte(bootstrapHookScript), 0o700); err != nil {
		os.RemoveAll(dir)
		return nil
	}
	// The hook unlinks the marker before user code runs. Read only the original open file.
	f, err := openBuildkiteMarker(filepath.Join(dir, "started"))
	if err != nil {
		os.RemoveAll(dir)
		return nil
	}
	cmd.Env = append(cmd.Env, "BUILDKITE_HOOKS_PATH="+dir)
	return f
}

func readBuildkiteStart(f *os.File, id string, attempt int, launched, exited time.Time) *BuildkiteJobStart {
	data, err := io.ReadAll(io.LimitReader(f, int64(len(id))+1))
	if err != nil || string(data) != id {
		return nil
	}
	info, err := f.Stat()
	if err != nil || info.ModTime().Before(launched) || !info.ModTime().Before(exited) {
		return nil
	}
	return &BuildkiteJobStart{StartedAt: info.ModTime().UTC(), JobID: id, LaunchAttempt: attempt}
}

// Buildkite 4.22 looks for pre-bootstrap only in the primary hooks path.
// Leave the agent's own hook settings in charge when an image supplies them.
func buildkiteHooksConfigured(env []string, binary string) bool {
	for _, pair := range env {
		key, value, _ := strings.Cut(pair, "=")
		switch strings.ToUpper(key) {
		case "BUILDKITE_HOOKS_PATH", "BUILDKITE_HOOKS_SHELL", "BUILDKITE_AGENT_CONFIG":
			if value != "" {
				return true
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return true
	}
	dirs := []string{filepath.Dir(binary)}
	if runtime.GOOS == "windows" {
		dirs = append(dirs, `C:\buildkite-agent`, filepath.Join(home, "AppData", "Local", "buildkite-agent"), filepath.Join(home, "AppData", "Local", "BuildkiteAgent"))
	} else {
		dirs = append(dirs, filepath.Join(home, ".buildkite-agent"), "/opt/homebrew/etc/buildkite-agent", "/usr/local/etc/buildkite-agent", "/etc/buildkite-agent")
	}
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, "buildkite-agent.cfg")); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}
