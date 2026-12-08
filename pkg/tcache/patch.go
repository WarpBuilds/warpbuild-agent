package tcache

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf16"
)

// The runner sets these for every step and overwrites anything we set. Renaming them inside the
// runner makes it write to names no one reads, so the value from our job hook survives.
var renames = [][2]string{
	{"ACTIONS_RESULTS_URL", "ZCTIONS_RESULTS_URL"},
	{"ACTIONS_CACHE_URL", "ZCTIONS_CACHE_URL"},
}

func utf16le(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = append(b, byte(u), byte(u>>8))
	}
	return b
}

// PatchRunner renames the env var names inside bin/Runner.Worker.dll. It writes only when every
// name is found exactly once, so on any error the runner is left stock. A runner that is already
// patched is a success.
func PatchRunner(runnerDir string) error {
	return rewriteRunner(runnerDir, 0, 1)
}

// UnpatchRunner puts the stock names back. A disk can outlive the VM that patched it, as a
// snapshot does, and boot again with transparent cache off: a patched runner would then leave
// the job with no results address at all. A stock runner is a success.
func UnpatchRunner(runnerDir string) error {
	return rewriteRunner(runnerDir, 1, 0)
}

// rewriteRunner replaces renames[i][from] with renames[i][to] for every pair.
func rewriteRunner(runnerDir string, from, to int) error {
	path := filepath.Join(runnerDir, "bin", "Runner.Worker.dll")
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	done := 0
	for _, r := range renames {
		old, new := utf16le(r[from]), utf16le(r[to])
		if bytes.Count(data, old) == 0 && bytes.Count(data, new) == 1 {
			done++
			continue
		}
		i := bytes.Index(data, old)
		// The byte before a .NET string literal is its length: 2 bytes per char plus 1.
		if bytes.Count(data, old) != 1 || i == 0 || int(data[i-1]) != len(old)+1 {
			return fmt.Errorf("%s not found exactly once as a string in %s", r[from], path)
		}
		copy(data[i:], new)
	}
	if done == len(renames) {
		return nil
	}

	tmp := path + ".warpbuild-tmp"
	if err := os.WriteFile(tmp, data, info.Mode()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
