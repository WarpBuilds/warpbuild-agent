package buildcache

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const turboTask = "/v8/artifacts/0a1b2c3d4e5f6789?slug=warpbuild"

func (s *served) turbo(t *testing.T, method, path string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://127.0.0.1:"+s.turboPort+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer warpbuild")
	req.Header.Set("x-artifact-duration", "1200")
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

func missing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is there: %v", path, err)
	}
}

// A job that asked for Turborepo's cache alone gets no Bazel settings: they stop a Bazel older than 6.3.
func TestServeTurborepoAlone(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools = []string{ToolTurbo}
	// A block that a serve of an earlier boot left names a port that nothing listens on.
	if err := os.WriteFile(opts.Bazelrc, []byte(otherRC+rcBlock("1")), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, opts)
	if s.port != "" || s.turboPort == "" {
		t.Fatalf("Bazel's cache listens on %q and Turborepo's on %q", s.port, s.turboPort)
	}
	missing(t, filepath.Join(opts.RunDir, portFile))
	if rc, _ := os.ReadFile(opts.Bazelrc); string(rc) != otherRC {
		t.Fatalf("bazelrc = %q", rc)
	}

	if code, body := s.turbo(t, http.MethodGet, "/v8/artifacts/status?slug=warpbuild", nil); code != http.StatusOK || body != `{"status":"enabled","readOnly":true}` {
		t.Fatalf("status = %d %s", code, body)
	}
	missing(t, opts.MountDir)
	if code, body := s.turbo(t, http.MethodGet, turboTask, nil); code != http.StatusNotFound {
		t.Fatalf("GET before the upload = %d %s", code, body)
	}
	outputs := []byte("a task's outputs")
	if code, body := s.turbo(t, http.MethodPut, turboTask, outputs); code != http.StatusAccepted {
		t.Fatalf("PUT = %d %s", code, body)
	}
	if code, body := s.turbo(t, http.MethodGet, turboTask, nil); code != http.StatusOK || body != string(outputs) {
		t.Fatalf("GET = %d %q", code, body)
	}
	for _, dir := range []string{store.TurboDir, store.BazelDir} {
		if info, err := os.Lstat(filepath.Join(opts.MountDir, dir)); err != nil || !info.IsDir() {
			t.Fatalf("%s on the disk: %v, %v", dir, info, err)
		}
	}

	port := s.turboPort
	s.stop(t)
	want := Stats{Attached: true, Tools: ToolStats{Turbo: Counts{Hits: 1, Misses: 1, BytesRead: int64(len(outputs)), BytesWritten: int64(len(outputs))}}}
	stats, err := readStats(filepath.Join(opts.RunDir, statsFile))
	if stats.AttachMS = 0; err != nil || stats != want || !stats.used() {
		t.Fatalf("stats = %+v, %v; want %+v", stats, err, want)
	}
	if !strings.Contains(s.logs.String(), "serving the Turborepo cache on 127.0.0.1:"+port) || strings.Contains(s.logs.String(), "Bazel") {
		t.Fatalf("logs:\n%s", s.logs)
	}

	if s = startServe(t, opts); s.turboPort != port {
		t.Fatalf("a restart moved from port %s to %s", port, s.turboPort)
	}
	if code, body := s.turbo(t, http.MethodGet, turboTask, nil); code != http.StatusOK || body != string(outputs) {
		t.Fatalf("GET after a restart = %d %q", code, body)
	}
	s.stop(t)
	if stats, _ := readStats(filepath.Join(opts.RunDir, statsFile)); stats.Tools.Turbo.Hits != 2 || stats.Hits != 0 {
		t.Fatalf("a restart lost the counts: %+v", stats)
	}
}

func TestServeBothToolsOnOneAttach(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools, opts.Writer = []string{ToolBazel, ToolTurbo}, true
	disk := &fakeDisk{dir: opts.MountDir}
	s := startServeOn(t, opts, disk)
	if rc, _ := os.ReadFile(opts.Bazelrc); string(rc) != rcBlock(s.port) {
		t.Fatalf("bazelrc = %q", rc)
	}
	if s.turboPort == "" || s.turboPort == s.port {
		t.Fatalf("Bazel's cache listens on %q and Turborepo's on %q", s.port, s.turboPort)
	}
	// A job whose disk is saved is not told to skip its uploads.
	if code, body := s.turbo(t, http.MethodGet, "/v8/artifacts/status", nil); code != http.StatusOK || body != `{"status":"enabled"}` {
		t.Fatalf("status = %d %s", code, body)
	}
	if mounts, _ := disk.count(); mounts != 0 {
		t.Fatalf("%d mounts before any call for data", mounts)
	}

	if code, body := s.turbo(t, http.MethodPut, turboTask, []byte("outputs")); code != http.StatusAccepted {
		t.Fatalf("PUT = %d %s", code, body)
	}
	_, cas, _ := s.clients(t)
	d := digest.Of([]byte("a blob"))
	if _, err := cas.FindMissingBlobs(t.Context(), &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: d.HashString(), SizeBytes: d.Size}}}); err != nil {
		t.Fatal(err)
	}
	if mounts, _ := disk.count(); mounts != 1 {
		t.Fatalf("%d mounts for the two tools' calls", mounts)
	}
	s.stop(t)
	stats, err := readStats(filepath.Join(opts.RunDir, statsFile))
	if err != nil || !stats.Attached || !stats.Writer || stats.Tools.Turbo.BytesWritten != 7 || stats.Hits != 0 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
}

