package reapi

import (
	"context"
	"errors"
	"syscall"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	MaxBatchTotalSize = 4 << 20
	maxMessage        = 16 << 20
	readChunk         = 1 << 20

	// Bazel retries UNAVAILABLE and RESOURCE_EXHAUSTED, not FAILED_PRECONDITION, and prints each warning once.
	unusable = codes.FailedPrecondition
)

type Disk interface {
	Store(ctx context.Context) (*store.Store, error)
}

type Recorder interface {
	Hit()
	Miss()
	Read(n int64)
	Wrote(n int64)
}

type Server struct {
	disk  Disk
	stats Recorder
}

func New(disk Disk, stats Recorder) *Server { return &Server{disk: disk, stats: stats} }

func (s *Server) GRPC() *grpc.Server {
	g := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxMessage),
		grpc.MaxSendMsgSize(maxMessage),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	repb.RegisterCapabilitiesServer(g, capabilities{})
	repb.RegisterActionCacheServer(g, &actionCache{s: s})
	repb.RegisterContentAddressableStorageServer(g, &cas{s: s})
	bspb.RegisterByteStreamServer(g, &byteStream{s: s})

	return g
}

func (s *Server) store(ctx context.Context) (*store.Store, error) {
	st, err := s.disk.Store(ctx)
	switch {
	case err == nil && st.Failed():
		return nil, status.Error(unusable, store.ErrDiskFailed.Error())
	case err == nil:
		return st, nil
	case ctx.Err() != nil:
		return nil, status.FromContextError(ctx.Err()).Err()
	}

	return nil, status.Error(unusable, err.Error())
}

func toStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, store.ErrDiskFailed):
		return status.Error(unusable, store.ErrDiskFailed.Error())
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, store.ErrDigestMismatch), errors.Is(err, store.ErrTooLarge), errors.Is(err, digest.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, syscall.ENOSPC):
		return status.Error(unusable, "the cache disk is full")
	}

	return status.Error(codes.Internal, err.Error())
}

func fromProto(d *repb.Digest) (digest.Digest, error) {
	if d == nil {
		return digest.Digest{}, status.Error(codes.InvalidArgument, "missing digest")
	}
	dg, err := digest.Parse(d.Hash, d.SizeBytes)
	if err != nil {
		return dg, status.Error(codes.InvalidArgument, err.Error())
	}

	return dg, nil
}

func toProto(d digest.Digest) *repb.Digest {
	return &repb.Digest{Hash: d.HashString(), SizeBytes: d.Size}
}

func checkFunction(f repb.DigestFunction_Value) error {
	if f != repb.DigestFunction_UNKNOWN && f != repb.DigestFunction_SHA256 {
		return status.Errorf(codes.InvalidArgument, "only SHA256 digests are served, not %s", f)
	}

	return nil
}
