package buildcache

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

type served struct {
	opts      Options
	port      string
	turboPort string
	nxPort    string
	reports   chan Stats
	cancel    context.CancelFunc
	done      chan error
	logs      *logs
}

func startServe(t *testing.T, opts Options) *served {
	t.Helper()

	return startServeOn(t, opts, dirDisk{dir: opts.MountDir})
}

func startServeOn(t *testing.T, opts Options, disk cacheDisk) *served {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s := &served{opts: opts, reports: make(chan Stats, 8), cancel: cancel, done: make(chan error, 1), logs: &logs{}}
	report := func(st Stats) error {
		s.reports <- st
		return nil
	}
	srv, err := start(ctx, opts, disk, report, s.logs)
	if err != nil {
		cancel()
		t.Fatalf("start = %v\n%s", err, s.logs)
	}
	go func() { s.done <- srv.run(ctx) }()
	t.Cleanup(func() { s.stop(t) })
	for _, f := range srv.fronts {
		port, file := &s.port, portFile
		switch f.name {
		case "Turborepo":
			port, file = &s.turboPort, turboPortFile
		case "Nx":
			port, file = &s.nxPort, nxPortFile
		}
		*port = strconv.Itoa(f.ln.Addr().(*net.TCPAddr).Port)
		if b, err := os.ReadFile(filepath.Join(opts.RunDir, file)); err != nil || string(b) != *port+"\n" {
			t.Fatalf("%s = %q, %v; the %s cache listens on %s", file, b, err, f.name, *port)
		}
	}

	return s
}

func (s *served) stop(t *testing.T) {
	t.Helper()
	if s.cancel == nil {
		return
	}
	s.cancel()
	s.cancel = nil
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("Serve did not stop")
	}
}

func (s *served) clients(t *testing.T) (repb.CapabilitiesClient, repb.ContentAddressableStorageClient, repb.ActionCacheClient) {
	t.Helper()
	conn, err := grpc.NewClient("127.0.0.1:"+s.port, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return repb.NewCapabilitiesClient(conn), repb.NewContentAddressableStorageClient(conn), repb.NewActionCacheClient(conn)
}

func plainOptions(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()

	return Options{RunDir: filepath.Join(dir, "run"), MountDir: filepath.Join(dir, "mnt"), Bazelrc: filepath.Join(dir, "bazel.bazelrc")}
}

type dirDisk struct{ dir string }

func (dirDisk) Mounted() (bool, error)        { return false, nil }
func (d dirDisk) Mount(context.Context) error { return os.MkdirAll(d.dir, 0o755) }
func (dirDisk) Usage() (float64, error)       { return 0, nil }
func (dirDisk) Unmount(context.Context) error { return nil }
func (dirDisk) Renew(context.Context) error   { return nil }

func rcBlock(port string) string {
	return blockBegin + "\n# Needs Bazel 6.3 or later. To turn this off, remove bazel.cache=true from runs-on.\ncommon --remote_cache=grpc://127.0.0.1:" + port +
		"\ncommon --experimental_remote_cache_eviction_retries=5\n" + blockEnd + "\n"
}

func TestHostOptionsReadTheWriteFlagTheUnitSets(t *testing.T) {
	for value, want := range map[string]bool{"true": true, "false": false, "": false, "yes": false} {
		t.Setenv("WARPBUILD_BAZEL_CACHE_WRITE", value)
		if got := HostOptions().Writer; got != want {
			t.Errorf("WARPBUILD_BAZEL_CACHE_WRITE=%q: Writer = %v, want %v", value, got, want)
		}
	}
}

func TestServe(t *testing.T) {
	opts := plainOptions(t)
	s := startServe(t, opts)
	caps, cas, ac := s.clients(t)
	ctx := t.Context()

	if _, err := caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities = %v", err)
	}
	if _, err := os.Stat(opts.MountDir); !os.IsNotExist(err) {
		t.Fatalf("the disk was mounted before any call: %v", err)
	}
	out := []byte("an output")
	d := digest.Of(out)
	missing, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: d.HashString(), SizeBytes: d.Size}}})
	if err != nil || len(missing.MissingBlobDigests) != 1 {
		t.Fatalf("FindMissingBlobs = %v, %v", missing, err)
	}
	resp, err := cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: &repb.Digest{Hash: d.HashString(), SizeBytes: d.Size}, Data: out},
	}})
	if err != nil || resp.Responses[0].Status.GetCode() != 0 {
		t.Fatalf("BatchUpdateBlobs = %v, %v", resp, err)
	}
	action := digest.Of([]byte("action"))
	actionDigest := &repb.Digest{Hash: action.HashString(), SizeBytes: action.Size}
	result := &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "out", Digest: &repb.Digest{Hash: d.HashString(), SizeBytes: d.Size}}}}
	if _, err := ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: actionDigest, ActionResult: result}); err != nil {
		t.Fatal(err)
	}
	if _, err := ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: actionDigest}); err != nil {
		t.Fatal(err)
	}
	other := digest.Of([]byte("other action"))
	if _, err := ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: &repb.Digest{Hash: other.HashString(), SizeBytes: other.Size}}); status.Code(err) != codes.NotFound {
		t.Fatalf("a miss = %v", err)
	}
	h := d.HashString()
	if _, err := os.Stat(filepath.Join(opts.MountDir, "bazel", "cas", h[:2], h)); err != nil {
		t.Fatal(err)
	}

	port := s.port
	s.stop(t)
	stats, err := readStats(filepath.Join(opts.RunDir, statsFile))
	if err != nil || !stats.Attached || stats.Hits != 1 || stats.Misses != 1 || stats.BytesWritten <= d.Size || stats.BytesRead == 0 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}

	s = startServe(t, opts)
	if s.port != port {
		t.Fatalf("a restart moved from port %s to %s", port, s.port)
	}
	_, _, ac = s.clients(t)
	if _, err := ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: actionDigest}); err != nil {
		t.Fatal(err)
	}
	s.stop(t)
	if stats, _ := readStats(filepath.Join(opts.RunDir, statsFile)); stats.Hits != 2 {
		t.Fatalf("a restart lost the counts: %+v", stats)
	}
}

