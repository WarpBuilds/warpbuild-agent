package reapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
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

func serve(t *testing.T, d Disk) (*recorder, string) {
	t.Helper()
	stats := &recorder{}
	g := New(d, stats).GRPC()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)

	return stats, ln.Addr().String()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	stats, addr := serve(t, disk{st: st})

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
	resp, err := c.cas.BatchUpdateBlobs(context.Background(), req)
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

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return b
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
			return nil, err
		}
		out = append(out, resp.Data...)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func blobName(d digest.Digest) string {
	return "my-instance/blobs/" + d.HashString() + "/" + itoa(d.Size)
}

func uploadName(d digest.Digest) string {
	return "my-instance/uploads/" + newUUID() + "/blobs/" + d.HashString() + "/" + itoa(d.Size)
}
