package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}

	return s, root
}

func put(t *testing.T, s *Store, data []byte) digest.Digest {
	t.Helper()
	d := digest.Of(data)
	if _, err := s.Put(d, data); err != nil {
		t.Fatal(err)
	}

	return d
}

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	old := time.Now().Add(-by)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func mtime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.ModTime()
}

func TestLayoutAndRoundTrip(t *testing.T) {
	s, root := open(t)
	data := []byte("int main() { return 0; }")
	d := put(t, s, data)

	h := d.HashString()
	if b, err := os.ReadFile(filepath.Join(root, "cas", h[:2], h)); err != nil || string(b) != string(data) {
		t.Fatalf("cas/%s/%s = %q, %v", h[:2], h, b, err)
	}
	if b, err := s.Get(d); err != nil || string(b) != string(data) {
		t.Fatalf("Get = %q, %v", b, err)
	}
	f, err := s.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(io.NewSectionReader(f, 0, d.Size))
	f.Close()
	if string(b) != string(data) {
		t.Fatalf("Open read %q", b)
	}
	if stored, err := s.Put(d, data); err != nil || stored {
		t.Fatalf("a second Put = %v, %v", stored, err)
	}

	action := digest.Of([]byte("action"))
	if _, err := s.GetAction(action); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAction before PutAction = %v", err)
	}
	for _, result := range []string{"first", "second"} {
		if err := s.PutAction(action, []byte(result)); err != nil {
			t.Fatal(err)
		}
		if b, err := s.GetAction(action); err != nil || string(b) != result {
			t.Fatalf("GetAction = %q, %v", b, err)
		}
	}
	a := action.HashString()
	if _, err := os.Stat(filepath.Join(root, "ac", a[:2], a)); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}
}

func TestEmptyBlobIsAlwaysThere(t *testing.T) {
	s, _ := open(t)
	missing, err := s.Missing([]digest.Digest{digest.Empty}, true)
	if has, _ := s.Has(digest.Empty); !has || err != nil || len(missing) != 0 {
		t.Fatal("the empty blob is missing")
	}
	if b, err := s.Get(digest.Empty); err != nil || len(b) != 0 {
		t.Fatalf("Get(empty) = %q, %v", b, err)
	}
}

func TestWritesAreVerified(t *testing.T) {
	s, root := open(t)
	claimed := digest.Of([]byte("what the client said"))
	if _, err := s.Put(claimed, []byte("what the client sent")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Put of other data = %v", err)
	}
	w, err := s.NewWriter(claimed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("what the client said, and more")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("writing past the size = %v", err)
	}
	w.Abort()
	w, _ = s.NewWriter(claimed)
	_, _ = w.Write([]byte("what the client"))
	if err := w.Commit(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("a short commit = %v", err)
	}
	if !errors.Is(func() error { _, err := s.NewWriter(digest.Digest{Size: MaxBlobSize + 1}); return err }(), ErrTooLarge) {
		t.Fatal("a blob over the limit was accepted")
	}
	if has, _ := s.Has(claimed); has {
		t.Fatal("a rejected blob was stored")
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("rejected uploads left %d files in tmp/", len(entries))
	}
}

