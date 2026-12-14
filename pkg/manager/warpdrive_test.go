package manager

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

func TestWarpdriveCapability(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "helper")
	check := func(enabled bool, want string) {
		t.Helper()
		if got := detectWarpdrive(enabled, helper).state; got != want {
			t.Fatalf("state %q, want %q", got, want)
		}
	}
	check(true, "")
	if err := os.WriteFile(helper, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	check(true, "")
	if err := os.Chmod(helper, 0o555); err != nil {
		t.Fatal(err)
	}
	check(false, "")
	available, restarted := "", ""
	if runtime.GOOS == "linux" {
		available, restarted = driveAvailable, driveFailed
	}
	check(true, available)
	if err := os.Mkdir(helper+".attempt", 0o755); err != nil {
		t.Fatal(err)
	}
	check(true, restarted)
}

func TestWarpdriveAllocationPoll(t *testing.T) {
	paths := []string{"/cache/tool a", "/home/runner/build"}
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-POLLING-SECRET") != "poll" {
			t.Error("missing polling secret")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("X-Warpdrive-Guest") {
		case "available":
			fmt.Fprint(w, `{"status":"unassigned","warpdrive_paths":["/cache/tool a","/home/runner/build"]}`)
		case "ready":
			fmt.Fprint(w, `{"status":"assigned"}`)
		default:
			t.Error("missing guest state")
		}
	}))
	defer server.Close()
	cfg := warpbuild.NewConfiguration()
	cfg.Servers[0].URL = server.URL
	client := warpbuild.NewAPIClient(cfg)
	d := warpdriveGuest{state: driveAvailable}
	poll := func() *warpbuild.CommonsRunnerInstanceAllocationDetails {
		t.Helper()
		v, response, err := client.V1RunnerInstanceAPI.GetRunnerInstanceAllocationDetails(t.Context(), "runner").XPOLLINGSECRET("poll").XWarpdriveGuest(d.state).Execute()
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return v
	}
	mount := func(_ context.Context, paths []string) error {
		got = append(got, paths...)
		return nil
	}
	if d.wait(t.Context(), &warpbuild.CommonsRunnerInstanceAllocationDetails{Status: new("unassigned")}, mount) || d.state != driveAvailable || len(got) != 0 {
		t.Fatal("ordinary polling changed guest state")
	}
	request := poll()
	if !d.wait(t.Context(), request, mount) || d.state != driveReady {
		t.Fatalf("preparation state %q", d.state)
	}
	if !d.wait(t.Context(), request, mount) || !slices.Equal(got, paths) {
		t.Fatalf("mounted %q", got)
	}
	if d.wait(t.Context(), poll(), mount) {
		t.Fatal("assignment blocked after mount")
	}
}

func TestWarpdriveRejectsFailedAndContradictoryAllocations(t *testing.T) {
	paths := []string{"/cache"}
	for name, tc := range map[string]struct {
		state, status string
		paths         []string
		calls         int
	}{
		"helper failed":                   {driveAvailable, "unassigned", paths, 1},
		"empty paths":                     {driveAvailable, "unassigned", []string{}, 0},
		"not supported":                   {"", "unassigned", paths, 0},
		"assignment with unmounted paths": {driveAvailable, "assigned", paths, 0},
		"different second request":        {driveReady, "unassigned", paths, 0},
	} {
		t.Run(name, func(t *testing.T) {
			d := warpdriveGuest{state: tc.state, paths: []string{"/other"}}
			calls := 0
			mount := func(context.Context, []string) error { calls++; return errors.New("mount failed") }
			allocation := &warpbuild.CommonsRunnerInstanceAllocationDetails{Status: &tc.status, WarpdrivePaths: tc.paths}
			assigned := &warpbuild.CommonsRunnerInstanceAllocationDetails{Status: new("assigned")}
			for _, poll := range []*warpbuild.CommonsRunnerInstanceAllocationDetails{allocation, allocation, assigned} {
				if !d.wait(t.Context(), poll, mount) || d.state != driveFailed || calls != tc.calls {
					t.Fatalf("state %q, mount calls %d", d.state, calls)
				}
			}
		})
	}
}

func TestWarpdrivePlainAssignment(t *testing.T) {
	for _, state := range []string{"", driveAvailable} {
		d := warpdriveGuest{state: state}
		if d.wait(t.Context(), &warpbuild.CommonsRunnerInstanceAllocationDetails{Status: new("assigned")}, nil) || d.state != "" {
			t.Fatal("ordinary assignment changed")
		}
	}
}

func TestWarpdriveCommand(t *testing.T) {
	t.Setenv("BASH_ENV", "/unexpected")
	paths := []string{"/home/runner/cache with spaces", "/cache/$(touch unexpected)"}
	cmd, err := warpdriveCommand(t.Context(), paths)
	if runtime.GOOS != "linux" {
		if cmd != nil || err == nil {
			t.Fatalf("unexpected Warpdrive command on %s", runtime.GOOS)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/bin/sudo", "-n", "/bin/bash", "/run/warpbuild-warpdrive"}
	for _, p := range paths {
		want = append(want, base64.StdEncoding.EncodeToString([]byte(p)))
	}
	if !slices.Equal(cmd.Args, want) || slices.Contains(cmd.Environ(), "BASH_ENV=/unexpected") {
		t.Fatalf("unexpected command %q or inherited environment", cmd.Args)
	}
	for _, bad := range [][]string{nil, {""}, {"/"}, {"cache"}, {"/cache", "/a/../b"}, {"/a\nb"}} {
		if _, err := warpdriveCommand(t.Context(), bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestWarpdriveHelperFailureKeepsItsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	held := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 5 &")
	held.WaitDelay = 100 * time.Millisecond
	if err := helperResult(t.Context(), held); err != nil {
		t.Fatalf("a helper that passed and left a process with its output open failed: %v", err)
	}
	err := helperResult(t.Context(), exec.CommandContext(t.Context(), "/bin/sh", "-c", "echo A program has /cache open; echo detail >&2; exit 3"))
	if err == nil {
		t.Fatal("a failed helper returned no error")
	}
	for _, want := range []string{"exit status 3", "A program has /cache open", "detail"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}
