package buildcache

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const nxTask = "/v1/cache/17615622717072653869"

func (s *served) nx(t *testing.T, method, path string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://127.0.0.1:"+s.nxPort+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	return res.StatusCode, string(b)
}

// A job that asked for Nx's cache alone gets no Bazel settings: they stop a Bazel older than 6.3.
func TestServeNxAlone(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools, opts.Writer = []string{ToolNx}, true
	if err := os.WriteFile(opts.Bazelrc, []byte(otherRC+rcBlock("1")), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, opts)
	if s.port != "" || s.turboPort != "" || s.nxPort == "" {
		t.Fatalf("Bazel's cache listens on %q, Turborepo's on %q and Nx's on %q", s.port, s.turboPort, s.nxPort)
	}
	missing(t, filepath.Join(opts.RunDir, portFile))
	missing(t, filepath.Join(opts.RunDir, turboPortFile))
	if rc, _ := os.ReadFile(opts.Bazelrc); string(rc) != otherRC {
		t.Fatalf("bazelrc = %q", rc)
	}

	if code, body := s.nx(t, http.MethodGet, nxTask, nil); code != http.StatusNotFound {
		t.Fatalf("GET before the upload = %d %s", code, body)
	}
	outputs := []byte("a task's outputs")
	if code, body := s.nx(t, http.MethodPut, nxTask, outputs); code != http.StatusOK {
		t.Fatalf("PUT = %d %s", code, body)
	}
	if code, _ := s.nx(t, http.MethodPut, nxTask, []byte("another run's outputs")); code != http.StatusConflict {
		t.Fatalf("a second PUT = %d", code)
	}
	if code, body := s.nx(t, http.MethodGet, nxTask, nil); code != http.StatusOK || body != string(outputs) {
		t.Fatalf("GET = %d %q", code, body)
	}
	for _, dir := range []string{store.NxDir, store.TurboDir, store.BazelDir} {
		if info, err := os.Lstat(filepath.Join(opts.MountDir, dir)); err != nil || !info.IsDir() {
			t.Fatalf("%s on the disk: %v, %v", dir, info, err)
		}
	}

	port := s.nxPort
	s.stop(t)
	want := Stats{Attached: true, Writer: true, Tools: ToolStats{Nx: Counts{Hits: 1, Misses: 1, BytesRead: int64(len(outputs)), BytesWritten: int64(len(outputs))}}}
	stats, err := readStats(filepath.Join(opts.RunDir, statsFile))
	if stats.AttachMS = 0; err != nil || stats != want || !stats.used() {
		t.Fatalf("stats = %+v, %v; want %+v", stats, err, want)
	}
	if !strings.Contains(s.logs.String(), "serving the Nx cache on 127.0.0.1:"+port) || strings.Contains(s.logs.String(), "Bazel") {
		t.Fatalf("logs:\n%s", s.logs)
	}
	if s = startServe(t, opts); s.nxPort != port {
		t.Fatalf("a restart moved from port %s to %s", port, s.nxPort)
	}
}

// A job whose disk is not saved has its uploads refused, and an upload alone does not mount the disk.
func TestServeNxForAJobThatDoesNotSave(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools = []string{ToolNx}
	disk := &fakeDisk{dir: opts.MountDir}
	s := startServeOn(t, opts, disk)
	if code, body := s.nx(t, http.MethodPut, nxTask, []byte("outputs")); code != http.StatusForbidden {
		t.Fatalf("PUT = %d %s", code, body)
	}
	if mounts, _ := disk.count(); mounts != 0 {
		t.Fatalf("%d mounts for a refused upload", mounts)
	}
	if code, _ := s.nx(t, http.MethodGet, nxTask, nil); code != http.StatusNotFound {
		t.Fatalf("GET = %d", code)
	}
	s.stop(t)
	if stats, _ := readStats(filepath.Join(opts.RunDir, statsFile)); stats.Writer || stats.Tools.Nx.Misses != 1 || stats.Tools.Nx.BytesWritten != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestServeAllThreeToolsOnOneAttach(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools, opts.Writer = []string{ToolBazel, ToolTurbo, ToolNx}, true
	disk := &fakeDisk{dir: opts.MountDir}
	s := startServeOn(t, opts, disk)
	if rc, _ := os.ReadFile(opts.Bazelrc); string(rc) != rcBlock(s.port) {
		t.Fatalf("bazelrc = %q", rc)
	}
	ports := map[string]bool{s.port: true, s.turboPort: true, s.nxPort: true}
	if len(ports) != 3 || ports[""] {
		t.Fatalf("Bazel's cache listens on %q, Turborepo's on %q and Nx's on %q", s.port, s.turboPort, s.nxPort)
	}

	if code, body := s.nx(t, http.MethodPut, nxTask, []byte("nx outputs")); code != http.StatusOK {
		t.Fatalf("Nx PUT = %d %s", code, body)
	}
	if code, body := s.turbo(t, http.MethodPut, turboTask, []byte("outputs")); code != http.StatusAccepted {
		t.Fatalf("Turborepo PUT = %d %s", code, body)
	}
	_, cas, _ := s.clients(t)
	d := digest.Of([]byte("a blob"))
	if _, err := cas.FindMissingBlobs(t.Context(), &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: d.HashString(), SizeBytes: d.Size}}}); err != nil {
		t.Fatal(err)
	}
	if mounts, _ := disk.count(); mounts != 1 {
		t.Fatalf("%d mounts for the three tools' calls", mounts)
	}
	s.stop(t)
	stats, err := readStats(filepath.Join(opts.RunDir, statsFile))
	if err != nil || stats.Tools.Nx.BytesWritten != 10 || stats.Tools.Turbo.BytesWritten != 7 || stats.Hits != 0 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
}
