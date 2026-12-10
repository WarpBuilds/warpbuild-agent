package reapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

var (
	errUnreadable = errors.New("unreadable")
	errTooBig     = fmt.Errorf("more than %d directories, or more than %d bytes of them", maxDirectories, maxTreeBytes)
)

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
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	st, err := c.s.store(ctx)
	if err != nil {
		return nil, err
	}
	missing, err := st.Missing(ds, true)
	if err != nil {
		return nil, toStatus(st, err)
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
		return toStatus(st, err)
	}
	var stored bool
	switch r.Compressor {
	case repb.Compressor_IDENTITY:
		stored, err = st.Put(d, r.Data)
	case repb.Compressor_ZSTD:
		stored, err = putZstd(st, d, r.Data)
	default:
		return status.Errorf(codes.InvalidArgument, "compressor %s is not supported", r.Compressor)
	}
	if err != nil {
		return toStatus(st, err)
	}
	if stored {
		c.s.stats.Wrote(d.Size)
	}

	return nil
}

func putZstd(st *store.Store, d digest.Digest, data []byte) (bool, error) {
	if has, err := st.Has(d); has || err != nil {
		return false, err
	}
	if err := receive(st, d, repb.Compressor_ZSTD, bytes.NewReader(data)); err != nil {
		return false, err
	}

	return true, nil
}

func (c *cas) BatchReadBlobs(ctx context.Context, req *repb.BatchReadBlobsRequest) (*repb.BatchReadBlobsResponse, error) {
	if err := checkFunction(req.DigestFunction); err != nil {
		return nil, err
	}
	ds, err := digests(req.Digests)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var total int64
	for _, d := range ds {
		if d.Size > maxBatchRead-total {
			return nil, status.Errorf(codes.InvalidArgument, "the batch asks for more than %d bytes; read big blobs with ByteStream", maxBatchRead)
		}
		total += d.Size
	}
	st, err := c.s.store(ctx)
	if err != nil {
		return nil, err
	}
	compress := slices.Contains(req.AcceptableCompressors, repb.Compressor_ZSTD)
	resp := &repb.BatchReadBlobsResponse{Responses: make([]*repb.BatchReadBlobsResponse_Response, len(ds))}
	var g errgroup.Group
	g.SetLimit(batchReadParallelism)
	for i, d := range ds {
		g.Go(func() error {
			resp.Responses[i] = c.readOne(st, d, compress)
			return nil
		})
	}

	return resp, g.Wait()
}

func (c *cas) readOne(st *store.Store, d digest.Digest, compress bool) *repb.BatchReadBlobsResponse_Response {
	r := &repb.BatchReadBlobsResponse_Response{Digest: toProto(d)}
	data, err := st.Get(d)
	if err != nil {
		r.Status = status.Convert(evicted(toStatus(st, err))).Proto()
		return r
	}
	c.s.stats.Read(int64(len(data)))
	if compress {
		data, r.Compressor = encoder.EncodeAll(data, nil), repb.Compressor_ZSTD
	}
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
		return status.Error(codes.InvalidArgument, err.Error())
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

	page, size, offset, budget := &repb.GetTreeResponse{}, int64(0), 0, int64(maxTreeBytes)
	for n, err := range directories(ctx, st, root, &budget) {
		switch {
		case err == nil:
		case n.d == root && errors.Is(err, store.ErrNotFound):
			return status.Errorf(codes.NotFound, "the root %s is not in the CAS", root)
		case n.d == root && errors.Is(err, errUnreadable):
			return status.Errorf(codes.InvalidArgument, "the root %s is not a readable Directory", root)
		case errors.Is(err, store.ErrNotFound), errors.Is(err, errUnreadable), errors.Is(err, digest.ErrInvalid):
			continue
		case errors.Is(err, errTooBig):
			return status.Errorf(codes.InvalidArgument, "the tree has %v", err)
		default:
			return toStatus(st, err)
		}
		if offset < skip {
			offset++
			continue
		}
		if len(page.Directories) >= limit || size >= maxTreePageBytes {
			page.NextPageToken = strconv.Itoa(offset)
			if err := srv.Send(page); err != nil {
				return err
			}
			page, size = &repb.GetTreeResponse{}, 0
		}
		page.Directories = append(page.Directories, n.dir)
		size += n.d.Size
		offset++
	}

	return srv.Send(page)
}

type node struct {
	d   digest.Digest
	dir *repb.Directory
}

// A directory that fails to read is yielded with its error, and the walk goes on without its subtree. budget is the
// bytes of directories the caller may still read; the walk takes what it reads out of it.
func directories(ctx context.Context, st *store.Store, root digest.Digest, budget *int64) iter.Seq2[node, error] {
	return func(yield func(node, error) bool) {
		queue, seen := []digest.Digest{root}, map[digest.Digest]bool{root: true}
		for len(queue) > 0 {
			if err := ctx.Err(); err != nil {
				yield(node{}, err)
				return
			}
			n := node{d: queue[0], dir: &repb.Directory{}}
			queue = queue[1:]
			if *budget -= n.d.Size; *budget < 0 {
				yield(node{}, errTooBig)
				return
			}
			if err := readProto(st, n.d, n.dir); err != nil {
				if !yield(node{d: n.d}, err) {
					return
				}
				continue
			}
			if !yield(n, nil) {
				return
			}
			for _, sub := range n.dir.Directories {
				d, err := fromProto(sub.Digest)
				switch {
				case err != nil:
					if !yield(node{}, err) {
						return
					}
				case !seen[d] && len(seen) == maxDirectories:
					yield(node{}, errTooBig)
					return
				case !seen[d]:
					seen[d] = true
					queue = append(queue, d)
				}
			}
		}
	}
}

func readProto(st *store.Store, d digest.Digest, msg proto.Message) error {
	b, err := st.Get(d)
	if err != nil {
		return fmt.Errorf("%s: %w", d, err)
	}
	if err := proto.Unmarshal(b, msg); err != nil {
		return fmt.Errorf("%s: %w %s: %w", d, errUnreadable, msg.ProtoReflect().Descriptor().Name(), err)
	}

	return nil
}
