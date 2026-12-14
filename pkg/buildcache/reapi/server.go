package reapi

import (
	"context"
	"errors"
	"fmt"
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
	maxBatchTotalSize = 4 << 20
	maxMessage        = store.MaxActionSize
	// A batch read answers in one message, which also carries a digest and a status per blob.
	maxBatchRead         = maxMessage - 1<<20
	batchReadParallelism = 16
	readChunk            = 1 << 20
	maxTreePage          = 1000
	maxTreePageBytes     = 1 << 20
	maxDirectories       = 1 << 16
	// The directories an action result names are read into memory to check it, and an earlier job chose how big the
	// disk says they are. This is for all of one result's outputs together, or for one GetTree.
	maxTreeBytes = 16 << 20
	// How many blobs are looked up between two looks at the call's context.
	presentBatch = 1024
	// The zstd format recommends windows of at most 8 MiB; Bazel's are 2 MiB.
	maxZstdWindow    = 8 << 20
	keepaliveMinTime = 10 * time.Second

	// Bazel does not retry FAILED_PRECONDITION and warns once per message; reads answer NOT_FOUND, the only read failure Bazel < 8.3 recovers from.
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

func (s *Server) GRPC(opts ...grpc.ServerOption) *grpc.Server {
	g := grpc.NewServer(append([]grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxMessage),
		grpc.MaxSendMsgSize(maxMessage),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: keepaliveMinTime, PermitWithoutStream: true}),
	}, opts...)...)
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

// An error that is not the client's turns the cache off for the rest of the job, as a failed disk does.
func toStatus(st *store.Store, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, store.ErrDigestMismatch), errors.Is(err, store.ErrTooLarge), errors.Is(err, digest.ErrInvalid), errors.Is(err, errBadZstd):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, syscall.ENOSPC):
		return status.Error(unusable, "the cache disk is full")
	case !errors.Is(err, store.ErrDiskFailed):
		_ = st.Fail(fmt.Errorf("%w: %w", store.ErrDiskFailed, err))
	}

	return status.Error(unusable, store.ErrDiskFailed.Error())
}

func evicted(err error) error {
	if status.Code(err) == unusable {
		return status.Error(codes.NotFound, status.Convert(err).Message())
	}

	return err
}

func fromProto(d *repb.Digest) (digest.Digest, error) {
	if d == nil {
		return digest.Digest{}, fmt.Errorf("%w: missing", digest.ErrInvalid)
	}

	return digest.Parse(d.Hash, d.SizeBytes)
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
