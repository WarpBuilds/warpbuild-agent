//go:build linux || darwin

package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

const taskKey = "0a1b2c3d4e5f6789"

func openArchivesAt(t *testing.T, root string) *Archives {
	t.Helper()
	a, err := OpenArchives(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

func upload(t *testing.T, a *Archives, key string, data []byte, details map[string]string) {
	t.Helper()
	w, err := a.NewWriter(key, int64(len(data)), details)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
}

func download(a *Archives, key string) (ArchiveInfo, []byte, error) {
	ar, err := a.Open(key)
	if err != nil {
		return ArchiveInfo{}, nil, err
	}
	defer ar.Close()
	var got bytes.Buffer
	_, err = ar.WriteTo(&got)

	return ar.ArchiveInfo, got.Bytes(), err
}

func stat(a *Archives, key string) (ArchiveInfo, error) {
	ar, err := a.Peek(key)
	if err != nil {
		return ArchiveInfo{}, err
	}

	return ar.ArchiveInfo, ar.Close()
}

func archivePath(root, key string) string {
	sum := sha256.Sum256([]byte(key))

	return filepath.Join(root, "archives", fmt.Sprintf("%02x", sum[0]), key)
}

func TestArchiveLayoutAndRoundTrip(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	if _, _, err := download(a, taskKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a download before the upload = %v", err)
	}
	// Longer than the end that is held back, and than one copy's piece.
	first := bytes.Repeat([]byte("outputs of a task\n"), 40<<10)
	details := map[string]string{"x-artifact-duration": "1200", "x-artifact-tag": "c2lnbmF0dXJl"}
	upload(t, a, taskKey, first, details)

	p := archivePath(root, taskKey)
	if info, err := os.Lstat(p); err != nil || info.Size() != headerSize+int64(len(first)) {
		t.Fatalf("%s: %v, %v", p, info, err)
	}
	info, got, err := download(a, taskKey)
	if err != nil || !bytes.Equal(got, first) || info.Size != int64(len(first)) || fmt.Sprint(info.Details) != fmt.Sprint(details) {
		t.Fatalf("download = %+v, %d bytes, %v", info, len(got), err)
	}
	if info, err := stat(a, taskKey); err != nil || info.Size != int64(len(first)) || info.Details["x-artifact-tag"] != "c2lnbmF0dXJl" {
		t.Fatalf("Stat = %+v, %v", info, err)
	}

	for _, second := range [][]byte{[]byte("a rerun's outputs"), {}} {
		upload(t, a, taskKey, second, nil)
		if info, got, err := download(a, taskKey); err != nil || !bytes.Equal(got, second) || len(info.Details) != 0 {
			t.Fatalf("download after a second upload = %+v, %q, %v", info, got, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}
	ar, err := a.Peek(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	ar.Discard()
	ar.Close()
	if _, err := stat(a, taskKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Peek after Discard = %v", err)
	}
}

func TestArchiveKeys(t *testing.T) {
	a := openArchivesAt(t, t.TempDir())
	for key, valid := range map[string]bool{
		taskKey:                        true,
		"12HKQaOmR5t5Uy6vdcQsNIiZgHGB": true,
		"a":                            true,
		"with-dash_and_underscore":     true,
		strings.Repeat("f", 128):       true,
		strings.Repeat("f", 129):       false,
		"":                             false,
		".":                            false,
		"..":                           false,
		"../../etc/shadow":             false,
		"a/b":                          false,
		"a.b":                          false,
		"a b":                          false,
		"a\x00b":                       false,
		"ключ":                         false,
	} {
		if got := ValidKey(key); got != valid {
			t.Errorf("ValidKey(%q) = %t", key, got)
		}
		if valid {
			continue
		}
		if _, err := a.NewWriter(key, 0, nil); !errors.Is(err, ErrKey) {
			t.Errorf("NewWriter(%q) = %v", key, err)
		}
		if _, err := a.Open(key); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open(%q) = %v", key, err)
		}
	}
}

func TestAnUploadIsOfTheSizeItStated(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	upload(t, a, taskKey, []byte("kept"), nil)

	short, err := a.NewWriter(taskKey, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := short.Write([]byte("four")); err != nil {
		t.Fatal(err)
	}
	if err := short.Commit(); !errors.Is(err, ErrSize) {
		t.Fatalf("Commit of 4 of 10 bytes = %v", err)
	}
	long, err := a.NewWriter(taskKey, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := long.Write([]byte("four")); !errors.Is(err, ErrSize) || n != 0 {
		t.Fatalf("Write of 4 bytes to an upload of 3 = %d, %v", n, err)
	}
	long.Abort()
	long.Abort()

	if _, got, err := download(a, taskKey); err != nil || string(got) != "kept" {
		t.Fatalf("the archive before them = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}
	if a.pending != 0 {
		t.Fatalf("%d bytes are still counted as on their way", a.pending)
	}
}

// A Turborepo before 2.2 sends an upload in chunks, and says only at its end that it has ended.
func TestAnUploadThatStatesNoSize(t *testing.T) {
	root := t.TempDir()
	// Room for two uploads' details and 3000 bytes.
	free := int64(spaceReserve + 2*headerSize + 3000)
	a, err := OpenArchives(root, nil, func() (int64, error) { return free, nil })
	if err != nil {
		t.Fatal(err)
	}
	write := func(w *ArchiveWriter, n int) error {
		t.Helper()
		written, err := w.Write(bytes.Repeat([]byte("x"), n))
		if err == nil {
			free -= int64(written)
		} else if written != 0 {
			t.Fatalf("a refused Write took %d bytes", written)
		}

		return err
	}
	for _, size := range []int64{-1, -7} {
		w, err := a.NewWriter(taskKey, size, map[string]string{"x-artifact-duration": "5"})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if err := write(w, 500); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		info, got, err := download(a, taskKey)
		if err != nil || len(got) != 1500 || info.Size != 1500 || info.Details["x-artifact-duration"] != "5" {
			t.Fatalf("download = %+v, %d bytes, %v", info, len(got), err)
		}
		if info, err := os.Lstat(archivePath(root, taskKey)); err != nil || info.Size() != headerSize+1500 {
			t.Fatalf("the archive's file: %v, %v", info, err)
		}
		free += 1500
	}

	// It is refused where the disk runs out of room for it. Room an upload has stated a need for is not its to take.
	unsized, err := a.NewWriter("unsized", -1, nil)
	if err != nil {
		t.Fatal(err)
	}
	sized, err := a.NewWriter("sized", 2000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := write(unsized, 1001); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a Write into the room another upload stated a need for = %v", err)
	}
	if err := write(unsized, 1000); err != nil {
		t.Fatalf("a Write of the room beside that upload = %v", err)
	}
	// What the other upload gives back is its 2000 bytes and the room for its details.
	sized.Abort()
	if err := write(unsized, headerSize+2001); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a Write past the room there is = %v", err)
	}
	if err := write(unsized, headerSize+2000); err != nil {
		t.Fatalf("a Write of the room there is = %v", err)
	}
	if err := write(unsized, 1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a Write to a disk with no room = %v", err)
	}
	unsized.Abort()
	if _, err := stat(a, "unsized"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat of an upload that was given up = %v", err)
	}
	if a.pending != 0 {
		t.Fatalf("%d bytes are still counted as on their way", a.pending)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}
	free = spaceReserve + headerSize - 1
	if _, err := a.NewWriter(taskKey, -1, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("an upload with no room for its details = %v", err)
	}
}

func TestArchiveDetailsAreBounded(t *testing.T) {
	a := openArchivesAt(t, t.TempDir())
	fits := map[string]string{"x-artifact-tag": strings.Repeat("t", 600), "x-artifact-sha": strings.Repeat("s", 200), "x-artifact-dirty-hash": strings.Repeat("d", 200), "x-artifact-duration": "18446744073709551615"}
	upload(t, a, taskKey, []byte("data"), fits)
	if info, err := stat(a, taskKey); err != nil || fmt.Sprint(info.Details) != fmt.Sprint(fits) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}
	if _, err := a.NewWriter(taskKey, 4, map[string]string{"x-artifact-tag": strings.Repeat("t", headerSize)}); !errors.Is(err, ErrDetails) {
		t.Fatalf("an upload with %d bytes of details = %v", headerSize, err)
	}
	if a.pending != 0 {
		t.Fatalf("%d bytes are still counted as on their way", a.pending)
	}
}

// What a disk holds is checked on the way out: a client is never handed an archive that is not the one stored.
func TestAnArchiveThatIsNotWhatWasStoredIsAMiss(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 20<<10)
	header := func(change func([]byte)) func(t *testing.T, p string) {
		return func(t *testing.T, p string) {
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			block := make([]byte, headerSize)
			if _, err := f.ReadAt(block, 0); err != nil {
				t.Fatal(err)
			}
			change(block)
			if _, err := f.WriteAt(block, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	flip := func(at int64) func(t *testing.T, p string) {
		return func(t *testing.T, p string) {
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt([]byte{'X'}, headerSize+at); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := map[string]struct {
		damage func(t *testing.T, p string)
		// atOpen says the damage shows before any byte is sent.
		atOpen bool
	}{
		"its first byte changed":   {damage: flip(0)},
		"a middle byte changed":    {damage: flip(int64(len(data)) / 2)},
		"its last byte changed":    {damage: flip(int64(len(data)) - 1)},
		"cut short":                {damage: func(t *testing.T, p string) { truncate(t, p, headerSize+100) }, atOpen: true},
		"cut inside its details":   {damage: func(t *testing.T, p string) { truncate(t, p, 100) }, atOpen: true},
		"empty":                    {damage: func(t *testing.T, p string) { truncate(t, p, 0) }, atOpen: true},
		"longer than it says":      {damage: func(t *testing.T, p string) { truncate(t, p, headerSize+int64(len(data))+1) }, atOpen: true},
		"details that are no JSON": {damage: header(func(b []byte) { copy(b, "not json") }), atOpen: true},
		"details of zeros":         {damage: header(func(b []byte) { clear(b) }), atOpen: true},
		"a size below zero":        {damage: header(func(b []byte) { copy(b, `{"sha256":"`+strings.Repeat("0", 64)+`","size":-1}`+strings.Repeat(" ", 200)) }), atOpen: true},
		"a size that wraps around": {damage: header(func(b []byte) {
			copy(b, fmt.Sprintf(`{"sha256":"%s","size":%d}%s`, strings.Repeat("0", 64), int64(math.MaxInt64), strings.Repeat(" ", 200)))
		}), atOpen: true},
		"a hash that is no hash": {damage: header(func(b []byte) { copy(b, `{"sha256":"`+strings.Repeat("z", 64)+`"`) }), atOpen: true},
		"another archive's hash": {damage: header(func(b []byte) { copy(b[bytes.Index(b, []byte(`"sha256":"`))+10:], strings.Repeat("0", 64)) })},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			a := openArchivesAt(t, root)
			upload(t, a, taskKey, data, map[string]string{"x-artifact-duration": "7"})
			p := archivePath(root, taskKey)
			tc.damage(t, p)

			ar, err := a.Open(taskKey)
			if tc.atOpen {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("Open = %v", err)
				}
				gone(t, p)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer ar.Close()
			var got bytes.Buffer
			n, err := ar.WriteTo(&got)
			if !errors.Is(err, ErrCorrupt) || n != int64(got.Len()) || n >= ar.Size {
				t.Fatalf("WriteTo = %d of %d bytes, %v", n, ar.Size, err)
			}
			gone(t, p)
			if _, err := stat(a, taskKey); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Stat afterwards = %v", err)
			}
		})
	}
}

func TestNothingOfASmallArchiveIsSentBeforeItIsChecked(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	upload(t, a, taskKey, []byte("a task's log"), nil)
	p := archivePath(root, taskKey)
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("A"), headerSize); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, got, err := download(a, taskKey); !errors.Is(err, ErrCorrupt) || len(got) != 0 {
		t.Fatalf("download = %q, %v", got, err)
	}
	gone(t, p)
}

// An earlier job can leave a file that states any size and takes no room. Sending it would take as long, and as much
// of the client's memory, as that job chose: even with the right hash, it is not an archive the store wrote.
func TestAFileWithHolesIsNoArchive(t *testing.T) {
	for name, size := range map[string]int64{"of 1 MiB": 1 << 20, "of 64 GiB": 64 << 30} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			a := openArchivesAt(t, root)
			sum := strings.Repeat("0", 64)
			if size <= 1<<20 {
				sum = fmt.Sprintf("%x", sha256.Sum256(make([]byte, size)))
			}
			block, err := archiveHeader{Size: size, SHA256: sum}.block()
			if err != nil {
				t.Fatal(err)
			}
			p := archivePath(root, taskKey)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, block, 0o600); err != nil {
				t.Fatal(err)
			}
			truncate(t, p, headerSize+size)

			started := time.Now()
			if _, got, err := download(a, taskKey); !errors.Is(err, ErrNotFound) || len(got) != 0 {
				t.Fatalf("download = %d bytes, %v", len(got), err)
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Fatalf("the refusal took %s", took)
			}
			gone(t, p)
		})
	}
}

// An upload can put a new archive under a key while a read of the old one is under way. The read never takes the new
// one's place for the old one's, and never removes it.
func TestAReadBesideAnUploadOfTheSameKey(t *testing.T) {
	root := t.TempDir()
	var a *Archives
	var between func()
	lstat := func(p string) (fs.FileInfo, error) {
		info, err := os.Lstat(p)
		if hook := between; hook != nil && p == archivePath(root, taskKey) {
			between = nil
			hook()
		}

		return info, err
	}
	a, err := openArchives(root, &health{}, &reserved{}, lstat)
	if err != nil {
		t.Fatal(err)
	}
	second := []byte("the second upload, of another size")

	upload(t, a, taskKey, []byte("first"), nil)
	between = func() { upload(t, a, taskKey, second, nil) }
	if _, got, err := download(a, taskKey); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("a download whose archive was replaced before it was opened = %q, %v", got, err)
	}

	upload(t, a, taskKey, []byte("first"), nil)
	old, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	upload(t, a, taskKey, second, nil)
	old.Discard()
	if _, got, err := download(a, taskKey); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("the upload after a discard of the archive it replaced = %q, %v", got, err)
	}
	var sent bytes.Buffer
	if _, err := old.WriteTo(&sent); err != nil || sent.String() != "first" {
		t.Fatalf("the read that was under way = %q, %v", sent.String(), err)
	}
}

