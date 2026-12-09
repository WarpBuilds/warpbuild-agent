package reapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

func TestIntegration(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()

	caps, err := c.caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{InstanceName: "my-instance"})
	if err != nil {
		t.Fatal(err)
	}
	cc := caps.CacheCapabilities
	if !slices.Equal(cc.DigestFunctions, []repb.DigestFunction_Value{repb.DigestFunction_SHA256}) ||
		!cc.ActionCacheUpdateCapabilities.UpdateEnabled || len(cc.SupportedCompressors) != 0 ||
		len(cc.SupportedBatchUpdateCompressors) != 0 || cc.MaxBatchTotalSizeBytes != MaxBatchTotalSize || caps.ExecutionCapabilities != nil {
		t.Fatalf("capabilities = %v", caps)
	}

	small1, small2 := []byte("int main() { return 0; }"), randomBytes(t, 3000)
	big := randomBytes(t, 3*readChunk+17)
	stdout := []byte("compiled ok\n")
	all := []digest.Digest{digest.Of(small1), digest.Of(small2), digest.Of(big), digest.Of(stdout)}
	missing, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(all[0]), pd(all[1]), pd(all[2]), pd(all[3]), pd(digest.Empty)}})
	if err != nil || len(missing.MissingBlobDigests) != 4 {
		t.Fatalf("missing = %v, %v", missing, err)
	}

	c.upload(t, small1, stdout, small2)
	wr, err := write(ctx, c, uploadName(all[2]), big, 50_000)
	if err != nil || wr.CommittedSize != all[2].Size {
		t.Fatalf("bytestream write = %v, %v", wr, err)
	}
	missing, err = c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(all[0]), pd(all[1]), pd(all[2]), pd(all[3])}})
	if err != nil || len(missing.MissingBlobDigests) != 0 {
		t.Fatalf("missing after upload = %v, %v", missing, err)
	}

	action := digest.Of([]byte("action: cc main.c"))
	result := &repb.ActionResult{
		OutputFiles:  []*repb.OutputFile{{Path: "main.o", Digest: pd(all[1])}, {Path: "main", Digest: pd(all[2]), IsExecutable: true}},
		StdoutDigest: pd(all[3]),
	}
	if _, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(action)}); status.Code(err) != codes.NotFound {
		t.Fatalf("lookup before the update = %v", err)
	}
	if _, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(action), ActionResult: result}); err != nil {
		t.Fatal(err)
	}
	got, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{InstanceName: "other-instance", ActionDigest: pd(action)})
	if err != nil || !proto.Equal(got, result) {
		t.Fatalf("action result = %v, %v", got, err)
	}
	b, err := read(ctx, c, blobName(all[2]), 0, 0)
	if err != nil || !bytes.Equal(b, big) {
		t.Fatalf("read %d bytes, %v", len(b), err)
	}
	b, err = read(ctx, c, blobName(all[2]), readChunk-5, 100)
	if err != nil || !bytes.Equal(b, big[readChunk-5:readChunk+95]) {
		t.Fatalf("ranged read = %d bytes, %v", len(b), err)
	}
	br, err := c.cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests:               []*repb.Digest{pd(all[0]), pd(all[1]), pd(digest.Empty), pd(digest.Of([]byte("nope")))},
		AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(br.Responses[0].Data, small1) || !bytes.Equal(br.Responses[1].Data, small2) || br.Responses[1].Compressor != repb.Compressor_IDENTITY ||
		br.Responses[2].Status.GetCode() != 0 || br.Responses[3].Status.GetCode() != int32(codes.NotFound) {
		t.Fatalf("batch read = %v", br.Responses)
	}

	if hits, misses := h.stats.hits.Load(), h.stats.misses.Load(); hits != 1 || misses != 1 {
		t.Fatalf("hits, misses = %d, %d", hits, misses)
	}
	blobs := int64(len(small1) + len(small2) + len(big) + len(stdout))
	if wrote := h.stats.wrote.Load(); wrote <= blobs {
		t.Fatalf("bytes written = %d, want the %d of the blobs and the action result", wrote, blobs)
	}
	if got := h.stats.read.Load(); got < int64(len(big)+100+len(small1)+len(small2)) {
		t.Fatalf("bytes read = %d", got)
	}
}

func dataCalls(ctx context.Context, c *client, d digest.Digest) map[string]func() error {
	return map[string]func() error{
		"GetActionResult": func() error {
			_, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(d)})
			return err
		},
		"UpdateActionResult": func() error {
			_, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(d), ActionResult: &repb.ActionResult{}})
			return err
		},
		"FindMissingBlobs": func() error {
			_, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(d)}})
			return err
		},
		"BatchUpdateBlobs": func() error {
			_, err := c.cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: pd(d), Data: []byte("x")}}})
			return err
		},
		"BatchReadBlobs": func() error {
			_, err := c.cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{pd(d)}})
			return err
		},
		"GetTree": func() error {
			_, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(d)})
			return err
		},
		"Read": func() error {
			_, err := read(ctx, c, blobName(d), 0, 0)
			return err
		},
		"Write": func() error {
			_, err := write(ctx, c, uploadName(d), []byte("x"), 1)
			return err
		},
		"QueryWriteStatus": func() error {
			_, err := c.bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: uploadName(d)})
			return err
		},
	}
}

func TestUnattached(t *testing.T) {
	_, addr := serve(t, disk{err: errors.New("the cache disk is not attached: /dev/disk/by-path/pci-0000:00:06.0 did not appear: context deadline exceeded")})
	c := dial(t, addr)
	ctx := context.Background()

	if _, err := c.caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("capabilities need no disk: %v", err)
	}
	for name, call := range dataCalls(ctx, c, digest.Of([]byte("x"))) {
		err := call()
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "did not appear") {
			t.Errorf("%s = %v", name, err)
		}
	}
}

func TestDiskFailed(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	d := c.upload(t, []byte("x"))[0]
	h.store.Fail(&fs.PathError{Op: "read", Path: h.path("cas", d), Err: syscall.EIO})

	if _, err := c.caps.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("capabilities need no disk: %v", err)
	}
	for name, call := range dataCalls(ctx, c, d) {
		err := call()
		if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "the cache disk failed" {
			t.Errorf("%s = %v", name, err)
		}
	}
	err := toStatus(fmt.Errorf("%w: %w", store.ErrDiskFailed, &fs.PathError{Op: "write", Path: "/x", Err: syscall.EROFS}))
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "the cache disk failed" {
		t.Fatalf("a call that meets the failure = %v", err)
	}
}

type attaching struct {
	release chan struct{}
	st      *store.Store
}

func (d attaching) Store(ctx context.Context) (*store.Store, error) {
	select {
	case <-d.release:
		return d.st, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestDataCallsWaitForTheAttach(t *testing.T) {
	st, err := store.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := attaching{release: make(chan struct{}), st: st}
	_, addr := serve(t, d)
	c := dial(t, addr)
	blob := digest.Of([]byte("x"))
	done := make(chan error, 1)
	go func() {
		_, err := c.cas.FindMissingBlobs(context.Background(), &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(blob)}})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a call during the attach returned at once: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(d.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the call after the attach = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call never returned")
	}
}

func TestDiskFullIsNotRetried(t *testing.T) {
	for _, path := range []string{"/mnt/warpbuild-cache/bazel/tmp/cas-1", "/mnt/warpbuild-cache/bazel/tmp/ac-2"} {
		err := toStatus(&fs.PathError{Op: "write", Path: path, Err: syscall.ENOSPC})
		if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "the cache disk is full" {
			t.Fatalf("a full disk = %v", err)
		}
	}
}
