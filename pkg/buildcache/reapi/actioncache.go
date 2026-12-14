package reapi

import (
	"context"
	"errors"
	"fmt"
	"slices"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/bazelbuild/remote-apis/build/bazel/semver"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

var errIncomplete = errors.New("the result names blobs the CAS does not have")

type capabilities struct {
	repb.UnimplementedCapabilitiesServer
}

func (capabilities) GetCapabilities(context.Context, *repb.GetCapabilitiesRequest) (*repb.ServerCapabilities, error) {
	return &repb.ServerCapabilities{
		CacheCapabilities: &repb.CacheCapabilities{
			DigestFunctions:                 []repb.DigestFunction_Value{repb.DigestFunction_SHA256},
			ActionCacheUpdateCapabilities:   &repb.ActionCacheUpdateCapabilities{UpdateEnabled: true},
			MaxBatchTotalSizeBytes:          maxBatchTotalSize,
			SymlinkAbsolutePathStrategy:     repb.SymlinkAbsolutePathStrategy_ALLOWED,
			SupportedCompressors:            []repb.Compressor_Value{repb.Compressor_ZSTD},
			SupportedBatchUpdateCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD},
			MaxCasBlobSizeBytes:             store.MaxBlobSize,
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
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	st, err := a.s.store(ctx)
	if err != nil {
		return nil, err
	}
	ar, size, err := completeResult(ctx, st, d)
	switch {
	case err == nil:
	case incomplete(err), errors.Is(err, digest.ErrInvalid):
		a.s.stats.Miss()
		return nil, status.Error(codes.NotFound, err.Error())
	default:
		return nil, toStatus(st, err)
	}
	a.s.stats.Hit()
	a.s.stats.Read(size)

	return ar, nil
}

func incomplete(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, errIncomplete) || errors.Is(err, errUnreadable) || errors.Is(err, errTooBig)
}

func completeResult(ctx context.Context, st *store.Store, action digest.Digest) (*repb.ActionResult, int64, error) {
	b, err := st.GetAction(action)
	if err != nil {
		return nil, 0, fmt.Errorf("the result of %s: %w", action, err)
	}
	ar := &repb.ActionResult{}
	if err := proto.Unmarshal(b, ar); err != nil {
		return nil, 0, fmt.Errorf("the result of %s: %w ActionResult: %w", action, errUnreadable, err)
	}
	refs, err := references(ctx, st, ar)
	if err != nil {
		return nil, 0, err
	}
	if err := present(ctx, st, refs, false); err != nil {
		return nil, 0, err
	}
	st.Touch(refs...)
	st.TouchAction(action)

	return ar, int64(len(b)), nil
}

func (a *actionCache) UpdateActionResult(ctx context.Context, req *repb.UpdateActionResultRequest) (*repb.ActionResult, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	d, err := fromProto(req.ActionDigest)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.ActionResult == nil {
		return nil, status.Error(codes.InvalidArgument, "missing action result")
	}
	st, err := a.s.store(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := references(ctx, st, req.ActionResult)
	if err == nil {
		err = present(ctx, st, refs, true)
	}
	switch {
	case err == nil:
	case errors.Is(err, digest.ErrInvalid):
		return nil, status.Error(codes.InvalidArgument, err.Error())
	case incomplete(err):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	default:
		return nil, toStatus(st, err)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(req.ActionResult)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := st.PutAction(d, b); err != nil {
		return nil, toStatus(st, err)
	}
	a.s.stats.Wrote(int64(len(b)))

	return req.ActionResult, nil
}

func present(ctx context.Context, st *store.Store, ds []digest.Digest, touch bool) error {
	for batch := range slices.Chunk(ds, presentBatch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		missing, err := st.Missing(batch, touch)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: such as %s", errIncomplete, missing[0])
		}
	}

	return nil
}

func references(ctx context.Context, st *store.Store, ar *repb.ActionResult) ([]digest.Digest, error) {
	var refs []digest.Digest
	// One budget for all the output directories: a small result can name one big tree a thousand times.
	budget := int64(maxTreeBytes)
	add := func(pd *repb.Digest) error {
		if pd == nil {
			return nil
		}
		d, err := fromProto(pd)
		if err != nil {
			return err
		}
		refs = append(refs, d)
		return nil
	}
	for _, f := range ar.OutputFiles {
		if err := add(f.Digest); err != nil {
			return nil, err
		}
	}
	for _, pd := range []*repb.Digest{ar.StdoutDigest, ar.StderrDigest} {
		if err := add(pd); err != nil {
			return nil, err
		}
	}
	for _, dir := range ar.OutputDirectories {
		if err := add(dir.TreeDigest); err != nil {
			return nil, err
		}
		dirs, walked, err := outputDirectories(ctx, st, dir, &budget)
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

func outputDirectories(ctx context.Context, st *store.Store, dir *repb.OutputDirectory, budget *int64) ([]*repb.Directory, []digest.Digest, error) {
	var dirs []*repb.Directory
	if dir.TreeDigest != nil {
		td, err := fromProto(dir.TreeDigest)
		if err != nil {
			return nil, nil, err
		}
		if *budget -= td.Size; *budget < 0 {
			return nil, nil, fmt.Errorf("%s: %w", td, errTooBig)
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
	root, err := fromProto(dir.RootDirectoryDigest)
	if err != nil {
		return nil, nil, err
	}
	walked, visited, err := walk(ctx, st, root, budget)
	if err != nil {
		return nil, nil, err
	}

	return append(dirs, walked...), visited, nil
}

func walk(ctx context.Context, st *store.Store, root digest.Digest, budget *int64) ([]*repb.Directory, []digest.Digest, error) {
	var dirs []*repb.Directory
	var visited []digest.Digest
	for n, err := range directories(ctx, st, root, budget) {
		if err != nil {
			return nil, nil, err
		}
		dirs, visited = append(dirs, n.dir), append(visited, n.d)
	}

	return dirs, visited, nil
}