// A disk that an agent from before the archives filled to its last block has no room for their folders. Making it
// again would throw a full Bazel cache away.
func TestADiskWithNoRoomForTheArchivesKeepsBazelsStore(t *testing.T) {
	mount := t.TempDir()
	s, err := Open(filepath.Join(mount, BazelDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	blob := put(t, s, []byte("stored before the disk filled"))
	full := true
	mkdirAll = func(path string, perm os.FileMode) error {
		if full {
			return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOSPC}
		}

		return os.MkdirAll(path, perm)
	}
	t.Cleanup(func() { mkdirAll = os.MkdirAll })

	var heard []error
	caches, err := OpenAll(mount, func(err error) { heard = append(heard, err) })
	if err != nil || caches.Turbo != nil || caches.Nx != nil || len(heard) != 0 {
		t.Fatalf("OpenAll = %+v, %v; the disk was told failed %d times", caches, err, len(heard))
	}
	if has, err := caches.Bazel.Has(blob); err != nil || !has {
		t.Fatalf("the blob stored before: %t, %v", has, err)
	}
	if n, err := TrimAll(t.Context(), mount, time.Now().Add(-30*24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("TrimAll = %d, %v", n, err)
	}

	full = false
	caches, err = OpenAll(mount, nil)
	if err != nil || caches.Turbo == nil || caches.Nx == nil {
		t.Fatalf("OpenAll once there is room = %+v, %v", caches, err)
	}
	upload(t, caches.Turbo, taskKey, []byte("outputs"), nil)
}

func truncate(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
}

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after -= len(p); w.after < 0 {
		return 0, errors.New("the client hung up")
	}

	return len(p), nil
}

func TestAClientThatHangsUpKeepsTheArchive(t *testing.T) {
	root := t.TempDir()
	a := openArchivesAt(t, root)
	data := bytes.Repeat([]byte("x"), 3*copyChunk)
	upload(t, a, taskKey, data, nil)
	ar, err := a.Open(taskKey)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	if n, err := ar.WriteTo(&failingWriter{after: copyChunk}); err == nil || errors.Is(err, ErrCorrupt) || n != copyChunk {
		t.Fatalf("WriteTo = %d, %v", n, err)
	}
	if _, got, err := download(a, taskKey); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the next download = %d bytes, %v", len(got), err)
	}
	if a.Failed() {
		t.Fatal("a client's error counted against the disk")
	}
}

