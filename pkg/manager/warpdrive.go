package manager

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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
	warpdriveHelper = "/run/warpbuild-warpdrive"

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

func detectWarpdrive(enabled bool, helper string) warpdriveGuest {
	if runtime.GOOS != "linux" || !enabled || helper == "" {
		return warpdriveGuest{}
	}
	// The helper creates this directory before it changes any mounts. An
	// agent restart partway through preparation must retire the VM.
	if _, err := os.Lstat(helper + ".attempt"); !errors.Is(err, os.ErrNotExist) {
		log.Logger().Errorf("Warpdrive preparation failed: the agent restarted after the helper started")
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
	if allocation.WarpdrivePaths == nil {
		if d.state == driveAvailable && allocation.GetStatus() == "assigned" {
			d.state = ""
		}
		return false
	}
	paths := allocation.WarpdrivePaths
	switch {
	case allocation.GetStatus() != "unassigned" || len(paths) == 0:
		log.Logger().Errorf("Warpdrive preparation failed: the controller sent status %q with %d paths", allocation.GetStatus(), len(paths))
		d.state = driveFailed
	case d.state == driveReady && slices.Equal(d.paths, paths):
		// Retry of an acknowledgment that did not reach the controller.
	case d.state != driveAvailable:
		log.Logger().Errorf("Warpdrive preparation failed: paths arrived in guest state %q", d.state)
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
	start := time.Now()
	if err := helperResult(ctx, cmd); err != nil {
		return fmt.Errorf("%w after %s", err, time.Since(start).Round(time.Millisecond))
	}
	log.Logger().Infof("Warpdrive: mounted %d paths in %s", len(paths), time.Since(start).Round(time.Millisecond))
	return nil
}

// helperResult keeps the end of the helper's output in the error. The controller replaces the VM after a failure, so
// the agent's log is the only place where the helper's reason stays.
func helperResult(ctx context.Context, cmd *exec.Cmd) error {
	out, err := cmd.CombinedOutput()
	// A helper that passed has passed, also when a process it started still holds its output open.
	if err == nil || errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if len(out) > 4096 {
		out = out[len(out)-4096:]
	}
	return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
}

func warpdriveCommand(ctx context.Context, paths []string) (*exec.Cmd, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("unsupported Warpdrive platform")
	}
	if len(paths) == 0 {
		return nil, errors.New("no Warpdrive paths")
	}
	// Invoke bash explicitly because /run may be mounted with noexec.
	args := []string{"-n", "/bin/bash", warpdriveHelper}
	for _, path := range paths {
		if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path || strings.ContainsFunc(path, unicode.IsControl) {
			return nil, errors.New("invalid Warpdrive path")
		}
		args = append(args, base64.StdEncoding.EncodeToString([]byte(path)))
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}