func TestCorruptBlobIsDropped(t *testing.T) {
	s, _ := open(t)
	d := put(t, s, []byte("0123456789"))
	if err := os.WriteFile(s.path(casDir, d), []byte("012345678X"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(d); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get of a corrupt blob = %v", err)
	}
	if has, _ := s.Has(d); has {
		t.Fatal("the corrupt blob is still there")
	}
	d = put(t, s, []byte("abc"))
	if err := os.WriteFile(s.path(casDir, d), []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	if missing, _ := s.Missing([]digest.Digest{d}, false); !slices.Equal(missing, []digest.Digest{d}) {
		t.Fatal("a blob of the wrong size counts as present")
	}
}

func TestTouchRefreshesOnlyStaleEntries(t *testing.T) {
	s, _ := open(t)
	stale, fresh := put(t, s, []byte("stale")), put(t, s, []byte("fresh"))
	age(t, s.path(casDir, stale), 40*24*time.Hour)
	age(t, s.path(casDir, fresh), touchAge/2)
	freshBefore := mtime(t, s.path(casDir, fresh))

	if missing, err := s.Missing([]digest.Digest{stale, fresh}, false); err != nil || len(missing) != 0 {
		t.Fatalf("missing = %v", missing)
	}
	if time.Since(mtime(t, s.path(casDir, stale))) < 39*24*time.Hour {
		t.Fatal("Missing without touch touched")
	}
	_, _ = s.Missing([]digest.Digest{stale, fresh}, true)
	if time.Since(mtime(t, s.path(casDir, stale))) > time.Minute {
		t.Fatal("a stale entry was not touched")
	}
	if !mtime(t, s.path(casDir, fresh)).Equal(freshBefore) {
		t.Fatal("an entry used within touchAge was touched again")
	}

	action := digest.Of([]byte("action"))
	if err := s.PutAction(action, []byte("result")); err != nil {
		t.Fatal(err)
	}
	age(t, s.path(acDir, action), 40*24*time.Hour)
	s.TouchAction(action)
	if time.Since(mtime(t, s.path(acDir, action))) > time.Minute {
		t.Fatal("TouchAction did not refresh the action result")
	}
}

func TestOpenDropsUnfinishedUploads(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tmp", "cas-123"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root, nil); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}
}

func TestTrim(t *testing.T) {
	s, root := open(t)
	var old, recent []string
	for i := range 40 {
		d := put(t, s, []byte{byte(i), 1})
		a := digest.Of([]byte{byte(i), 2})
		if err := s.PutAction(a, []byte("r")); err != nil {
			t.Fatal(err)
		}
		paths := []string{s.path(casDir, d), s.path(acDir, a)}
		if i%2 == 0 {
			for _, p := range paths {
				age(t, p, 31*24*time.Hour)
			}
			old = append(old, paths...)
		} else {
			for _, p := range paths {
				age(t, p, 29*24*time.Hour)
			}
			recent = append(recent, paths...)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "tmp", "cas-1"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := Trim(ended, root, time.Now().Add(-30*24*time.Hour)); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("a trim whose time is up = %d, %v", n, err)
	}
	n, err := Trim(t.Context(), root, time.Now().Add(-30*24*time.Hour))
	if err != nil || n != int64(len(old)) {
		t.Fatalf("trim = %d, %v; want %d", n, err, len(old))
	}
	for _, p := range old {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still there", p)
		}
	}
	for _, p := range recent {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was trimmed: %v", p, err)
		}
	}
	if left, err := os.ReadDir(filepath.Join(root, "tmp")); err != nil || len(left) != 0 {
		t.Fatalf("unfinished uploads survived the trim: %d, %v", len(left), err)
	}
}

func oldEntries(t *testing.T, root string, n int, prefixes ...int) {
	t.Helper()
	when := time.Now().Add(-31 * 24 * time.Hour)
	for _, p := range prefixes {
		dir := filepath.Join(root, casDir, fmt.Sprintf("%02x", p))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			path := filepath.Join(dir, fmt.Sprintf("%02x%062d", p, i))
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func entries(t *testing.T, root string, prefix int) int {
	t.Helper()
	got, err := os.ReadDir(filepath.Join(root, casDir, fmt.Sprintf("%02x", prefix)))
	if err != nil {
		t.Fatal(err)
	}

	return len(got)
}

func TestTrimStopsAtItsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		oldEntries(t, root, 600, 0)
		// The budget ends partway through a stat, so the count does not hang on which timer fires first.
		const stat, budget = 30 * time.Millisecond, 200 * time.Millisecond
		slow := func(path string) (fs.FileInfo, error) {
			time.Sleep(stat)
			return os.Lstat(path)
		}
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()

		started := time.Now()
		n, err := trim(ctx, root, time.Now().Add(-30*24*time.Hour), 0, slow)
		took := time.Since(started)

		want := int64(budget/stat) + 1
		if !errors.Is(err, context.DeadlineExceeded) || n != want || took != time.Duration(want)*stat {
			t.Fatalf("trim = %d, %v after %s; want %d", n, err, took, want)
		}
		if left := entries(t, root, 0); left != 600-int(want) {
			t.Fatalf("%d of 600 entries left", left)
		}
	})
}

func TestTrimKeepsWhatAJobUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, root := open(t)
		d := put(t, s, []byte("used early in a long job"))
		age(t, s.path(casDir, d), TrimDaysFull*24*time.Hour-time.Minute)
		if _, err := s.Get(d); err != nil {
			t.Fatal(err)
		}

		time.Sleep(2 * time.Hour)
		if _, err := Trim(t.Context(), root, time.Now().Add(-TrimDaysFull*24*time.Hour)); err != nil {
			t.Fatal(err)
		}

		if has, err := s.Has(d); !has || err != nil {
			t.Fatalf("the shortest trim dropped an entry the job used: %v", err)
		}
	})
}

func TestTrimWrapsAround(t *testing.T) {
	root := t.TempDir()
	all := make([]int, 256)
	for i := range all {
		all[i] = i
	}
	oldEntries(t, root, 1, all...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stats := 0
	stopAfterThree := func(path string) (fs.FileInfo, error) {
		if stats++; stats == 3 {
			cancel()
		}
		return os.Lstat(path)
	}

	n, err := trim(ctx, root, time.Now().Add(-30*24*time.Hour), 0xfe, stopAfterThree)

	if !errors.Is(err, context.Canceled) || n != 3 {
		t.Fatalf("trim = %d, %v", n, err)
	}
	for p := range 256 {
		want := 1
		if p == 0xfe || p == 0xff || p == 0x00 {
			want = 0
		}
		if got := entries(t, root, p); got != want {
			t.Fatalf("prefix %02x keeps %d entries, want %d", p, got, want)
		}
	}
}

func ioError(op, path string, errno syscall.Errno) error {
	return &fs.PathError{Op: op, Path: path, Err: errno}
}

func TestDiskFailure(t *testing.T) {
	root := t.TempDir()
	var heard []error
	s, err := Open(root, func(err error) { heard = append(heard, err) })
	if err != nil {
		t.Fatal(err)
	}
	d := put(t, s, []byte("kept"))
	action := digest.Of([]byte("action"))
	if err := s.PutAction(action, []byte("result")); err != nil {
		t.Fatal(err)
	}

	s.lstat = func(p string) (fs.FileInfo, error) { return nil, ioError("stat", p, syscall.EACCES) }
	if missing, err := s.Missing([]digest.Digest{d}, false); err != nil || len(missing) != 1 || s.Failed() {
		t.Fatalf("a stat that fails another way = %v, %v, failed %v", missing, err, s.Failed())
	}
	if err := s.Fail(ioError("write", "x", syscall.ENOSPC)); errors.Is(err, ErrDiskFailed) || s.Fail(nil) != nil || s.Failed() {
		t.Fatalf("a full disk counts as failed: %v", err)
	}

	s.lstat = func(p string) (fs.FileInfo, error) { return nil, ioError("stat", p, syscall.EIO) }
	_, err = s.Missing([]digest.Digest{d}, false)
	if !errors.Is(err, ErrDiskFailed) || !errors.Is(err, syscall.EIO) || !s.Failed() {
		t.Fatalf("Missing on a failing disk = %v, failed %v", err, s.Failed())
	}
	if _, err := s.Has(d); !errors.Is(err, ErrDiskFailed) {
		t.Fatalf("Has = %v", err)
	}
	s.lstat = os.Lstat
	s.readFile = func(p string) ([]byte, error) { return nil, ioError("read", p, syscall.EROFS) }
	if _, err := s.Get(d); !errors.Is(err, ErrDiskFailed) {
		t.Fatalf("Get = %v", err)
	}
	if _, err := s.GetAction(action); !errors.Is(err, ErrDiskFailed) {
		t.Fatalf("GetAction = %v", err)
	}
	var pe *fs.PathError
	if len(heard) != 1 || !errors.Is(heard[0], ErrDiskFailed) || !errors.As(heard[0], &pe) || pe.Op != "stat" || !errors.Is(heard[0], syscall.EIO) {
		t.Fatalf("heard %v; want the first failure once", heard)
	}
}

func TestTrimStopsWhenTheDiskFails(t *testing.T) {
	root := t.TempDir()
	oldEntries(t, root, 50, 0, 1)
	calls := 0
	failing := func(path string) (fs.FileInfo, error) {
		if calls++; calls == 3 {
			return nil, ioError("lstat", path, syscall.EIO)
		}
		return os.Lstat(path)
	}

	n, err := trim(t.Context(), root, time.Now().Add(-30*24*time.Hour), 0, failing)

	if !errors.Is(err, ErrDiskFailed) || n != 2 || calls != 3 {
		t.Fatalf("trim = %d, %v after %d stats", n, err, calls)
	}
}
