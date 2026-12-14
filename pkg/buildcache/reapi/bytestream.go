package reapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/klauspost/compress/zstd"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

type byteStream struct {
	s *Server
}

func (b *byteStream) Read(req *bspb.ReadRequest, srv bspb.ByteStream_ReadServer) error {
	return evicted(b.read(req, srv))
}

func (b *byteStream) read(req *bspb.ReadRequest, srv bspb.ByteStream_ReadServer) error {
	d, c, err := parseRead(req)
	if err != nil {
		return err
	}
	st, err := b.s.store(srv.Context())
	if err != nil {
		return err
	}
	f, err := st.Open(d)
	if err != nil {
		return toStatus(st, err)
	}
	defer f.Close()
	n := d.Size - req.ReadOffset
	if req.ReadLimit > 0 {
		n = min(n, req.ReadLimit)
	}
	src := io.Reader(io.NewSectionReader(f, req.ReadOffset, n))
	var check hash.Hash
	if n == d.Size {
		check = sha256.New()
		src = io.TeeReader(src, check)
	}
	// The last message waits for the hash check, since Bazel ignores an error once it has every byte.
	for left := n; ; {
		buf := make([]byte, min(readChunk, left))
		if _, err := io.ReadFull(src, buf); err != nil {
			return readFailed(st, d, err)
		}
		if left -= int64(len(buf)); left == 0 && check != nil && !bytes.Equal(check.Sum(nil), d.Hash[:]) {
			return corrupt(st, d)
		}
		data := buf
		if c == repb.Compressor_ZSTD {
			data = encoder.EncodeAll(buf, nil)
		}
		if err := srv.Send(&bspb.ReadResponse{Data: data}); err != nil {
			return err
		}
		b.s.stats.Read(int64(len(buf)))
		if left == 0 {
			return nil
		}
	}
}

func parseRead(req *bspb.ReadRequest) (digest.Digest, repb.Compressor_Value, error) {
	d, c, err := parseResource(req.ResourceName, false)
	switch {
	case err != nil:
		return d, c, err
	case req.ReadOffset < 0 || req.ReadOffset > d.Size:
		return d, c, status.Errorf(codes.OutOfRange, "read_offset %d is outside %s", req.ReadOffset, d)
	case req.ReadLimit < 0:
		return d, c, status.Error(codes.InvalidArgument, "negative read_limit")
	case req.ReadLimit != 0 && c != repb.Compressor_IDENTITY:
		return d, c, status.Error(codes.InvalidArgument, "read_limit must be 0 for compressed blobs")
	}

	return d, c, nil
}

func readFailed(st *store.Store, d digest.Digest, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return corrupt(st, d)
	}

	return toStatus(st, st.Fail(err))
}

func corrupt(st *store.Store, d digest.Digest) error {
	st.Remove(d)

	return status.Errorf(codes.NotFound, "%s read back corrupt", d)
}

// Uploads don't resume: a broken one starts again at 0, as QueryWriteStatus tells the client.
func (b *byteStream) Write(srv bspb.ByteStream_WriteServer) error {
	req, err := srv.Recv()
	if err != nil {
		return recvError(err)
	}
	d, c, err := parseResource(req.ResourceName, true)
	if err != nil {
		return err
	}
	if d.Size > store.MaxBlobSize {
		return status.Errorf(codes.InvalidArgument, "%s is bigger than the %d-byte limit", d, int64(store.MaxBlobSize))
	}
	st, err := b.s.store(srv.Context())
	if err != nil {
		return err
	}
	has, err := st.Has(d)
	if err != nil {
		return toStatus(st, err)
	}
	if has {
		return srv.SendAndClose(&bspb.WriteResponse{CommittedSize: committed(d, c)})
	}
	u := &upload{srv: srv, name: req.ResourceName}
	if err := u.next(req); err != nil {
		return err
	}
	if err := receive(st, d, c, u); err != nil {
		return toStatus(st, err)
	}
	b.s.stats.Wrote(d.Size)

	return srv.SendAndClose(&bspb.WriteResponse{CommittedSize: u.offset})
}

// REAPI has a compressed write that finds its blob already stored answer -1.
func committed(d digest.Digest, c repb.Compressor_Value) int64 {
	if c != repb.Compressor_IDENTITY {
		return -1
	}

	return d.Size
}

// The store takes no more than d.Size bytes, which bounds what a decompressed upload can fill.
func receive(st *store.Store, d digest.Digest, c repb.Compressor_Value, src io.Reader) error {
	w, err := st.NewWriter(d)
	if err != nil {
		return err
	}
	defer w.Abort()
	if c == repb.Compressor_ZSTD {
		dec, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
		if err != nil {
			return err
		}
		defer dec.Close()
		src = zstdReader{dec}
	}
	if _, err := io.Copy(w, src); err != nil {
		return err
	}

	return w.Commit()
}

type upload struct {
	srv    bspb.ByteStream_WriteServer
	name   string
	offset int64
	data   []byte
	done   bool
}

func (u *upload) Read(p []byte) (int, error) {
	for len(u.data) == 0 {
		if u.done {
			return 0, io.EOF
		}
		req, err := u.srv.Recv()
		if err != nil {
			return 0, recvError(err)
		}
		if err := u.next(req); err != nil {
			return 0, err
		}
	}
	n := copy(p, u.data)
	u.data = u.data[n:]

	return n, nil
}

func (u *upload) next(req *bspb.WriteRequest) error {
	switch {
	case req.ResourceName != "" && req.ResourceName != u.name:
		return status.Errorf(codes.InvalidArgument, "resource_name %q, want %q", req.ResourceName, u.name)
	case req.WriteOffset != u.offset:
		return status.Errorf(codes.InvalidArgument, "write_offset %d, want %d", req.WriteOffset, u.offset)
	}
	u.data, u.done = req.Data, req.FinishWrite
	u.offset += int64(len(req.Data))

	return nil
}

func recvError(err error) error {
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the stream ended without finish_write")
	}

	return err
}

func (b *byteStream) QueryWriteStatus(ctx context.Context, req *bspb.QueryWriteStatusRequest) (*bspb.QueryWriteStatusResponse, error) {
	d, c, err := parseResource(req.ResourceName, true)
	if err != nil {
		return nil, err
	}
	st, err := b.s.store(ctx)
	if err != nil {
		return nil, err
	}
	has, err := st.Has(d)
	if err != nil {
		return nil, toStatus(st, err)
	}
	if has {
		return &bspb.QueryWriteStatusResponse{CommittedSize: committed(d, c), Complete: true}, nil
	}

	return &bspb.QueryWriteStatusResponse{}, nil
}
