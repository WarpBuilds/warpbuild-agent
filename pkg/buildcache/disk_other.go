//go:build !linux

package buildcache

import "errors"

func mountExt4(string, string) (bool, error) {
	return false, errors.New("the cache disk is mounted on Linux only")
}
