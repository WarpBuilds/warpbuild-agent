//go:build linux || darwin

package buildcache

import (
	"os"
	"syscall"
)

const consoleFlags = os.O_WRONLY | os.O_APPEND | syscall.O_NOCTTY
