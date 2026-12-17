//go:build linux || darwin

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func commitNew(a *Archives, key string, data []byte) error {
	w, err := a.NewWriter(key, int64(len(data)), nil)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
		return err
	}

	return w.CommitNew()
}

func leftovers(t *testing.T, root string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, tmpDir))
	if err != nil {
		t.Fatal(err)
	}

	return entries
}

func TestCommitNewNeverReplacesAnArchive(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	if err := commitNew(a, taskKey, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := commitNew(a, taskKey, []byte("second")); !errors.Is(err, ErrExists) {
		t.Fatalf("a second CommitNew = %v", err)
	}
	if _, got, err := download(a, taskKey); err != nil || string(got) != "first" {
		t.Fatalf("the archive after a second upload = %q, %v", got, err)
	}
	// Turborepo's Commit still replaces.
	upload(t, a, taskKey, []byte("replaced"), nil)
	if _, got, err := download(a, taskKey); err != nil || string(got) != "replaced" {
		t.Fatalf("the archive after Commit = %q, %v", got, err)
	}
	if left := leftovers(t, root); len(left) != 0 {
		t.Fatalf("tmp holds %v", left)
	}
	if a.pending != 0 {
		t.Fatalf("%d bytes are still set aside", a.pending)
	}
}

func TestOneOfManyUploadsOfAKeyIsStored(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	const uploads = 8
	errs := make([]error, uploads)
	var wg sync.WaitGroup
	for i := range uploads {
		wg.Go(func() { errs[i] = commitNew(a, taskKey, fmt.Appendf(nil, "upload %d", i)) })
	}
	wg.Wait()
	var stored []int
	for i, err := range errs {
		switch {
		case err == nil:
			stored = append(stored, i)
		case !errors.Is(err, ErrExists):
			t.Fatalf("upload %d = %v", i, err)
		}
	}
	if len(stored) != 1 {
		t.Fatalf("uploads %v were stored", stored)
	}
	if _, got, err := download(a, taskKey); err != nil || string(got) != fmt.Sprintf("upload %d", stored[0]) {
		t.Fatalf("the archive = %q, %v; upload %d was stored", got, err, stored[0])
	}
	if left := leftovers(t, root); len(left) != 0 {
		t.Fatalf("tmp holds %v", left)
	}
}

func TestCommitNewTakesTheNameFromWhatAnEarlierJobPlanted(t *testing.T) {
	for _, what := range []string{"link", "pipe", "folder"} {
		t.Run(what, func(t *testing.T) {
			root := t.TempDir()
			a := openArchivesAt(t, root)
			target, unchanged := outside(t)
			plant(t, what, archivePath(root, taskKey), filepath.Join(target, "shadow"))
			if err := within(t, func() error { return commitNew(a, taskKey, []byte("outputs")) }); err != nil {
				t.Fatal(err)
			}
			if _, got, err := download(a, taskKey); err != nil || string(got) != "outputs" {
				t.Fatalf("the archive = %q, %v", got, err)
			}
			unchanged()
		})
	}
}

func TestVerifyReadsAnArchiveThroughBeforeItIsSent(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	data := bytes.Repeat([]byte("a task's outputs\n"), 20<<10)
	upload(t, a, taskKey, data, nil)
	ar, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := ar.Verify(t.Context()); err != nil {
		t.Fatalf("Verify of a whole archive = %v", err)
	}
	var sent bytes.Buffer
	if _, err := ar.WriteTo(&sent); err != nil || !bytes.Equal(sent.Bytes(), data) {
		t.Fatalf("WriteTo after Verify sent %d bytes, %v", sent.Len(), err)
	}
	ar.Close()

	p := archivePath(root, taskKey)
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("X"), headerSize+int64(len(data))-1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	ar, err = a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	if err := ar.Verify(t.Context()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Verify of a changed archive = %v", err)
	}
	gone(t, p)
	if a.Failed() {
		t.Fatal("an archive that changed turned the disk off")
	}
}

func TestVerifyThatCannotReadTellsTheDisk(t *testing.T) {
	a := openArchivesAt(t, t.TempDir())
	upload(t, a, taskKey, bytes.Repeat([]byte("o"), heldBack+1), nil)
	ar, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	ar.f.Close()
	if err := ar.Verify(t.Context()); !errors.Is(err, ErrDiskFailed) || !a.Failed() {
		t.Fatalf("Verify = %v, failed %t", err, a.Failed())
	}
}

// WriteTo holds back the whole of an archive this small until it has matched, so Verify does not read it.
func TestVerifyLeavesASmallArchiveToWriteTo(t *testing.T) {
	a := openArchivesAt(t, t.TempDir())
	upload(t, a, taskKey, bytes.Repeat([]byte("o"), heldBack), nil)
	ar, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	ar.f.Close()
	if err := ar.Verify(t.Context()); err != nil || a.Failed() {
		t.Fatalf("Verify of an archive of heldBack bytes = %v, failed %t", err, a.Failed())
	}
}

func TestVerifyStopsForAClientThatLeft(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	upload(t, a, taskKey, bytes.Repeat([]byte("o"), 4<<20), nil)
	ar, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ar.Verify(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify for a client that left = %v", err)
	}
	if _, err := os.Lstat(archivePath(root, taskKey)); err != nil || a.Failed() {
		t.Fatalf("the archive after: %v, the disk failed %t", err, a.Failed())
	}
}

// One disk holds both tools' archives: an upload of one counts the room the other's uploads set aside.
func TestTheToolsOfADiskShareTheRoomTheirUploadsSetAside(t *testing.T) {
	caches, err := OpenAll(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if caches.Turbo.reserved != caches.Nx.reserved {
		t.Fatal("Turborepo's and Nx's archives set room aside apart")
	}
	const free = spaceReserve + 3*headerSize + 10<<20
	for _, a := range []*Archives{caches.Turbo, caches.Nx} {
		a.free = func() (int64, error) { return free, nil }
	}
	turbo, err := caches.Turbo.NewWriter(taskKey, 8<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer turbo.Abort()
	if _, err := caches.Nx.NewWriter("17615622717072653869", 4<<20, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("an Nx upload of the room a Turborepo upload set aside = %v", err)
	}
	nx, err := caches.Nx.NewWriter("17615622717072653869", 1<<20, nil)
	if err != nil {
		t.Fatalf("an Nx upload of the room left = %v", err)
	}
	nx.Abort()
	turbo.Abort()
	if caches.Nx.pending != 0 {
		t.Fatalf("%d bytes are still set aside", caches.Nx.pending)
	}
}

// A disk an agent before Nx filled up has Turborepo's folders and no room for Nx's: both other stores are served.
func TestAFullDiskFromBeforeNxServesTheOthers(t *testing.T) {
	mount := t.TempDir()
	if _, err := Open(filepath.Join(mount, BazelDir), nil); err != nil {
		t.Fatal(err)
	}
	turbo := openArchivesAt(t, filepath.Join(mount, TurboDir))
	upload(t, turbo, taskKey, []byte("outputs"), nil)
	mkdirAll = func(path string, perm os.FileMode) error {
		return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOSPC}
	}
	t.Cleanup(func() { mkdirAll = os.MkdirAll })

	var heard []error
	caches, err := OpenAll(mount, func(err error) { heard = append(heard, err) })
	if err != nil || caches.Turbo == nil || caches.Nx != nil || len(heard) != 0 {
		t.Fatalf("OpenAll = %+v, %v; the disk was told failed %d times", caches, err, len(heard))
	}
	if _, got, err := download(caches.Turbo, taskKey); err != nil || string(got) != "outputs" {
		t.Fatalf("the Turborepo archive = %q, %v", got, err)
	}
}

func TestNxsArchivesAreOnTheDiskBesideTheOthers(t *testing.T) {
	mount := t.TempDir()
	caches, err := OpenAll(mount, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := commitNew(caches.Nx, "17615622717072653869", []byte("nx outputs")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(archivePath(filepath.Join(mount, NxDir), "17615622717072653869")); err != nil {
		t.Fatal(err)
	}
	if _, err := caches.Turbo.Peek("17615622717072653869"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Turborepo's archives hold Nx's: %v", err)
	}

	const day = 24 * time.Hour
	for _, key := range []string{"1", "2"} {
		if err := commitNew(caches.Nx, key, []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	age(t, archivePath(filepath.Join(mount, NxDir), "1"), 31*day)
	if n, err := TrimAll(t.Context(), mount, time.Now().Add(-30*day)); err != nil || n != 1 {
		t.Fatalf("TrimAll = %d, %v", n, err)
	}
	gone(t, archivePath(filepath.Join(mount, NxDir), "1"))
	if _, got, err := download(caches.Nx, "2"); err != nil || string(got) != "2" {
		t.Fatalf("a fresh archive after the trim = %q, %v", got, err)
	}
}
