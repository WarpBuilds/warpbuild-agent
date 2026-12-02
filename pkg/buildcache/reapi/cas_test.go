package reapi

import (
	"context"
	"errors"
	"io"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func recvTree(ctx context.Context, c *client, req *repb.GetTreeRequest) ([]*repb.GetTreeResponse, error) {
	stream, err := c.cas.GetTree(ctx, req)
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

func TestGetTree(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := context.Background()

	dir := func(files []string, subs ...[]byte) []byte {
		d := &repb.Directory{}
		for _, f := range files {
			d.Files = append(d.Files, &repb.FileNode{Name: f, Digest: pd(digest.Of([]byte(f)))})
		}
		for i, s := range subs {
			d.Directories = append(d.Directories, &repb.DirectoryNode{Name: string(rune('a' + i)), Digest: pd(digest.Of(s))})
		}
		return marshal(t, d)
	}
	leaf := dir([]string{"leaf.txt"})
	gone := dir([]string{"gone.txt"})
	a := dir([]string{"a.txt"}, leaf)
	b := dir(nil, gone)
	root := dir([]string{"root.txt"}, a, b)
	c.upload(t, root, a, b, leaf)
	want := [][]byte{root, a, b, leaf}

	directories := func(resps []*repb.GetTreeResponse) [][]byte {
		var out [][]byte
		for _, r := range resps {
			for _, d := range r.Directories {
				out = append(out, marshal(t, d))
			}
		}
		return out
	}
	same := func(got, want [][]byte) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if !proto.Equal(unmarshalDir(t, got[i]), unmarshalDir(t, want[i])) {
				return false
			}
		}
		return true
	}

	resps, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(root))})
	if err != nil || len(resps) != 1 || resps[0].NextPageToken != "" || !same(directories(resps), want) {
		t.Fatalf("whole tree = %v, %v", resps, err)
	}

	resps, err = recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(root)), PageSize: 1})
	if err != nil || len(resps) != 4 || !same(directories(resps), want) {
		t.Fatalf("one per page = %v, %v", resps, err)
	}
	for i, wantToken := range []string{"1", "2", "3", ""} {
		if resps[i].NextPageToken != wantToken {
			t.Fatalf("page %d token %q, want %q", i, resps[i].NextPageToken, wantToken)
		}
	}
	resps, err = recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(root)), PageToken: "2"})
	if err != nil || !same(directories(resps), want[2:]) {
		t.Fatalf("from token 2 = %v, %v", resps, err)
	}

	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(gone))}); status.Code(err) != codes.NotFound {
		t.Fatalf("a missing root = %v", err)
	}
	notDir := c.upload(t, []byte{0xff, 0xff, 0xff})[0]
	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(notDir)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a root that is no Directory = %v", err)
	}
	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(digest.Of(root)), PageToken: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a bad page token = %v", err)
	}
}

func unmarshalDir(t *testing.T, b []byte) *repb.Directory {
	t.Helper()
	d := &repb.Directory{}
	if err := proto.Unmarshal(b, d); err != nil {
		t.Fatal(err)
	}

	return d
}
