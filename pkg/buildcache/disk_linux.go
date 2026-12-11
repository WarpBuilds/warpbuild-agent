package buildcache

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// An earlier job had root in its VM, and its disk is mounted here: no links are followed, no device or setuid file
// works, and the superblock does not get to choose a kernel panic on an error.
const (
	mountFlags = unix.MS_NOATIME | unix.MS_NODEV | unix.MS_NOSUID | unix.MS_NOEXEC | unix.MS_NOSYMFOLLOW
	mountData  = "discard,noinit_itable,errors=remount-ro"
)

// The mount command exits the same way whatever went wrong; the errno tells a file system the kernel refuses from one
// it could not read.
func mountExt4(dev, dir string) (refused bool, err error) {
	err = unix.Mount(dev, dir, "ext4", mountFlags, mountData)
	if err == nil {
		return false, nil
	}
	refused = errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EUCLEAN) || errors.Is(err, unix.EBADMSG)

	return refused, &os.PathError{Op: "mount", Path: dev, Err: err}
}

// usedShare is df's Use%: of the space a job can write to. It is read here and not through a library that every
// system's agent would then carry.
func usedShare(dir string) (float64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	used := st.Blocks - st.Bfree
	if used+st.Bavail == 0 {
		return 0, nil
	}

	return float64(used) / float64(used+st.Bavail), nil
}
