//go:build linux || darwin

package buildcache

import "syscall"

func usage(dir string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	used := st.Blocks - st.Bfree
	if used+st.Bavail == 0 {
		return 0, nil
	}

	return float64(used) / float64(used+st.Bavail), nil
}
