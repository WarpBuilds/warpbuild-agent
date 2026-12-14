package manager

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

const (
	driveAvailable = "available"
	driveFailed    = "failed"
	driveReady     = "ready"
)

// A pool VM can receive one disk. Normal assignments can still use a VM that
// advertised support but never received a preparation request.
type warpdriveGuest struct {
	state string
	paths []string
}

func warpdriveHelper() string {
	switch runtime.GOOS {
	case "linux":
		return "/run/warpbuild-warpdrive"
	case "darwin":
		return "/private/var/run/warpbuild-warpdrive"
	default:
		return ""
	}
}

func detectWarpdrive(enabled bool, helper string) warpdriveGuest {
	if !enabled || helper == "" {
		return warpdriveGuest{}
	}
	// The helper creates this directory before it changes any mounts. An
	// agent restart partway through preparation must retire the VM.
	if _, err := os.Lstat(helper + ".attempt"); !errors.Is(err, os.ErrNotExist) {
		return warpdriveGuest{state: driveFailed}
	}
	file, err := os.Lstat(helper)
	if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0o555 {
		return warpdriveGuest{}
	}
	return warpdriveGuest{state: driveAvailable}
}

// wait consumes preparation requests before the agent reads any job variables
// or starts the runner. A failure stays visible on subsequent polls until
// the controller tears down the VM.
func (d *warpdriveGuest) wait(ctx context.Context, allocation *warpbuild.CommonsRunnerInstanceAllocationDetails, mount func(context.Context, []string) error) bool {
	if d.state == driveFailed {
		return true
	}
	if allocation.GetStatus() != "preparing" {
		if len(allocation.WarpdrivePaths) != 0 {
			d.state = driveFailed
			return true
		}
		if d.state == driveAvailable && allocation.GetStatus() == "assigned" {
			d.state = ""
		}
		return false
	}
	paths := allocation.WarpdrivePaths
	switch {
	case d.state == driveReady && slices.Equal(d.paths, paths):
		// Retry of an acknowledgment that did not reach the controller.
	case d.state != driveAvailable || len(paths) == 0:
		d.state = driveFailed
	default:
		if err := mount(ctx, paths); err != nil {
			log.Logger().Errorf("Warpdrive preparation failed: %v", err)
			d.state = driveFailed
		} else {
			d.paths = slices.Clone(paths)
			d.state = driveReady
		}
	}
	return true
}

func mountWarpdrive(ctx context.Context, paths []string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd, err := warpdriveCommand(ctx, paths)
	if err != nil {
		return err
	}
	return cmd.Run()
}

func warpdriveCommand(ctx context.Context, paths []string) (*exec.Cmd, error) {
	helper := warpdriveHelper()
	if helper == "" {
		return nil, errors.New("unsupported Warpdrive platform")
	}
	if len(paths) == 0 {
		return nil, errors.New("no Warpdrive paths")
	}
	// Linux may mount /run with noexec. Invoke bash explicitly on both platforms.
	program := "/bin/bash"
	var args []string
	if runtime.GOOS == "linux" {
		args = []string{"-n", program}
		program = "/usr/bin/sudo"
	}
	args = append(args, helper)
	for _, path := range paths {
		if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path || strings.ContainsFunc(path, unicode.IsControl) {
			return nil, errors.New("invalid Warpdrive path")
		}
		args = append(args, base64.StdEncoding.EncodeToString([]byte(path)))
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}
