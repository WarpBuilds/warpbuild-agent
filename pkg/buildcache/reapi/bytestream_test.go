package reapi

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func TestDigestMismatches(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	claimed := digest.Of([]byte("what the client said"))
	resp, err := c.cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: pd(claimed), Data: []byte("what the client sent")},
	}})
	if err != nil || resp.Responses[0].Status.GetCode() != int32(codes.InvalidArgument) {
		t.Fatalf("batch = %v, %v", resp, err)
	}
	if _, err := write(ctx, c, uploadName(claimed), []byte("what the client sent"), 7); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bytestream = %v", err)
	}
	if _, err := write(ctx, c, uploadName(claimed), []byte("what the client said, and more"), 7); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a write longer than its digest = %v", err)
	}
	missing, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(claimed)}})
	if err != nil || len(missing.MissingBlobDigests) != 1 {
		t.Fatalf("a rejected blob was stored: %v %v", missing, err)
	}
	if _, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: "abc", SizeBytes: 1}}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed digest: %v", err)
	}
	_, err = c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(claimed)}, DigestFunction: repb.DigestFunction_BLAKE3})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("another digest function: %v", err)
	}
	if h.stats.wrote.Load() != 0 {
		t.Fatalf("rejected writes counted %d bytes", h.stats.wrote.Load())
	}
}

func TestCompressionIsRefused(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	data := []byte("plain")
	d := digest.Of(data)
	resp, err := c.cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: pd(d), Data: data, Compressor: repb.Compressor_ZSTD},
	}})
	if err != nil || resp.Responses[0].Status.GetCode() != int32(codes.InvalidArgument) {
		t.Fatalf("a zstd batch update = %v, %v", resp, err)
	}
	if _, err := write(ctx, c, "uploads/"+newUUID()+"/compressed-blobs/zstd/"+d.HashString()+"/"+itoa(d.Size), data, 10); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a compressed write = %v", err)
	}
	c.upload(t, data)
	if _, err := read(ctx, c, "compressed-blobs/zstd/"+d.HashString()+"/"+itoa(d.Size), 0, 0); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a compressed read = %v", err)
	}
}

func TestWrite(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	data := randomBytes(t, 2*readChunk+999)
	d := digest.Of(data)
	query := func() *bspb.QueryWriteStatusResponse {
		t.Helper()
		st, err := c.bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: uploadName(d)})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := query(); st.Complete || st.CommittedSize != 0 {
		t.Fatalf("status before the write = %v", st)
	}

	broken, cancel := context.WithCancel(ctx)
	stream, err := c.bs.Write(broken)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&bspb.WriteRequest{ResourceName: uploadName(d), Data: data[:1000]}); err != nil {
		t.Fatal(err)
	}
	cancel()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if entries, _ := os.ReadDir(h.root + "/tmp"); len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a broken upload left its temporary file")
		}
	}
	if st := query(); st.Complete || st.CommittedSize != 0 {
		t.Fatalf("status after a broken write = %v", st)
	}

	if _, err := write(ctx, c, uploadName(d), data[1000:], 1000); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("starting past 0 = %v", err)
	}
	stream, err = c.bs.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&bspb.WriteRequest{ResourceName: uploadName(d), Data: data[:10]})
	_ = stream.Send(&bspb.WriteRequest{WriteOffset: 20, Data: data[20:30]})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a gap in the offsets = %v", err)
	}
	stream, err = c.bs.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&bspb.WriteRequest{ResourceName: uploadName(d), Data: data[:10]})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a stream without finish_write = %v", err)
	}

	if wr, err := write(ctx, c, uploadName(d), data, 100_000); err != nil || wr.CommittedSize != d.Size {
		t.Fatalf("write = %v, %v", wr, err)
	}
	if st := query(); !st.Complete || st.CommittedSize != d.Size {
		t.Fatalf("status after the write = %v", st)
	}
	if b, err := read(ctx, c, blobName(d), 0, 0); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("read back %d bytes, %v", len(b), err)
	}
	if wr, err := write(ctx, c, uploadName(d), data, readChunk); err != nil || wr.CommittedSize != d.Size {
		t.Fatalf("writing a blob the cache has = %v, %v", wr, err)
	}
	if got := h.stats.wrote.Load(); got != d.Size {
		t.Fatalf("bytes written = %d, want %d", got, d.Size)
	}
}

func TestReadErrors(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	d := c.upload(t, []byte("0123456789"))[0]
	for name, tc := range map[string]struct {
		resource    string
		off, limit  int64
		want        codes.Code
		wantContent string
	}{
		"whole":          {resource: blobName(d), want: codes.OK, wantContent: "0123456789"},
		"tail":           {resource: blobName(d), off: 7, want: codes.OK, wantContent: "789"},
		"window":         {resource: blobName(d), off: 2, limit: 3, want: codes.OK, wantContent: "234"},
		"at the end":     {resource: blobName(d), off: 10, want: codes.OK},
		"past the end":   {resource: blobName(d), off: 11, want: codes.OutOfRange},
		"negative":       {resource: blobName(d), off: -1, want: codes.OutOfRange},
		"negative limit": {resource: blobName(d), limit: -1, want: codes.InvalidArgument},
		"missing":        {resource: blobName(digest.Of([]byte("nope"))), want: codes.NotFound},
		"empty blob":     {resource: blobName(digest.Empty), want: codes.OK},
		"upload name":    {resource: uploadName(d), want: codes.InvalidArgument},
	} {
		b, err := read(ctx, c, tc.resource, tc.off, tc.limit)
		if status.Code(err) != tc.want || string(b) != tc.wantContent {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
}

func TestCorruptReadIsDropped(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()
	d := c.upload(t, []byte("0123456789"))[0]
	if err := os.WriteFile(h.path("cas", d), []byte("012345678X"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(ctx, c, blobName(d), 0, 0); status.Code(err) != codes.DataLoss {
		t.Fatalf("a corrupt read = %v", err)
	}
	if _, err := os.Stat(h.path("cas", d)); !os.IsNotExist(err) {
		t.Fatal("the corrupt blob is still there")
	}
}

func TestParseResource(t *testing.T) {
	hash := digest.Of([]byte("x")).HashString()
	for name, tc := range map[string]struct {
		upload bool
		ok     bool
	}{
		"blobs/" + hash + "/1":                            {ok: true},
		"inst/a/b/blobs/" + hash + "/1":                   {ok: true},
		"blobs/sha256/" + hash + "/1":                     {ok: true},
		"compressed-blobs/zstd/" + hash + "/1":            {},
		"blobs/" + hash + "/1/trailing":                   {},
		"blobs/" + hash:                                   {},
		"blobs/" + hash + "/-1":                           {},
		"blobs/" + hash[:10] + "/1":                       {},
		"blobs/blake3/" + hash + "/1":                     {},
		"uploads/u/blobs/" + hash + "/1":                  {},
		"inst/uploads/u1/blobs/" + hash + "/1":            {upload: true, ok: true},
		"uploads/u1/blobs/" + hash + "/1/some/metadata":   {upload: true, ok: true},
		"uploads/u1/compressed-blobs/zstd/" + hash + "/1": {upload: true},
		"uploads//blobs/" + hash + "/1":                   {upload: true},
		"blobs/" + hash + "/1/../x":                       {upload: true},
		"actionResults/" + hash + "/1":                    {},
	} {
		r, err := parseResource(name, tc.upload)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if tc.ok && r.d != digest.Of([]byte("x")) {
			t.Errorf("%s: %+v", name, r)
		}
		if err != nil && status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: code %v", name, status.Code(err))
		}
	}
}
