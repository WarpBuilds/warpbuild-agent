package reapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"

	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

type byteStream struct {
	s *Server
}

func (b *byteStream) Read(req *bspb.ReadRequest, srv bspb.ByteStream_ReadServer) error {
	r, err := parseRead(req)
	if err != nil {
		return err
	}
	ctx := srv.Context()
	st, err := b.s.store(ctx)
	if err != nil {
		return err
	}
	f, err := st.Open(r.d)
	if err != nil {
		return toStatus(err)
	}
	defer f.Close()
	if _, err := f.Seek(req.ReadOffset, io.SeekStart); err != nil {
		return toStatus(st.Fail(err))
	}
	src := io.Reader(f)
	if req.ReadLimit > 0 {
		src = io.LimitReader(f, req.ReadLimit)
	}
	var check hash.Hash
	if req.ReadOffset == 0 && req.ReadLimit == 0 {
		check = sha256.New()
		src = io.TeeReader(src, check)
	}
	n, err := send(srv, src)
	b.s.stats.Read(n)
	if err != nil {
		return toStatus(st.Fail(err))
	}
	if check != nil && !bytes.Equal(check.Sum(nil), r.d.Hash[:]) {
		st.Remove(r.d)
		return status.Errorf(codes.DataLoss, "%s read back corrupt", r.d)
	}

	return nil
}

func parseRead(req *bspb.ReadRequest) (resource, error) {
	r, err := parseResource(req.ResourceName, false)
	switch {
	case err != nil:
		return r, err
	case req.ReadOffset < 0 || req.ReadOffset > r.d.Size:
		return r, status.Errorf(codes.OutOfRange, "read_offset %d is outside %s", req.ReadOffset, r.d)
	case req.ReadLimit < 0:
		return r, status.Error(codes.InvalidArgument, "negative read_limit")
	}

	return r, nil
}

func send(srv bspb.ByteStream_ReadServer, src io.Reader) (int64, error) {
	var n int64
	for {
		buf := make([]byte, readChunk)
		k, err := io.ReadFull(src, buf)
		if k > 0 {
			if serr := srv.Send(&bspb.ReadResponse{Data: buf[:k]}); serr != nil {
				return n, serr
			}
			n += int64(k)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// Uploads don't resume: a broken one starts again at 0, as QueryWriteStatus tells the client.
func (b *byteStream) Write(srv bspb.ByteStream_WriteServer) error {
	ctx := srv.Context()
	req, err := srv.Recv()
	if err != nil {
		return toStatus(recvError(err))
	}
	r, err := parseResource(req.ResourceName, true)
	if err != nil {
		return err
	}
	if r.d.Size > store.MaxBlobSize {
		return status.Errorf(codes.InvalidArgument, "%s is bigger than the %d-byte limit", r.d, int64(store.MaxBlobSize))
	}
	st, err := b.s.store(ctx)
	if err != nil {
		return err
	}
	has, err := st.Has(r.d)
	if err != nil {
		return toStatus(err)
	}
	if has {
		return srv.SendAndClose(&bspb.WriteResponse{CommittedSize: r.d.Size})
	}
	if req.WriteOffset != 0 {
		return status.Errorf(codes.InvalidArgument, "write_offset %d for an upload that has not started", req.WriteOffset)
	}
	w, err := st.NewWriter(r.d)
	if err != nil {
		return toStatus(err)
	}
	defer w.Abort()
	end, err := pump(srv, req, w)
	if err != nil {
		return toStatus(err)
	}
	if err := w.Commit(); err != nil {
		return toStatus(err)
	}
	b.s.stats.Wrote(r.d.Size)

	return srv.SendAndClose(&bspb.WriteResponse{CommittedSize: end})
}

type upstream interface {
	Recv() (*bspb.WriteRequest, error)
}

func pump(srv upstream, req *bspb.WriteRequest, w io.Writer) (int64, error) {
	offset := req.WriteOffset
	for {
		if req.WriteOffset != offset {
			return offset, status.Errorf(codes.InvalidArgument, "write_offset %d, want %d", req.WriteOffset, offset)
		}
		if _, err := w.Write(req.Data); err != nil {
			return offset, err
		}
		offset += int64(len(req.Data))
		if req.FinishWrite {
			return offset, nil
		}
		var err error
		if req, err = srv.Recv(); err != nil {
			return offset, recvError(err)
		}
	}
}

func recvError(err error) error {
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the stream ended without finish_write")
	}

	return err
}

func (b *byteStream) QueryWriteStatus(ctx context.Context, req *bspb.QueryWriteStatusRequest) (*bspb.QueryWriteStatusResponse, error) {
	r, err := parseResource(req.ResourceName, true)
	if err != nil {
		return nil, err
	}
	st, err := b.s.store(ctx)
	if err != nil {
		return nil, err
	}
	has, err := st.Has(r.d)
	if err != nil {
		return nil, toStatus(err)
	}
	if has {
		return &bspb.QueryWriteStatusResponse{CommittedSize: r.d.Size, Complete: true}, nil
	}

	return &bspb.QueryWriteStatusResponse{}, nil
}
