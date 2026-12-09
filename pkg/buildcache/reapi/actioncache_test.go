package reapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func (h *harness) path(kind string, d digest.Digest) string {
	hash := d.HashString()
	return filepath.Join(h.root, kind, hash[:2], hash)
}

func (h *harness) remove(d digest.Digest) {
	h.t.Helper()
	if err := os.Remove(h.path("cas", d)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) age(kind string, ds ...digest.Digest) {
	h.t.Helper()
	old := time.Now().Add(-40 * 24 * time.Hour)
	for _, d := range ds {
		if err := os.Chtimes(h.path(kind, d), old, old); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) used(kind string, d digest.Digest) bool {
	h.t.Helper()
	info, err := os.Stat(h.path(kind, d))
	if err != nil {
		h.t.Fatal(err)
	}

	return time.Since(info.ModTime()) < time.Hour
}

func TestCompleteness(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()

	out := []byte("an output file")
	inRoot, inChild := []byte("lib/a.h"), []byte("lib/sub/b.h")
	tree := &repb.Tree{
		Root: &repb.Directory{
			Files:       []*repb.FileNode{{Name: "a.h", Digest: pd(digest.Of(inRoot))}},
			Directories: []*repb.DirectoryNode{{Name: "sub", Digest: pd(digest.Of(marshal(t, &repb.Directory{})))}},
		},
		Children: []*repb.Directory{{Files: []*repb.FileNode{{Name: "b.h", Digest: pd(digest.Of(inChild))}}}},
	}
	treeBlob := marshal(t, tree)
	action := digest.Of([]byte("action"))
	result := &repb.ActionResult{
		OutputFiles:       []*repb.OutputFile{{Path: "out", Digest: pd(digest.Of(out))}},
		OutputDirectories: []*repb.OutputDirectory{{Path: "lib", TreeDigest: pd(digest.Of(treeBlob))}},
	}
	update := func() error {
		_, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(action), ActionResult: result})
		return err
	}
	lookup := func() error {
		_, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(action)})
		return err
	}

	c.upload(t, out, inRoot)
	if err := update(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a result whose tree is missing was stored: %v", err)
	}
	c.upload(t, treeBlob)
	if err := update(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a result with a file of its tree missing was stored: %v", err)
	}
	c.upload(t, inChild)
	if err := update(); err != nil {
		t.Fatal(err)
	}
	if err := lookup(); err != nil {
		t.Fatalf("a complete result: %v", err)
	}

	h.remove(digest.Of(inChild))
	if err := lookup(); status.Code(err) != codes.NotFound {
		t.Fatalf("a result with a file of its tree gone: %v", err)
	}
	c.upload(t, inChild)
	h.remove(digest.Of(treeBlob))
	if err := lookup(); status.Code(err) != codes.NotFound {
		t.Fatalf("a result whose tree is gone: %v", err)
	}
	c.upload(t, treeBlob)
	h.remove(digest.Of(out))
	if err := lookup(); status.Code(err) != codes.NotFound {
		t.Fatalf("a result whose output file is gone: %v", err)
	}
	c.upload(t, out)
	if err := lookup(); err != nil {
		t.Fatalf("after the blobs came back: %v", err)
	}
	if hits, misses := h.stats.hits.Load(), h.stats.misses.Load(); hits != 2 || misses != 3 {
		t.Fatalf("hits, misses = %d, %d", hits, misses)
	}
}

func TestHitTouchesTheResultAndItsBlobs(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()

	out, stdout, leaf := []byte("out"), []byte("stdout"), []byte("deep file")
	sub := marshal(t, &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: pd(digest.Of(leaf))}}})
	root := marshal(t, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: pd(digest.Of(sub))}}})
	blobs := c.upload(t, out, stdout, leaf, sub, root)
	action := digest.Of([]byte("action"))
	result := &repb.ActionResult{
		OutputFiles:       []*repb.OutputFile{{Path: "out", Digest: pd(digest.Of(out))}},
		StdoutDigest:      pd(digest.Of(stdout)),
		OutputDirectories: []*repb.OutputDirectory{{Path: "o", RootDirectoryDigest: pd(digest.Of(root))}},
	}
	if _, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(action), ActionResult: result}); err != nil {
		t.Fatal(err)
	}
	h.age("cas", blobs...)
	h.age("ac", action)

	if _, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(action)}); err != nil {
		t.Fatal(err)
	}
	for _, d := range blobs {
		if !h.used("cas", d) {
			t.Errorf("%s was not touched", d)
		}
	}
	if !h.used("ac", action) {
		t.Error("the action result was not touched")
	}

	h.age("cas", blobs[0])
	if _, err := c.cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{pd(blobs[0])}}); err != nil {
		t.Fatal(err)
	}
	if !h.used("cas", blobs[0]) {
		t.Error("FindMissingBlobs did not touch a blob it found")
	}
	h.age("cas", blobs[1])
	if _, err := read(ctx, c, blobName(blobs[1]), 0, 0); err != nil {
		t.Fatal(err)
	}
	if !h.used("cas", blobs[1]) {
		t.Error("a ByteStream read did not touch its blob")
	}
}

func TestCompletenessWalksRootDirectories(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	leaf := []byte("deep file")
	sub := marshal(t, &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: pd(digest.Of(leaf))}}})
	root := marshal(t, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: pd(digest.Of(sub))}}})
	result := &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "o", RootDirectoryDigest: pd(digest.Of(root))}}}
	c.upload(t, root, sub)
	req := &repb.UpdateActionResultRequest{ActionDigest: pd(digest.Of([]byte("a"))), ActionResult: result}
	if _, err := c.ac.UpdateActionResult(ctx, req); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a directory's file is missing: %v", err)
	}
	c.upload(t, leaf)
	if _, err := c.ac.UpdateActionResult(ctx, req); err != nil {
		t.Fatal(err)
	}
	h.remove(digest.Of(sub))
	if _, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: req.ActionDigest}); status.Code(err) != codes.NotFound {
		t.Fatalf("a result whose subdirectory is gone: %v", err)
	}
}

func TestBadDigestsInAResult(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	ctx := t.Context()
	out := c.upload(t, []byte("out"))[0]
	bad := &repb.Digest{Hash: "abc", SizeBytes: 1}
	sub := marshal(t, &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "d", Digest: bad}}})
	c.upload(t, sub)
	for name, result := range map[string]*repb.ActionResult{
		"an output file": {OutputFiles: []*repb.OutputFile{{Path: "out", Digest: bad}}},
		"stderr":         {OutputFiles: []*repb.OutputFile{{Path: "out", Digest: pd(out)}}, StderrDigest: bad},
		"a tree":         {OutputDirectories: []*repb.OutputDirectory{{Path: "o", TreeDigest: bad}}},
		"a subdirectory": {OutputDirectories: []*repb.OutputDirectory{{Path: "o", RootDirectoryDigest: pd(digest.Of(sub))}}},
	} {
		t.Run(name, func(t *testing.T) {
			action := digest.Of([]byte(name))
			_, err := c.ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: pd(action), ActionResult: result})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("UpdateActionResult = %v", err)
			}
			if err := h.store.PutAction(action, marshal(t, result)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: pd(action)}); status.Code(err) != codes.NotFound {
				t.Fatalf("GetActionResult = %v", err)
			}
		})
	}
}
