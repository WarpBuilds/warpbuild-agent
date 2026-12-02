//go:build !linux && !darwin

package buildcache

import "errors"

func usage(string) (float64, error) { return 0, errors.ErrUnsupported }