// cache finish gives cache serve serveStop to stop, and a job can end while turbo is still uploading or waiting for a
// disk that never came.
func TestServeStopsWithTurboreposCallsUnderWay(t *testing.T) {
	opts := plainOptions(t)
	opts.Tools = []string{ToolBazel, ToolTurbo}
	s := startServeOn(t, opts, &fakeDisk{dir: opts.MountDir, release: make(chan struct{})})

	// It waits for a disk that does not come. Its answer, or the end of its connection, comes with the stop.
	waiting := make(chan struct{})
	go func() {
		defer close(waiting)
		if res, err := http.Get("http://127.0.0.1:" + s.turboPort + turboTask); err == nil {
			res.Body.Close()
		}
	}()
	upload, err := net.Dial("tcp", "127.0.0.1:"+s.turboPort)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Close()
	if _, err := upload.Write([]byte("PUT " + turboTask + " HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)

	started := time.Now()
	s.stop(t)
	if took := time.Since(started); took >= serveStop {
		t.Fatalf("cache serve took %s to stop, and cache finish kills it after %s", took, serveStop)
	}
	for _, port := range []string{s.port, s.turboPort} {
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			t.Fatalf("a restart cannot listen on %s again: %v", port, err)
		}
		ln.Close()
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the download that waited for the disk was never answered")
	}
}

func TestServeRefusesToolsItDoesNotKnow(t *testing.T) {
	for _, tools := range [][]string{{"gradle"}, {ToolBazel, "sccache"}, {ToolTurbo, ToolTurbo}, {ToolNx, ToolBazel, ToolNx}, {""}} {
		opts := plainOptions(t)
		opts.Tools = tools
		if _, err := start(t.Context(), opts, dirDisk{dir: opts.MountDir}, func(Stats) error { return nil }, &logs{}); err == nil || !strings.Contains(err.Error(), "cannot serve the caches of") {
			t.Fatalf("start with tools %q = %v", tools, err)
		}
		missing(t, opts.RunDir)
		missing(t, opts.Bazelrc)
	}
}

func TestFinishTrimsEveryToolsEntries(t *testing.T) {
	ft := newFinishTest(t, true, Stats{Attached: true, Tools: ToolStats{Turbo: Counts{Hits: 1}, Nx: Counts{Hits: 1}}})
	var olds []string
	kept := map[string]*store.Archives{}
	for _, dir := range []string{store.TurboDir, store.NxDir} {
		archives, err := store.OpenArchives(filepath.Join(ft.opts.MountDir, dir), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		kept[dir] = archives
		for _, key := range []string{"old", "new"} {
			w, err := archives.NewWriter(key, 3, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(key)); err != nil {
				t.Fatal(err)
			}
			if err := w.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		old, err := filepath.Glob(filepath.Join(ft.opts.MountDir, dir, "archives", "*", "old"))
		if err != nil || len(old) != 1 {
			t.Fatalf("the old archive is at %v, %v", old, err)
		}
		when := ft.agedBy(31)
		if err := os.Chtimes(old[0], when, when); err != nil {
			t.Fatal(err)
		}
		olds = append(olds, old[0])
	}
	ft.run(t)

	for _, old := range olds {
		if exists(t, old) {
			t.Fatalf("%s, unused for 31 days, was kept", old)
		}
	}
	for dir, archives := range kept {
		ar, err := archives.Peek("new")
		if err != nil {
			t.Fatalf("the %s archive stored by this job: %v", dir, err)
		}
		ar.Close()
	}
	if left := ft.left(t); len(left) != 2 {
		t.Fatalf("left Bazel entries %v days old", left)
	}
	// Bazel's two entries of 31 days, and the two archives.
	if got, _ := readStats(filepath.Join(ft.opts.RunDir, statsFile)); got.EntriesTrimmed != 4 || got.TrimDays != 30 {
		t.Fatalf("stats file = %+v", got)
	}
}
