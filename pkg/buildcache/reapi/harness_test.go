package reapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	readMethod  = "/google.bytestream.ByteStream/Read"
	writeMethod = "/google.bytestream.ByteStream/Write"
)

type disk struct {
	st  *store.Store
	err error
}

func (d disk) Store(context.Context) (*store.Store, error) { return d.st, d.err }

type recorder struct {
	hits, misses, read, wrote atomic.Int64
}

func (r *recorder) Hit()          { r.hits.Add(1) }
func (r *recorder) Miss()         { r.misses.Add(1) }
func (r *recorder) Read(n int64)  { r.read.Add(n) }
func (r *recorder) Wrote(n int64) { r.wrote.Add(n) }

type harness struct {
	t     *testing.T
	root  string
	store *store.Store
	stats *recorder
	addr  string
}

type client struct {
	cas  repb.ContentAddressableStorageClient
	ac   repb.ActionCacheClient
	caps repb.CapabilitiesClient
	bs   bspb.ByteStreamClient
}

func serve(t *testing.T, d Disk, opts ...grpc.ServerOption) (*recorder, string) {
	t.Helper()
	stats := &recorder{}
	g := New(d, stats).GRPC(opts...)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)

	return stats, ln.Addr().String()
}

func newHarness(t *testing.T, opts ...grpc.ServerOption) *harness {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	stats, addr := serve(t, disk{st: st}, opts...)

	return &harness{t: t, root: root, store: st, stats: stats, addr: addr}
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return &client{
		cas: repb.NewContentAddressableStorageClient(conn), ac: repb.NewActionCacheClient(conn),
		caps: repb.NewCapabilitiesClient(conn), bs: bspb.NewByteStreamClient(conn),
	}
}

func (h *harness) client() *client { return dial(h.t, h.addr) }

// The returned channel gets a value each time a handler of method returns, if it has room.
func returned(method string) (grpc.ServerOption, <-chan struct{}) {
	done := make(chan struct{}, 1)
	opt := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, ss)
		if info.FullMethod == method {
			select {
			case done <- struct{}{}:
			default:
			}
		}
		return err
	})

	return opt, done
}

func pd(d digest.Digest) *repb.Digest { return toProto(d) }

func (c *client) upload(t *testing.T, blobs ...[]byte) []digest.Digest {
	t.Helper()
	req := &repb.BatchUpdateBlobsRequest{}
	ds := make([]digest.Digest, 0, len(blobs))
	for _, b := range blobs {
		d := digest.Of(b)
		ds = append(ds, d)
		req.Requests = append(req.Requests, &repb.BatchUpdateBlobsRequest_Request{Digest: pd(d), Data: b})
	}
	resp, err := c.cas.BatchUpdateBlobs(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resp.Responses {
		if r.Status.GetCode() != 0 {
			t.Fatalf("upload %s: %v", r.Digest.GetHash(), r.Status)
		}
	}

	return ds
}

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)

	return b
}

// Bazel streams zstd with the default level, so its frames name no size and a 2 MiB window.
func compress(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, append([]zstd.EOption{zstd.WithWindowSize(2 << 20)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func decompress(t *testing.T, data []byte) []byte {
	t.Helper()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	out, err := dec.DecodeAll(data, nil)
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func write(ctx context.Context, c *client, name string, data []byte, piece int) (*bspb.WriteResponse, error) {
	stream, err := c.bs.Write(ctx)
	if err != nil {
		return nil, err
	}
	for off := 0; ; off += piece {
		end := min(off+piece, len(data))
		req := &bspb.WriteRequest{WriteOffset: int64(off), Data: data[off:end], FinishWrite: end == len(data)}
		if off == 0 {
			req.ResourceName = name
		}
		if err := stream.Send(req); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if end == len(data) {
			break
		}
	}

	return stream.CloseAndRecv()
}

func read(ctx context.Context, c *client, name string, off, limit int64) ([]byte, error) {
	stream, err := c.bs.Read(ctx, &bspb.ReadRequest{ResourceName: name, ReadOffset: off, ReadLimit: limit})
	if err != nil {
		return nil, err
	}
	var out []byte
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, resp.Data...)
	}
}

func blobName(d digest.Digest) string { return "my-instance/blobs/" + d.String() }

func uploadName(d digest.Digest) string {
	return "my-instance/uploads/" + rand.Text() + "/blobs/" + d.String()
}

func zstdName(d digest.Digest) string { return "my-instance/compressed-blobs/zstd/" + d.String() }

func zstdUploadName(d digest.Digest) string {
	return "my-instance/uploads/" + rand.Text() + "/compressed-blobs/zstd/" + d.String()
}
