package reapi

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func TestDigestMismatches(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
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

func TestWrite(t *testing.T) {
	opt, writes := returned(writeMethod)
	h := newHarness(t, opt)
	c := h.client()
	ctx := t.Context()
	data := randomBytes(2*readChunk + 999)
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
	<-writes
	if entries, err := os.ReadDir(filepath.Join(h.root, "tmp")); err != nil || len(entries) != 0 {
		t.Fatalf("a broken upload left %v, %v", entries, err)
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
	_ = stream.Send(&bspb.WriteRequest{ResourceName: uploadName(d), WriteOffset: 10, Data: data[10:], FinishWrite: true})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a second resource name = %v", err)
	}
	stream, err = c.bs.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&bspb.WriteRequest{ResourceName: uploadName(d), Data: data[:10]})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a stream without finish_write = %v", err)
	}

	name := uploadName(d)
	stream, err = c.bs.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < len(data); off += 100_000 {
		end := min(off+100_000, len(data))
		if err := stream.Send(&bspb.WriteRequest{ResourceName: name, WriteOffset: int64(off), Data: data[off:end], FinishWrite: end == len(data)}); err != nil {
			t.Fatal(err)
		}
	}
	if wr, err := stream.CloseAndRecv(); err != nil || wr.CommittedSize != d.Size {
		t.Fatalf("write repeating its resource name = %v, %v", wr, err)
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
		t.Run(name, func(t *testing.T) {
			b, err := read(t.Context(), c, tc.resource, tc.off, tc.limit)
			if status.Code(err) != tc.want || string(b) != tc.wantContent {
				t.Errorf("%q, %v", b, err)
			}
		})
	}
}

func TestCorruptReadIsDropped(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	data := randomBytes(2*readChunk + 10)
	d := digest.Of(data)
	for name, tc := range map[string]struct {
		resource string
		decode   func([]byte) []byte
	}{
		"plain": {resource: blobName(d), decode: func(b []byte) []byte { return b }},
		"zstd":  {resource: zstdName(d), decode: func(b []byte) []byte { return decompress(t, b) }},
	} {
		t.Run(name, func(t *testing.T) {
			c.upload(t, data)
			corrupt := slices.Clone(data)
			corrupt[len(corrupt)-1]++
			if err := os.WriteFile(h.path("cas", d), corrupt, 0o600); err != nil {
				t.Fatal(err)
			}
			b, err := read(t.Context(), c, tc.resource, 0, 0)
			if status.Code(err) != codes.NotFound {
				t.Fatalf("a corrupt read = %v", err)
			}
			if got := len(tc.decode(b)); got != 2*readChunk {
				t.Fatalf("a corrupt read sent %d bytes before failing, want all but the last message", got)
			}
			if _, err := os.Stat(h.path("cas", d)); !os.IsNotExist(err) {
				t.Fatal("the corrupt blob is still there")
			}
		})
	}
	if h.store.Failed() {
		t.Fatal("a corrupt blob turned the cache off")
	}
}

type sendHook struct {
	grpc.ServerStream
	before func()
}

func (s sendHook) SendMsg(m any) error {
	s.before()
	return s.ServerStream.SendMsg(m)
}

func TestShortReadIsDropped(t *testing.T) {
	paths := make(chan string, 1)
	shrink := sync.OnceFunc(func() {
		if err := os.Truncate(<-paths, readChunk+5); err != nil {
			t.Error(err)
		}
	})
	h := newHarness(t, grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info.FullMethod == readMethod {
			ss = sendHook{ServerStream: ss, before: shrink}
		}
		return handler(srv, ss)
	}))
	c := h.client()
	data := randomBytes(3 * readChunk)
	d := c.upload(t, data)[0]
	paths <- h.path("cas", d)
	if b, err := read(t.Context(), c, blobName(d), 0, 2*readChunk); status.Code(err) != codes.NotFound {
		t.Fatalf("a read past the end of a shrunk blob = %d bytes, %v", len(b), err)
	}
	if _, err := os.Stat(h.path("cas", d)); !os.IsNotExist(err) {
		t.Fatal("the short blob is still there")
	}
}

func TestParseResource(t *testing.T) {
	hash := digest.Of([]byte("x")).HashString()
	for name, tc := range map[string]struct {
		upload bool
		ok     bool
		zstd   bool
	}{
		"blobs/" + hash + "/1":                            {ok: true},
		"inst/a/b/blobs/" + hash + "/1":                   {ok: true},
		"blobs/sha256/" + hash + "/1":                     {ok: true},
		"compressed-blobs/zstd/" + hash + "/1":            {ok: true, zstd: true},
		"compressed-blobs/zstd/sha256/" + hash + "/1":     {ok: true, zstd: true},
		"compressed-blobs/deflate/" + hash + "/1":         {},
		"compressed-blobs/identity/" + hash + "/1":        {},
		"compressed-blobs/" + hash + "/1":                 {},
		"blobs/" + hash + "/1/trailing":                   {},
		"blobs/" + hash:                                   {},
		"blobs/" + hash + "/-1":                           {},
		"blobs/" + hash + "/+1":                           {},
		"blobs/" + hash + "/01":                           {},
		"blobs/" + hash + "/-0":                           {},
		"blobs/" + hash[:10] + "/1":                       {},
		"blobs/" + strings.ToUpper(hash) + "/1":           {},
		"blobs/blake3/" + hash + "/1":                     {},
		"uploads/u/blobs/" + hash + "/1":                  {},
		"inst/uploads/u1/blobs/" + hash + "/1":            {upload: true, ok: true},
		"uploads/u1/blobs/" + hash + "/1/some/metadata":   {upload: true, ok: true},
		"uploads/u1/compressed-blobs/zstd/" + hash + "/1": {upload: true, ok: true, zstd: true},
		"uploads//blobs/" + hash + "/1":                   {upload: true},
		"blobs/" + hash + "/1/../x":                       {upload: true},
		"actionResults/" + hash + "/1":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			d, c, err := parseResource(name, tc.upload)
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
			if err != nil {
				if status.Code(err) != codes.InvalidArgument {
					t.Errorf("code %v", status.Code(err))
				}
				return
			}
			if d != digest.Of([]byte("x")) || (c == repb.Compressor_ZSTD) != tc.zstd {
				t.Errorf("%v, %v", d, c)
			}
		})
	}
}
