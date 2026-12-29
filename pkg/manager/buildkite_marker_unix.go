//go:build !windows

package manager

import "os"

const bootstrapHookName = "pre-bootstrap"

// Without a shebang Buildkite invokes the shell even on a noexec mount.
const bootstrapHookScript = `marker="${0%/*}/started"
printf '%s' "$BUILDKITE_JOB_ID" 2>/dev/null > "$marker" || :
/bin/rm -f "$marker" 2>/dev/null || :
exit 0
`

func openBuildkiteMarker(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0o600)
}
