//go:build !linux && !darwin

package buildcache

import "os"

const consoleFlags = os.O_WRONLY | os.O_APPEND
