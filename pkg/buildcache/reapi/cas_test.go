package reapi

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func recvTree(ctx context.Context, c *client, req *repb.GetTreeRequest, opts ...grpc.CallOption) ([]*repb.GetTreeResponse, error) {
	stream, err := c.cas.GetTree(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	var out []*repb.GetTreeResponse
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, resp)
	}
}

func directoriesIn(resps []*repb.GetTreeResponse) []*repb.Directory {
	var out []*repb.Directory
	for _, r := range resps {
		out = append(out, r.Directories...)
	}

	return out
}

func sameDirectories(got, want []*repb.Directory) bool {
	return slices.EqualFunc(got, want, func(a, b *repb.Directory) bool { return proto.Equal(a, b) })
}

func directory(t *testing.T, files []string, subs ...*repb.Directory) *repb.Directory {
	t.Helper()
	d := &repb.Directory{}
	for _, f := range files {
		d.Files = append(d.Files, &repb.FileNode{Name: f, Digest: pd(digest.Of([]byte(f)))})
	}
	for i, s := range subs {
		d.Directories = append(d.Directories, &repb.DirectoryNode{Name: string(rune('a' + i)), Digest: pd(digest.Of(marshal(t, s)))})
	}

	return d
}

func TestGetTree(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()

	leaf := directory(t, []string{"leaf.txt"})
	gone := directory(t, []string{"gone.txt"})
	a := directory(t, []string{"a.txt"}, leaf)
	b := directory(t, nil, gone)
	root := directory(t, []string{"root.txt"}, a, b)
	rootDigest := c.upload(t, marshal(t, root), marshal(t, a), marshal(t, b), marshal(t, leaf))[0]
	want := []*repb.Directory{root, a, b, leaf}

	resps, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(rootDigest)})
	if err != nil || len(resps) != 1 || resps[0].NextPageToken != "" || !sameDirectories(directoriesIn(resps), want) {
		t.Fatalf("whole tree = %v, %v", resps, err)
	}

	resps, err = recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(rootDigest), PageSize: 1})
	if err != nil || len(resps) != 4 || !sameDirectories(directoriesIn(resps), want) {
		t.Fatalf("one per page = %v, %v", resps, err)
	}
	for i, wantToken := range []string{"1", "2", "3", ""} {
		if resps[i].NextPageToken != wantToken {
			t.Fatalf("page %d token %q, want %q", i, resps[i].NextPageToken, wantToken)
		}
	}
	resps, err = recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(rootDigest), PageToken: "2"})
	if err != nil || !sameDirectories(directoriesIn(resps), want[2:]) {
		t.Fatalf("from token 2 = %v, %v", resps, err)
	}

	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(marshal(t, gone)))}); status.Code(err) != codes.NotFound {
		t.Fatalf("a missing root = %v", err)
	}
	notDir := c.upload(t, []byte{0xff, 0xff, 0xff})[0]
	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(notDir)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a root that is no Directory = %v", err)
	}
	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(rootDigest), PageToken: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a bad page token = %v", err)
	}
}

func TestGetTreeFailsOnAnUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	h := newHarness(t)
	c := h.client()
	leaf := directory(t, []string{"leaf.txt"})
	root := directory(t, nil, leaf)
	ds := c.upload(t, marshal(t, root), marshal(t, leaf))
	if err := os.Chmod(h.path("cas", ds[1]), 0); err != nil {
		t.Fatal(err)
	}
	if resps, err := recvTree(t.Context(), c, &repb.GetTreeRequest{RootDigest: pd(ds[0])}); status.Code(err) != unusable {
		t.Fatalf("a tree with a directory the disk cannot read = %v, %v", resps, err)
	}
}

func TestGetTreeIsCapped(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	wide := &repb.Directory{}
	for i := range maxDirectories {
		name := strconv.Itoa(i)
		wide.Directories = append(wide.Directories, &repb.DirectoryNode{Name: name, Digest: pd(digest.Of([]byte(name)))})
	}
	d := c.upload(t, marshal(t, wide))[0]
	if _, err := recvTree(t.Context(), c, &repb.GetTreeRequest{RootDigest: pd(d)}, grpc.MaxCallRecvMsgSize(maxMessage)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a tree of more than %d directories = %v", maxDirectories, err)
	}
	result := &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "o", RootDirectoryDigest: pd(d)}}}
	_, err := c.ac.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{ActionDigest: pd(digest.Of([]byte("a"))), ActionResult: result})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a result too big to check = %v", err)
	}
}

func TestBatchReadLimit(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	huge := &repb.Digest{Hash: digest.Empty.HashString(), SizeBytes: math.MaxInt64}
	for name, sizes := range map[string][]*repb.Digest{
		"too big":       {pd(digest.Of(make([]byte, 10))), {Hash: digest.Empty.HashString(), SizeBytes: maxBatchRead}},
		"a wrapped sum": {huge, huge, {Hash: digest.Empty.HashString(), SizeBytes: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := c.cas.BatchReadBlobs(t.Context(), &repb.BatchReadBlobsRequest{Digests: sizes}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("BatchReadBlobs = %v", err)
			}
		})
	}
	if _, err := c.cas.BatchReadBlobs(t.Context(), &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{{Hash: digest.Empty.HashString(), SizeBytes: maxBatchRead}}}); err != nil {
		t.Fatalf("a batch at the limit = %v", err)
	}
	if h.store.Failed() {
		t.Fatal("a refused batch turned the cache off")
	}
}
