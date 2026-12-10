package reapi

import (
	"os"
	"path/filepath"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

// plant writes what an earlier job, root in its VM, left on the disk under an entry's name.
func (h *harness) plant(kind string, d digest.Digest, content []byte) string {
	h.t.Helper()
	p := h.path(kind, d)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Truncate(p, max(d.Size, int64(len(content)))); err != nil {
		h.t.Fatal(err)
	}

	return p
}

func TestAPlantedFolderDoesNotTurnTheCacheOff(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	blob := []byte("an output")
	action := digest.Of([]byte("action"))
	for _, p := range []string{h.path("ac", action), h.path("cas", digest.Of(blob))} {
		if err := os.MkdirAll(filepath.Join(p, "inside"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	get := &repb.GetActionResultRequest{ActionDigest: pd(action)}

	if _, err := c.ac.GetActionResult(ctx, get); status.Code(err) != codes.NotFound {
		t.Fatalf("a folder where a result belongs = %v", err)
	}

	if h.store.Failed() || h.stats.misses.Load() != 1 {
		t.Fatalf("the cache is off (%v) or counted %d misses", h.store.Failed(), h.stats.misses.Load())
	}
	c.upload(t, blob)
	result := &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "o", Digest: pd(digest.Of(blob))}}}
	if _, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(action), ActionResult: result}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ac.GetActionResult(ctx, get); err != nil {
		t.Fatalf("the result written over the folder = %v", err)
	}
}

func TestTheDirectoriesOfAnOutputAreBoundedInBytes(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	// Sparse, as an earlier job would leave it: the bound has to hold before the blob is read.
	huge := digest.Digest{Hash: digest.Of([]byte("a tree")).Hash, Size: maxTreeBytes + 1}
	planted := h.plant("cas", huge, nil)
	action := digest.Of([]byte("action"))
	h.plant("ac", action, marshal(t, &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "o", TreeDigest: pd(huge)}}}))

	if _, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(action)}); status.Code(err) != codes.NotFound {
		t.Fatalf("a result whose tree is %d bytes = %v", huge.Size, err)
	}

	if _, err := os.Stat(planted); err != nil {
		t.Fatalf("the tree was read and found corrupt, not refused for its size: %v", err)
	}

	half := int64(maxTreeBytes/2 + 1)
	root := &repb.Directory{Directories: []*repb.DirectoryNode{
		{Name: "a", Digest: &repb.Digest{Hash: digest.Of([]byte("a")).HashString(), SizeBytes: half}},
		{Name: "b", Digest: &repb.Digest{Hash: digest.Of([]byte("b")).HashString(), SizeBytes: half}},
	}}
	d := c.upload(t, marshal(t, root))[0]
	if _, err := recvTree(ctx, c, &repb.GetTreeRequest{RootDigest: pd(d)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a walk of more than %d bytes of directories = %v", maxTreeBytes, err)
	}
	walked := &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "o", RootDirectoryDigest: pd(d)}}}
	_, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(digest.Of([]byte("walked"))), ActionResult: walked})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a result too big to check = %v", err)
	}
}
