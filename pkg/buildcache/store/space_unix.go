//go:build linux || darwin

package store

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// allocated reports whether a file's blocks hold all of its size, as those of every file the store wrote do.
func allocated(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return !ok || st.Blocks*512 >= info.Size()
}

// freeBytes is what a job can still write to dir's disk.
func freeBytes(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}

	return int64(st.Bavail) * int64(st.Bsize), nil
}
