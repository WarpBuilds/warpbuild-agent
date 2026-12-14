//go:build !linux && !darwin

package store

import (
	"io/fs"
	"math"
)

// The cache disk is used on Linux only.
func freeBytes(string) (int64, error) { return math.MaxInt64, nil }

func allocated(fs.FileInfo) bool { return true }
