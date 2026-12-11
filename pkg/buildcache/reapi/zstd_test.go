package reapi

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func TestZstdWrite(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	data := bytes.Repeat([]byte("all work and no play makes a dull build "), 100_000)
	d := digest.Of(data)
	z := compress(t, data)
	query := func() *bspb.QueryWriteStatusResponse {
		t.Helper()
		st, err := c.bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: zstdUploadName(d)})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := query(); st.Complete || st.CommittedSize != 0 {
		t.Fatalf("status before the write = %v", st)
	}

	if wr, err := write(ctx, c, zstdUploadName(d), z, 16<<10); err != nil || wr.CommittedSize != int64(len(z)) {
		t.Fatalf("a compressed write of %d bytes = %v, %v", len(z), wr, err)
	}
	if st := query(); !st.Complete || st.CommittedSize != -1 {
		t.Fatalf("status after the write = %v", st)
	}
	if stored, err := os.ReadFile(h.path("cas", d)); err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("stored %d bytes, %v", len(stored), err)
	}
	if b, err := read(ctx, c, blobName(d), 0, 0); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("read back %d bytes, %v", len(b), err)
	}
	if wr, err := write(ctx, c, zstdUploadName(d), z, 16<<10); err != nil || wr.CommittedSize != -1 {
		t.Fatalf("a compressed write of a blob the cache has = %v, %v", wr, err)
	}
	if wr, err := write(ctx, c, uploadName(d), data, readChunk); err != nil || wr.CommittedSize != d.Size {
		t.Fatalf("a plain write of a blob the cache has = %v, %v", wr, err)
	}
	if got := h.stats.wrote.Load(); got != d.Size {
		t.Fatalf("bytes written = %d, want %d", got, d.Size)
	}
}

func TestZstdRead(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	data := slices.Concat(randomBytes(readChunk), bytes.Repeat([]byte("z"), readChunk+999))
	ds := c.upload(t, data, []byte("0123456789"))
	big, small := ds[0], ds[1]
	for name, tc := range map[string]struct {
		d          digest.Digest
		off, limit int64
		want       codes.Code
		content    []byte
	}{
		"whole":          {d: big, content: data},
		"from an offset": {d: big, off: readChunk + 7, content: data[readChunk+7:]},
		"at the end":     {d: small, off: 10},
		"empty blob":     {d: digest.Empty},
		"a limit":        {d: small, limit: 3, want: codes.InvalidArgument},
		"past the end":   {d: small, off: 11, want: codes.OutOfRange},
		"missing":        {d: digest.Of([]byte("nope")), want: codes.NotFound},
	} {
		t.Run(name, func(t *testing.T) {
			z, err := read(t.Context(), c, zstdName(tc.d), tc.off, tc.limit)
			if status.Code(err) != tc.want {
				t.Fatal(err)
			}
			if err != nil {
				return
			}
			if len(z) == 0 {
				t.Fatal("no zstd frame")
			}
			if got := decompress(t, z); !bytes.Equal(got, tc.content) {
				t.Fatalf("decompressed %d bytes, want %d", len(got), len(tc.content))
			}
		})
	}
	if got := h.stats.read.Load(); got != 2*big.Size-readChunk-7 {
		t.Fatalf("bytes read = %d", got)
	}
}

func TestZstdBatch(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	data := bytes.Repeat([]byte("batch "), 10_000)
	d := digest.Of(data)
	resp, err := c.cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: pd(d), Data: compress(t, data), Compressor: repb.Compressor_ZSTD},
		{Digest: pd(digest.Empty), Compressor: repb.Compressor_ZSTD},
		{Digest: pd(d), Data: data, Compressor: repb.Compressor_DEFLATE},
	}})
	if err != nil || resp.Responses[0].Status.GetCode() != 0 || resp.Responses[1].Status.GetCode() != 0 ||
		resp.Responses[2].Status.GetCode() != int32(codes.InvalidArgument) {
		t.Fatalf("batch update = %v, %v", resp, err)
	}
	if stored, err := os.ReadFile(h.path("cas", d)); err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("stored %d bytes, %v", len(stored), err)
	}

	br, err := c.cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{
		Digests:               []*repb.Digest{pd(d), pd(digest.Empty)},
		AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_DEFLATE, repb.Compressor_ZSTD},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]byte{data, nil} {
		r := br.Responses[i]
		if r.Status.GetCode() != 0 || r.Compressor != repb.Compressor_ZSTD || !bytes.Equal(decompress(t, r.Data), want) {
			t.Fatalf("compressed batch read %d = %v", i, r)
		}
	}
	br, err = c.cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{pd(d)}})
	if err != nil || br.Responses[0].Compressor != repb.Compressor_IDENTITY || !bytes.Equal(br.Responses[0].Data, data) {
		t.Fatalf("plain batch read = %v, %v", br, err)
	}
	if got := h.stats.wrote.Load(); got != d.Size {
		t.Fatalf("bytes written = %d, want %d", got, d.Size)
	}
}

func TestZstdRejects(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	data := bytes.Repeat([]byte("0123456789"), 50_000)
	d := digest.Of(data)
	z := compress(t, data)
	zeros := make([]byte, 16<<20)
	cases := map[string]struct {
		d    digest.Digest
		data []byte
	}{
		"a size too big":    {d: digest.Digest{Hash: d.Hash, Size: d.Size + 1}, data: z},
		"a size too small":  {d: digest.Digest{Hash: d.Hash, Size: d.Size - 1}, data: z},
		"another hash":      {d: digest.Digest{Hash: digest.Of([]byte("other")).Hash, Size: d.Size}, data: z},
		"corrupt data":      {d: d, data: randomBytes(1000)},
		"a truncated frame": {d: d, data: z[:len(z)/2]},
		"trailing garbage":  {d: d, data: slices.Concat(z, []byte{1, 2, 3, 4, 5})},
		"a zip bomb":        {d: digest.Of(zeros[:1024]), data: compress(t, zeros)},
		"a huge window":     {d: d, data: compress(t, data, zstd.WithWindowSize(2*maxZstdWindow))},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := write(ctx, c, zstdUploadName(tc.d), tc.data, 16<<10); status.Code(err) != codes.InvalidArgument {
				t.Errorf("bytestream = %v", err)
			}
			resp, err := c.cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
				{Digest: pd(tc.d), Data: tc.data, Compressor: repb.Compressor_ZSTD},
			}})
			if err != nil || resp.Responses[0].Status.GetCode() != int32(codes.InvalidArgument) {
				t.Errorf("batch = %v, %v", resp, err)
			}
		})
	}
	if entries, err := os.ReadDir(filepath.Join(h.root, "tmp")); err != nil || len(entries) != 0 {
		t.Fatalf("rejected uploads left %v, %v", entries, err)
	}
	var all []*repb.Digest
	for _, tc := range cases {
		all = append(all, pd(tc.d))
	}
	missing, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: all})
	if err != nil || len(missing.MissingBlobDigests) != len(all) {
		t.Fatalf("a rejected blob was stored: %v, %v", missing, err)
	}
	if h.stats.wrote.Load() != 0 || h.store.Failed() {
		t.Fatalf("rejected uploads counted %d bytes, or turned the cache off", h.stats.wrote.Load())
	}
}