func TestAnUploadThatDoesNotFitIsRefusedBeforeItIsWritten(t *testing.T) {
	root := t.TempDir()
	free := int64(spaceReserve + 3*headerSize + 3000)
	a, err := OpenArchives(root, nil, func() (int64, error) { return free, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.NewWriter(taskKey, 3*headerSize+3000, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("an upload of all that is free = %v", err)
	}
	if _, err := a.NewWriter(taskKey, math.MaxInt64, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("an upload of %d bytes = %v", int64(math.MaxInt64), err)
	}

	// Two uploads of 1000 bytes fit with their details, and are counted while they are on their way.
	first, err := a.NewWriter("first", 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.NewWriter("second", 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.NewWriter("third", 1001, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a third upload that does not fit beside them = %v", err)
	}
	// What an upload has written is the disk's to count.
	if _, err := first.Write(make([]byte, 600)); err != nil {
		t.Fatal(err)
	}
	free -= 600
	if _, err := a.NewWriter("third", 1001, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a third upload after 600 bytes of the first = %v", err)
	}
	second.Abort()
	// The first upload's 600 written bytes are counted once, by the disk: all the room the second gave back is there.
	third, err := a.NewWriter("third", headerSize+2000, nil)
	if err != nil {
		t.Fatalf("a third upload of all the room there is once the second gave up = %v", err)
	}
	if _, err := a.NewWriter("fourth", 1, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a fourth upload beside it = %v", err)
	}
	third.Abort()
	if _, err := first.Write(make([]byte, 400)); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if a.pending != 0 {
		t.Fatalf("%d bytes are still counted as on their way", a.pending)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ keeps %d files", len(entries))
	}

	failing := errors.New("statfs: input/output error")
	a.free = func() (int64, error) { return 0, fmt.Errorf("%w: %w", failing, syscall.EIO) }
	if _, err := a.NewWriter(taskKey, 1, nil); !errors.Is(err, ErrDiskFailed) || !a.Failed() {
		t.Fatalf("an upload to a disk that cannot be read = %v, failed %t", err, a.Failed())
	}
}

func TestTheDiskAsksItsFileSystemForRoom(t *testing.T) {
	root := t.TempDir()
	free, err := freeBytes(root)
	if err != nil || free <= 0 {
		t.Fatalf("freeBytes = %d, %v", free, err)
	}
	if _, err := freeBytes(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a folder that is not there has free bytes")
	}
	a := openArchivesAt(t, root)
	if _, err := a.NewWriter(taskKey, free, nil); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("an upload of every free byte = %v", err)
	}
}

func TestOpenArchivesRefusesAFolderAnEarlierJobReplaced(t *testing.T) {
	for _, name := range []string{".", "archives", "tmp", "archives/00", "archives/ff"} {
		for _, what := range []string{"link", "pipe", "file"} {
			t.Run(what+" as "+name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "turbo")
				openArchivesAt(t, root)
				dir, unchanged := outside(t)
				at := filepath.Join(root, name)
				if err := os.RemoveAll(at); err != nil {
					t.Fatal(err)
				}
				plant(t, what, at, dir)

				err := within(t, func() error {
					_, err := OpenArchives(root, nil, nil)
					return err
				})
				if !errors.Is(err, ErrContent) || errors.Is(err, ErrDiskFailed) {
					t.Fatalf("Open = %v", err)
				}
				unchanged()
			})
		}
	}
}

func TestWhatIsNotAFileUnderAnArchivesNameIsAMiss(t *testing.T) {
	for _, what := range []string{"link", "pipe", "folder"} {
		t.Run(what, func(t *testing.T) {
			root := t.TempDir()
			a := openArchivesAt(t, root)
			dir, unchanged := outside(t)
			p := archivePath(root, taskKey)
			plant(t, what, p, filepath.Join(dir, "shadow"))

			for name, read := range map[string]func() error{
				"Stat": func() error { _, err := stat(a, taskKey); return err },
				"Open": func() error { _, err := a.Open(taskKey); return err },
			} {
				if err := within(t, read); !errors.Is(err, ErrNotFound) {
					t.Fatalf("%s = %v", name, err)
				}
			}
			gone(t, p)
			unchanged()

			plant(t, what, p, filepath.Join(dir, "shadow"))
			upload(t, a, taskKey, []byte("the task's outputs"), nil)
			if _, got, err := download(a, taskKey); err != nil || string(got) != "the task's outputs" {
				t.Fatalf("download after an upload over it = %q, %v", got, err)
			}
			unchanged()
			// The folder went to tmp, where the next Open finds it and has the disk made again.
			_, err := OpenArchives(root, nil, nil)
			if moved := what == "folder"; errors.Is(err, ErrContent) != moved {
				t.Fatalf("the next Open = %v", err)
			}
		})
	}
}

func TestArchivesAreTrimmedByLastUse(t *testing.T) {
	mount := t.TempDir()
	caches, err := OpenAll(mount, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(mount, TurboDir)
	for _, key := range []string{"unused", "used", "fresh"} {
		upload(t, caches.Turbo, key, []byte(key), nil)
	}
	const day = 24 * time.Hour
	age(t, archivePath(root, "unused"), 31*day)
	age(t, archivePath(root, "used"), 31*day)
	if _, _, err := download(caches.Turbo, "used"); err != nil {
		t.Fatal(err)
	}
	if got := time.Since(mtime(t, archivePath(root, "used"))); got > time.Minute {
		t.Fatalf("a download left the archive %s old", got)
	}
	age(t, archivePath(root, "unused"), 31*day)
	if _, err := stat(caches.Turbo, "unused"); err != nil {
		t.Fatal(err)
	}
	if got := time.Since(mtime(t, archivePath(root, "unused"))); got < 30*day {
		t.Fatalf("Stat counted as a use: the archive is %s old", got)
	}

	blob := put(t, caches.Bazel, []byte("an old blob"))
	h := blob.HashString()
	age(t, filepath.Join(mount, BazelDir, "cas", h[:2], h), 31*day)
	plant(t, "pipe", filepath.Join(root, "archives", "00", "planted"), "")
	if err := os.WriteFile(filepath.Join(root, "tmp", "archives-left"), []byte("half an upload"), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := TrimAll(t.Context(), mount, time.Now().Add(-30*day))
	if err != nil || n != 3 {
		t.Fatalf("TrimAll = %d, %v; want the unused archive, the old blob and the pipe", n, err)
	}
	gone(t, archivePath(root, "unused"))
	gone(t, filepath.Join(root, "tmp", "archives-left"))
	for _, key := range []string{"used", "fresh"} {
		if _, got, err := download(caches.Turbo, key); err != nil || string(got) != key {
			t.Fatalf("%s after the trim = %q, %v", key, got, err)
		}
	}
	if has, err := caches.Bazel.Has(blob); err != nil || has {
		t.Fatalf("the old blob after the trim: %t, %v", has, err)
	}
}

func TestTrimAllOfADiskWithoutArchivesTrimsBazelsStore(t *testing.T) {
	mount := t.TempDir()
	s, err := Open(filepath.Join(mount, BazelDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := put(t, s, []byte("an old blob")).HashString()
	age(t, filepath.Join(mount, BazelDir, "cas", h[:2], h), 31*24*time.Hour)
	if n, err := TrimAll(t.Context(), mount, time.Now().Add(-30*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("TrimAll = %d, %v", n, err)
	}
	for _, dir := range []string{TurboDir, NxDir} {
		if _, err := os.Lstat(filepath.Join(mount, dir)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the trim made %s: %v", dir, err)
		}
	}
}

func TestOpenAllMakesTheStoresOfADiskThatHasOnlyBazels(t *testing.T) {
	mount := t.TempDir()
	s, err := Open(filepath.Join(mount, BazelDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	blob := put(t, s, []byte("stored by an agent before archives"))
	caches, err := OpenAll(mount, nil)
	if err != nil {
		t.Fatal(err)
	}
	if has, err := caches.Bazel.Has(blob); err != nil || !has {
		t.Fatalf("the blob stored before: %t, %v", has, err)
	}
	upload(t, caches.Turbo, taskKey, []byte("outputs"), nil)
	if _, err := os.Lstat(archivePath(filepath.Join(mount, TurboDir), taskKey)); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{BazelDir, TurboDir, NxDir} {
		t.Run("a link as "+dir, func(t *testing.T) {
			mount := t.TempDir()
			if _, err := OpenAll(mount, nil); err != nil {
				t.Fatal(err)
			}
			target, unchanged := outside(t)
			if err := os.RemoveAll(filepath.Join(mount, dir)); err != nil {
				t.Fatal(err)
			}
			plant(t, "link", filepath.Join(mount, dir), target)
			if _, err := OpenAll(mount, nil); !errors.Is(err, ErrContent) {
				t.Fatalf("OpenAll = %v", err)
			}
			unchanged()
		})
	}
}

// One disk holds both stores, so a failure either of them meets turns both off, and is told once.
func TestTheStoresOfADiskFailTogether(t *testing.T) {
	for _, first := range []string{"bazel", "turbo"} {
		t.Run(first+" meets it", func(t *testing.T) {
			var heard []error
			caches, err := OpenAll(t.TempDir(), func(err error) { heard = append(heard, err) })
			if err != nil {
				t.Fatal(err)
			}
			upload(t, caches.Turbo, taskKey, []byte("outputs"), nil)
			eio := func(p string) (fs.FileInfo, error) { return nil, ioError("stat", p, syscall.EIO) }
			if first == "bazel" {
				caches.Bazel.lstat = eio
				if _, err := caches.Bazel.Has(digest.Of([]byte("blob"))); !errors.Is(err, ErrDiskFailed) {
					t.Fatalf("Has = %v", err)
				}
			} else {
				caches.Turbo.lstat = eio
				if _, err := caches.Turbo.Open(taskKey); !errors.Is(err, ErrDiskFailed) {
					t.Fatalf("Open = %v", err)
				}
			}
			if !caches.Bazel.Failed() || !caches.Turbo.Failed() || !caches.Nx.Failed() || len(heard) != 1 {
				t.Fatalf("failed: bazel %t, turbo %t, nx %t, told %d times", caches.Bazel.Failed(), caches.Turbo.Failed(), caches.Nx.Failed(), len(heard))
			}
			_ = caches.Turbo.Fail(ioError("write", "x", syscall.EROFS))
			_ = caches.Bazel.Fail(ioError("write", "x", syscall.EIO))
			if len(heard) != 1 {
				t.Fatalf("told %d times", len(heard))
			}
		})
	}
}

func TestAFullDiskIsNotAFailedOne(t *testing.T) {
	a := openArchivesAt(t, t.TempDir())
	if err := a.Fail(ioError("write", "x", syscall.ENOSPC)); errors.Is(err, ErrDiskFailed) || !errors.Is(err, syscall.ENOSPC) || a.Failed() {
		t.Fatalf("a full disk = %v, failed %t", err, a.Failed())
	}
}
