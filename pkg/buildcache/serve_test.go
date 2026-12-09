package buildcache

import (
	"context"
	"os"
	"path/filepath"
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
	opts   Options
	port   string
	cancel context.CancelFunc
	done   chan error
	logs   *logs
}

func startServe(t *testing.T, opts Options) *served {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{opts: opts, cancel: cancel, done: make(chan error, 1), logs: &logs{}}
	go func() { s.done <- serve(ctx, opts, dirDisk{dir: opts.MountDir}, s.logs) }()
	t.Cleanup(func() { s.stop(t) })
	const serving = "serving the Bazel cache on 127.0.0.1:"
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, port, ok := strings.Cut(s.logs.String(), serving); ok {
			s.port = strings.SplitN(port, "\n", 2)[0]
			break
		}
		select {
		case err := <-s.done:
			t.Fatalf("Serve returned %v\n%s", err, s.logs)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("Serve never listened\n%s", s.logs)
		}
	}
	if b, err := os.ReadFile(filepath.Join(opts.RunDir, portFile)); err != nil || string(b) != s.port+"\n" {
		t.Fatalf("port file = %q, %v; Serve listens on %s", b, err, s.port)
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

	return Options{RunDir: filepath.Join(dir, "run"), MountDir: filepath.Join(dir, "mnt"), Console: newConsole(t).path}
}

type dirDisk struct{ dir string }

func (dirDisk) Mounted() (bool, error)        { return false, nil }
func (d dirDisk) Mount(context.Context) error { return os.MkdirAll(d.dir, 0o755) }
func (d dirDisk) Usage() (float64, error)     { return usage(d.dir) }
func (dirDisk) Unmount() error                { return nil }

func TestServe(t *testing.T) {
	opts := plainOptions(t)
	s := startServe(t, opts)
	caps, cas, ac := s.clients(t)
	ctx := context.Background()

	if _, err := caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities = %v", err)
	}
	time.Sleep(50 * time.Millisecond)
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
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	opts.MountDir = filepath.Join(file, "mnt")
	opts.EnvFile = filepath.Join(t.TempDir(), "bazel-cache.env")
	if err := os.WriteFile(opts.EnvFile, []byte("WRITE=true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, opts)
	caps, cas, _ := s.clients(t)
	ctx := context.Background()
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
	if sent := (&console{path: opts.Console}).waitStats(t, 1); !sent[0].Writer || !strings.Contains(sent[0].AttachError, "not a directory") {
		t.Fatalf("stats sent at the failure = %+v", sent[0])
	}
}

func TestServePutsTheBazelrcBack(t *testing.T) {
	opts := plainOptions(t)
	opts.Bazelrc = filepath.Join(t.TempDir(), "bazel.bazelrc")
	if err := os.WriteFile(opts.Bazelrc, []byte(otherRC), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, opts)
	want := otherRC + blockBegin + "\ncommon --remote_cache=grpc://127.0.0.1:" + s.port +
		"\ncommon --experimental_remote_cache_eviction_retries=5\n" + blockEnd + "\n"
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