func TestServeAfterAFailedAttach(t *testing.T) {
	opts := plainOptions(t)
	opts.Writer = true
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	opts.MountDir = filepath.Join(file, "mnt")
	s := startServe(t, opts)
	caps, cas, _ := s.clients(t)
	ctx := t.Context()
	d := digest.Of([]byte("x"))
	for range 2 {
		_, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: d.HashString(), SizeBytes: d.Size}}})
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("FindMissingBlobs = %v", err)
		}
	}
	if _, err := caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities = %v", err)
	}
	select {
	case sent := <-s.reports:
		if !sent.Writer || !strings.Contains(sent.AttachError, "not a directory") {
			t.Fatalf("stats sent at the failure = %+v", sent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no stats sent at the failure")
	}
}

func TestServePutsTheBazelrcBack(t *testing.T) {
	opts := plainOptions(t)
	if err := os.WriteFile(opts.Bazelrc, []byte(otherRC), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, opts)
	want := otherRC + rcBlock(s.port)
	if got, _ := os.ReadFile(opts.Bazelrc); string(got) != want {
		t.Fatalf("bazelrc:\n%s\nwant:\n%s", got, want)
	}
	s.stop(t)
	if err := removeBlock(opts.Bazelrc); err != nil {
		t.Fatal(err)
	}

	if s = startServe(t, opts); !strings.Contains(want, ":"+s.port+"\n") {
		t.Fatalf("a restart moved to port %s", s.port)
	}
	if got, _ := os.ReadFile(opts.Bazelrc); string(got) != want {
		t.Fatalf("after a restart, bazelrc:\n%s\nwant:\n%s", got, want)
	}
}

func listenNotify(t *testing.T) *net.UnixConn {
	t.Helper()
	dir, err := os.MkdirTemp("", "notify")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(dir, "sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("NOTIFY_SOCKET", path)

	return conn
}

// A marker sent now arrives after anything sent before, so nothing waits for a message that never comes.
func received(t *testing.T, conn *net.UnixConn) []string {
	t.Helper()
	const marker = "test: end"
	if _, err := conn.WriteToUnix([]byte(marker), conn.LocalAddr().(*net.UnixAddr)); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var got []string
	b := make([]byte, 256)
	for {
		n, err := conn.Read(b)
		if err != nil {
			t.Fatal(err)
		}
		if string(b[:n]) == marker {
			return got
		}
		got = append(got, string(b[:n]))
	}
}

func TestServeTellsSystemdOnceItServes(t *testing.T) {
	notify := listenNotify(t)
	opts := plainOptions(t)
	s := startServe(t, opts)
	if got := received(t, notify); !slices.Equal(got, []string{"READY=1"}) {
		t.Fatalf("systemd got %q, want READY=1 once", got)
	}
	if b, err := os.ReadFile(opts.Bazelrc); err != nil || string(b) != rcBlock(s.port) {
		t.Fatalf("bazelrc = %q, %v", b, err)
	}
	caps, _, _ := s.clients(t)
	if _, err := caps.GetCapabilities(t.Context(), &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities = %v", err)
	}
}

func TestServeFailsToStartWithoutItsPortAndBazelrc(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, breaks := range map[string]func(t *testing.T, opts *Options) (says string){
		"port file": func(t *testing.T, opts *Options) string {
			if err := os.MkdirAll(filepath.Join(opts.RunDir, portFile, "taken"), 0o755); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(opts.RunDir, portFile)
		},
		"bazelrc": func(_ *testing.T, opts *Options) string {
			opts.Bazelrc = filepath.Join(file, "bazel.bazelrc")
			return "add the cache to " + opts.Bazelrc
		},
	} {
		t.Run(name, func(t *testing.T) {
			notify := listenNotify(t)
			opts := plainOptions(t)
			says := breaks(t, &opts)

			_, err := start(t.Context(), opts, dirDisk{dir: opts.MountDir}, func(Stats) error { return nil }, &logs{})

			if err == nil || !strings.Contains(err.Error(), says) {
				t.Fatalf("start = %v, want a failure naming %s", err, says)
			}
			if got := received(t, notify); len(got) != 0 {
				t.Fatalf("a failed start told systemd %q", got)
			}
		})
	}
}
