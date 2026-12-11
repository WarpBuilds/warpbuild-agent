//go:build !linux

package buildcache

import "errors"

var errLinuxOnly = errors.New("the cache disk is used on Linux only")

func mountExt4(string, string) (bool, error) {
	return false, errLinuxOnly
}

func usedShare(string) (float64, error) {
	return 0, errLinuxOnly
}
