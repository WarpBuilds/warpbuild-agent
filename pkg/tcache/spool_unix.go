//go:build !windows

package tcache

import "golang.org/x/sys/unix"

// freeBytes is the disk space free for the job in the folder dir, 0 if it is not known.
func freeBytes(dir string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
