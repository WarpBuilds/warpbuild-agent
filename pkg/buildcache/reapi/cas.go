package reapi

import (
	"context"
	"errors"
	"strconv"
	"sync"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	batchReadParallelism = 16
	maxTreePage          = 1000
)

var errNotDirectory = errors.New("not a Directory")

type cas struct {
	repb.UnimplementedContentAddressableStorageServer
	s *Server
}

func digests(pds []*repb.Digest) ([]digest.Digest, error) {
	ds := make([]digest.Digest, len(pds))
	for i, pd := range pds {
		d, err := fromProto(pd)
		if err != nil {
			return nil, err
		}
		ds[i] = d
	}

	return ds, nil
}

func (c *cas) FindMissingBlobs(ctx context.Context, req *repb.FindMissingBlobsRequest) (*repb.FindMissingBlobsResponse, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	ds, err := digests(req.BlobDigests)
	if err != nil {
		return nil, err
	}
	st, err := c.s.store(ctx)
	if err != nil {
		return nil, err
	}
	missing, err := st.Missing(ds, true)
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &repb.FindMissingBlobsResponse{MissingBlobDigests: make([]*repb.Digest, len(missing))}
	for i, d := range missing {
		resp.MissingBlobDigests[i] = toProto(d)
	}

	return resp, nil
}

func (c *cas) BatchUpdateBlobs(ctx context.Context, req *repb.BatchUpdateBlobsRequest) (*repb.BatchUpdateBlobsResponse, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	st, err := c.s.store(ctx)
	if err != nil {
		return nil, err
	}
	resp := &repb.BatchUpdateBlobsResponse{Responses: make([]*repb.BatchUpdateBlobsResponse_Response, len(req.Requests))}
	for i, r := range req.Requests {
		resp.Responses[i] = &repb.BatchUpdateBlobsResponse_Response{Digest: r.Digest, Status: status.Convert(c.put(st, r)).Proto()}
	}

	return resp, nil
}

func (c *cas) put(st *store.Store, r *repb.BatchUpdateBlobsRequest_Request) error {
	d, err := fromProto(r.Digest)
	if err != nil {
		return err
	}
	if r.Compressor != repb.Compressor_IDENTITY {
		return status.Errorf(codes.InvalidArgument, "compressor %s is not supported", r.Compressor)
	}
	stored, err := st.Put(d, r.Data)
	if err != nil {
		return toStatus(err)
	}
	if stored {
		c.s.stats.Wrote(d.Size)
	}

	return nil
}

func (c *cas) BatchReadBlobs(ctx context.Context, req *repb.BatchReadBlobsRequest) (*repb.BatchReadBlobsResponse, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	ds, err := digests(req.Digests)
	if err != nil {
		return nil, err
	}
	var total int64
	for _, d := range ds {
		total += d.Size
	}
	if total > maxMessage-readChunk {
		return nil, status.Errorf(codes.InvalidArgument, "the batch asks for %d bytes; read big blobs with ByteStream", total)
	}
	st, err := c.s.store(ctx)
	if err != nil {
		return nil, err
	}
	resp := &repb.BatchReadBlobsResponse{Responses: make([]*repb.BatchReadBlobsResponse_Response, len(ds))}
	sem := make(chan struct{}, batchReadParallelism)
	var wg sync.WaitGroup
	for i, d := range ds {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			resp.Responses[i] = c.readOne(st, d)
		})
	}
	wg.Wait()

	return resp, nil
}

func (c *cas) readOne(st *store.Store, d digest.Digest) *repb.BatchReadBlobsResponse_Response {
	r := &repb.BatchReadBlobsResponse_Response{Digest: toProto(d)}
	data, err := st.Get(d)
	if err != nil {
		r.Status = status.Convert(toStatus(err)).Proto()
		return r
	}
	c.s.stats.Read(int64(len(data)))
	r.Data, r.Status = data, status.New(codes.OK, "").Proto()

	return r
}

// A page token counts the directories sent before it, so a retried stream can skip them.
func (c *cas) GetTree(req *repb.GetTreeRequest, srv repb.ContentAddressableStorage_GetTreeServer) error {
	if err := checkFunction(req.DigestFunction); err != nil {
		return err
	}
	root, err := fromProto(req.RootDigest)
	if err != nil {
		return err
	}
	skip := 0
	if req.PageToken != "" {
		if skip, err = strconv.Atoi(req.PageToken); err != nil || skip < 0 {
			return status.Errorf(codes.InvalidArgument, "page token %q is not one this server sent", req.PageToken)
		}
	}
	limit := int(req.PageSize)
	if limit <= 0 || limit > maxTreePage {
		limit = maxTreePage
	}
	ctx := srv.Context()
	st, err := c.s.store(ctx)
	if err != nil {
		return err
	}

	queue, seen := []digest.Digest{root}, map[digest.Digest]bool{}
	page, size, offset := &repb.GetTreeResponse{}, 0, 0
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		d := queue[0]
		queue = queue[1:]
		if seen[d] {
			continue
		}
		seen[d] = true
		b, err := st.Get(d)
		dir := &repb.Directory{}
		if err == nil && proto.Unmarshal(b, dir) != nil {
			err = errNotDirectory
		}
		switch {
		case err == nil:
		case d != root:
			continue
		case errors.Is(err, store.ErrNotFound):
			return status.Errorf(codes.NotFound, "the root %s is not in the CAS", d)
		case errors.Is(err, errNotDirectory):
			return status.Errorf(codes.InvalidArgument, "the root %s is not a readable Directory", d)
		default:
			return toStatus(err)
		}
		for _, sub := range dir.Directories {
			if sd, err := fromProto(sub.Digest); err == nil {
				queue = append(queue, sd)
			}
		}
		if offset < skip {
			offset++
			continue
		}
		if len(page.Directories) >= limit || size >= readChunk {
			page.NextPageToken = strconv.Itoa(offset)
			if err := srv.Send(page); err != nil {
				return err
			}
			page, size = &repb.GetTreeResponse{}, 0
		}
		page.Directories = append(page.Directories, dir)
		size += len(b)
		offset++
	}

	return srv.Send(page)
}
