package reapi

import (
	"context"
	"errors"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/bazelbuild/remote-apis/build/bazel/semver"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const maxDirectories = 1 << 16

type capabilities struct {
	repb.UnimplementedCapabilitiesServer
}

func (capabilities) GetCapabilities(context.Context, *repb.GetCapabilitiesRequest) (*repb.ServerCapabilities, error) {
	return &repb.ServerCapabilities{
		CacheCapabilities: &repb.CacheCapabilities{
			DigestFunctions:               []repb.DigestFunction_Value{repb.DigestFunction_SHA256},
			ActionCacheUpdateCapabilities: &repb.ActionCacheUpdateCapabilities{UpdateEnabled: true},
			MaxBatchTotalSizeBytes:        MaxBatchTotalSize,
			SymlinkAbsolutePathStrategy:   repb.SymlinkAbsolutePathStrategy_ALLOWED,
			MaxCasBlobSizeBytes:           store.MaxBlobSize,
		},
		LowApiVersion:  &semver.SemVer{Major: 2},
		HighApiVersion: &semver.SemVer{Major: 2, Minor: 3},
	}, nil
}

type actionCache struct {
	repb.UnimplementedActionCacheServer
	s *Server
}

func (a *actionCache) GetActionResult(ctx context.Context, req *repb.GetActionResultRequest) (*repb.ActionResult, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	d, err := fromProto(req.ActionDigest)
	if err != nil {
		return nil, err
	}
	st, err := a.s.store(ctx)
	if err != nil {
		return nil, err
	}
	ar, size, err := a.s.completeResult(ctx, st, d)
	if status.Code(err) == codes.NotFound {
		a.s.stats.Miss()
	}
	if err != nil {
		return nil, err
	}
	a.s.stats.Hit()
	a.s.stats.Read(size)

	return ar, nil
}

func (s *Server) completeResult(ctx context.Context, st *store.Store, action digest.Digest) (*repb.ActionResult, int64, error) {
	b, err := st.GetAction(action)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, status.Error(codes.NotFound, "no result for this action")
	}
	if err != nil {
		return nil, 0, toStatus(err)
	}
	ar := &repb.ActionResult{}
	if err := proto.Unmarshal(b, ar); err != nil {
		return nil, 0, status.Error(codes.NotFound, "the stored result is not readable")
	}
	refs, err := s.references(ctx, st, ar)
	if err != nil {
		return nil, 0, err
	}
	missing, err := st.Missing(refs, false)
	if err != nil {
		return nil, 0, toStatus(err)
	}
	if len(missing) > 0 {
		return nil, 0, status.Errorf(codes.NotFound, "%d blobs of the result are gone, such as %s", len(missing), missing[0])
	}
	st.Touch(store.CAS, refs...)
	st.Touch(store.AC, action)

	return ar, int64(len(b)), nil
}

func (a *actionCache) UpdateActionResult(ctx context.Context, req *repb.UpdateActionResultRequest) (*repb.ActionResult, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	d, err := fromProto(req.ActionDigest)
	if err != nil {
		return nil, err
	}
	if req.ActionResult == nil {
		return nil, status.Error(codes.InvalidArgument, "missing action result")
	}
	st, err := a.s.store(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := a.s.references(ctx, st, req.ActionResult)
	if status.Code(err) == codes.NotFound {
		return nil, status.Error(codes.FailedPrecondition, status.Convert(err).Message())
	}
	if err != nil {
		return nil, err
	}
	missing, err := st.Missing(refs, true)
	if err != nil {
		return nil, toStatus(err)
	}
	if len(missing) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "%d blobs the result names are not in the CAS, such as %s", len(missing), missing[0])
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(req.ActionResult)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := st.PutAction(d, b); err != nil {
		return nil, toStatus(err)
	}
	a.s.stats.Wrote(int64(len(b)))

	return req.ActionResult, nil
}

func readProto(st *store.Store, d digest.Digest, msg proto.Message) error {
	b, err := st.Get(d)
	if errors.Is(err, store.ErrNotFound) {
		return status.Errorf(codes.NotFound, "%s is gone", d)
	}
	if err != nil {
		return toStatus(err)
	}
	if err := proto.Unmarshal(b, msg); err != nil {
		return status.Errorf(codes.NotFound, "%s is not a readable %s", d, msg.ProtoReflect().Descriptor().Name())
	}

	return nil
}

func (s *Server) references(ctx context.Context, st *store.Store, ar *repb.ActionResult) ([]digest.Digest, error) {
	var refs []digest.Digest
	add := func(pd *repb.Digest) error {
		if pd == nil {
			return nil
		}
		d, err := fromProto(pd)
		if err != nil {
			return status.Errorf(codes.NotFound, "the result names a bad digest: %v", err)
		}
		refs = append(refs, d)
		return nil
	}
	for _, f := range ar.OutputFiles {
		if err := add(f.Digest); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(add(ar.StdoutDigest), add(ar.StderrDigest)); err != nil {
		return nil, err
	}
	for _, dir := range ar.OutputDirectories {
		if err := add(dir.TreeDigest); err != nil {
			return nil, err
		}
		dirs, walked, err := s.outputDirectories(ctx, st, dir)
		if err != nil {
			return nil, err
		}
		refs = append(refs, walked...)
		for _, d := range dirs {
			for _, f := range d.Files {
				if err := add(f.Digest); err != nil {
					return nil, err
				}
			}
		}
	}

	return refs, nil
}

func (s *Server) outputDirectories(ctx context.Context, st *store.Store, dir *repb.OutputDirectory) ([]*repb.Directory, []digest.Digest, error) {
	var dirs []*repb.Directory
	if dir.TreeDigest != nil {
		td, err := fromProto(dir.TreeDigest)
		if err != nil {
			return nil, nil, status.Errorf(codes.NotFound, "bad tree digest: %v", err)
		}
		tree := &repb.Tree{}
		if err := readProto(st, td, tree); err != nil {
			return nil, nil, err
		}
		if tree.Root != nil {
			dirs = append(dirs, tree.Root)
		}
		dirs = append(dirs, tree.Children...)
	}
	if dir.RootDirectoryDigest == nil {
		return dirs, nil, nil
	}
	walked, visited, err := walk(ctx, st, dir.RootDirectoryDigest)
	if err != nil {
		return nil, nil, err
	}

	return append(dirs, walked...), visited, nil
}

func walk(ctx context.Context, st *store.Store, root *repb.Digest) ([]*repb.Directory, []digest.Digest, error) {
	queue := []*repb.Digest{root}
	seen := map[digest.Digest]bool{}
	var dirs []*repb.Directory
	var visited []digest.Digest
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		d, err := fromProto(queue[0])
		queue = queue[1:]
		if err != nil {
			return nil, nil, status.Errorf(codes.NotFound, "bad directory digest: %v", err)
		}
		if seen[d] {
			continue
		}
		if seen[d] = true; len(seen) > maxDirectories {
			return nil, nil, status.Error(codes.NotFound, "output directory is too deep to check")
		}
		dir := &repb.Directory{}
		if err := readProto(st, d, dir); err != nil {
			return nil, nil, err
		}
		dirs, visited = append(dirs, dir), append(visited, d)
		for _, sub := range dir.Directories {
			queue = append(queue, sub.Digest)
		}
	}

	return dirs, visited, nil
}
