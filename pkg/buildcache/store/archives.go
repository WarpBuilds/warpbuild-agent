package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
)

var (
	ErrKey     = errors.New("not a cache key")
	ErrDetails = errors.New("the archive's details are too long")
	ErrSize    = errors.New("the archive is not of the size its upload stated")
	ErrNoSpace = errors.New("the archive does not fit on the cache disk")
	ErrCorrupt = errors.New("the archive is not what was stored")
	ErrExists  = errors.New("the key holds an archive already")
)

const (
	archiveDir = "archives"
	maxKey     = 128
	// An archive's file starts with its details, in a block of this size.
	headerSize = 4 << 10
	// What uploads leave free: the file system's own needs, and room for the other stores' small writes.
	spaceReserve = 256 << 20
	copyChunk    = 256 << 10
	// The end of an archive is sent only once all of it has matched its hash.
	heldBack = 64 << 10
)

var archiveKinds = []string{archiveDir}

// Archives holds one tool's archives under the tool's own keys, as Turborepo's cache holds a task's outputs. A key
// says nothing of an archive's bytes, so an archive is checked against the hash taken when it was stored.
type Archives struct {
	base
	*reserved
	free func() (int64, error)
}

// reserved is the room the uploads in flight on one disk have set aside. The archives of every tool on a disk share
// it, as they share the disk's health.
type reserved struct {
	mu sync.Mutex
	// pending is what the uploads in flight have yet to write of the sizes they stated.
	pending int64
}

type ArchiveInfo struct {
	// Details are the tool's own, stored with the archive and given back with it.
	Details map[string]string
	Size    int64
}

type archiveHeader struct {
	Details map[string]string `json:"details,omitempty"`
	SHA256  string            `json:"sha256"`
	Size    int64             `json:"size"`
}

// OpenArchives opens one tool's archives at root, as Open does Bazel's store. free reports the bytes that can still
// be written to root's disk; nil asks the disk.
func OpenArchives(root string, failed func(error), free func() (int64, error)) (*Archives, error) {
	a, err := openArchives(root, &health{failed: failed}, &reserved{}, os.Lstat)
	if err == nil && free != nil {
		a.free = free
	}

	return a, err
}

func openArchives(root string, disk *health, held *reserved, lstat func(string) (fs.FileInfo, error)) (*Archives, error) {
	if err := prepare(root, archiveKinds, lstat); err != nil {
		return nil, failure(err)
	}

	return &Archives{
		base:     base{health: disk, root: root, lstat: lstat},
		reserved: held,
		free:     func() (int64, error) { return freeBytes(root) },
	}, nil
}

// ValidKey reports whether key can name an archive. Turborepo's keys are 16 hex digits; other tools' are theirs to
// choose, so any short name of letters, digits, "-" and "_" is one.
func ValidKey(key string) bool {
	if key == "" || len(key) > maxKey {
		return false
	}
	for _, c := range []byte(key) {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-', c == '_':
		default:
			return false
		}
	}

	return true
}

// Keys do not spread over the prefix folders as digests do, so a key's folder comes from its hash.
func (a *Archives) path(key string) string {
	sum := sha256.Sum256([]byte(key))

	return filepath.Join(a.root, archiveDir, prefix(int(sum[0])), key)
}

func (h archiveHeader) block() ([]byte, error) {
	b, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(b) >= headerSize {
		return nil, ErrDetails
	}
	block := bytes.Repeat([]byte{' '}, headerSize)
	copy(block, b)
	block[headerSize-1] = '\n'

	return block, nil
}

func readHeader(block []byte) (h archiveHeader, sum [sha256.Size]byte, ok bool) {
	if json.Unmarshal(bytes.TrimRight(block, " \n"), &h) != nil || h.Size < 0 || len(h.SHA256) != hex.EncodedLen(len(sum)) {
		return h, sum, false
	}
	_, err := hex.Decode(sum[:], []byte(h.SHA256))

	return h, sum, err == nil
}

// Archive is a stored archive, open for reading.
type Archive struct {
	ArchiveInfo
	a    *Archives
	f    *os.File
	path string
	sum  [sha256.Size]byte
}

// As in Store, an entry is opened only once lstat calls it a file, and one that is not what Commit left is removed.
// Everything else is read from the opened file: an upload can put another under the key at any time.
func (a *Archives) load(key string, touch bool) (*Archive, error) {
	if !ValidKey(key) {
		return nil, ErrNotFound
	}
	p := a.path(key)
	if _, err := a.entry(p); err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, a.Fail(err)
	}
	r := &Archive{a: a, f: f, path: p}
	block := make([]byte, headerSize)
	info, err := f.Stat()
	if err == nil {
		_, err = f.ReadAt(block, 0)
	}
	h, sum, ok := readHeader(block)
	switch {
	case err != nil && !errors.Is(err, io.EOF):
		_ = f.Close()
		return nil, a.Fail(err)
	// A file with holes can state any size and take no room: its blocks must hold all of it.
	case err != nil || !ok || info.Size()-headerSize != h.Size || !allocated(info):
		r.Discard()
		_ = f.Close()
		return nil, ErrNotFound
	}
	if touch {
		a.touch(p, info)
	}
	r.ArchiveInfo, r.sum = ArchiveInfo{Size: h.Size, Details: h.Details}, sum

	return r, nil
}

func (a *Archives) Open(key string) (*Archive, error) { return a.load(key, true) }

// Peek opens an archive without counting as a use of it.
func (a *Archives) Peek(key string) (*Archive, error) { return a.load(key, false) }

func (r *Archive) Close() error { return r.f.Close() }

// Discard removes the archive, unless an upload has put another under its key since this one was opened.
func (r *Archive) Discard() {
	now, err := r.a.lstat(r.path)
	if r.a.Fail(err) != nil {
		return
	}
	if opened, err := r.f.Stat(); err == nil && os.SameFile(opened, now) {
		_ = r.a.Fail(os.Remove(r.path))
	}
}

// WriteTo sends the archive, holding its end back until all of it has matched the hash it was stored with. An archive
// that does not match is removed and ends short of Size, which no reader takes for a whole one.
func (r *Archive) WriteTo(w io.Writer) (sent int64, err error) {
	h := sha256.New()
	src := io.TeeReader(io.NewSectionReader(r.f, headerSize, r.Size), h)
	last := make([]byte, min(r.Size, heldBack))
	buf := make([]byte, copyChunk)
	for left := r.Size - int64(len(last)); left > 0; {
		n, err := io.ReadFull(src, buf[:min(int64(len(buf)), left)])
		if err != nil {
			return sent, r.unreadable(err)
		}
		m, err := w.Write(buf[:n])
		sent += int64(m)
		if err != nil {
			return sent, err
		}
		left -= int64(n)
	}
	if _, err := io.ReadFull(src, last); err != nil {
		return sent, r.unreadable(err)
	}
	if !bytes.Equal(h.Sum(nil), r.sum[:]) {
		r.Discard()
		return sent, ErrCorrupt
	}
	m, err := w.Write(last)

	return sent + int64(m), err
}

// Verify makes sure WriteTo does not end the archive short, for a reader that fails on a body cut short: it reads the
// archive through and checks it against the hash it was stored with, and removes one that does not match. WriteTo
// holds back the whole of an archive no longer than heldBack until it has matched, so that one is not read twice.
func (r *Archive) Verify(ctx context.Context) error {
	if r.Size <= heldBack {
		return nil
	}
	h := sha256.New()
	src := io.NewSectionReader(r.f, headerSize, r.Size)
	buf := make([]byte, copyChunk)
	var read int64
	for read < r.Size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		h.Write(buf[:n])
		read += int64(n)
		if errors.Is(err, io.EOF) && read < r.Size {
			return r.unreadable(io.ErrUnexpectedEOF)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return r.unreadable(err)
		}
	}
	if !bytes.Equal(h.Sum(nil), r.sum[:]) {
		r.Discard()
		return ErrCorrupt
	}

	return nil
}

func (r *Archive) unreadable(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		r.Discard()
		return ErrCorrupt
	}

	return r.a.Fail(fmt.Errorf("%w: %w", ErrDiskFailed, err))
}

// room is what uploads may still take of the disk, for a caller that holds mu. statfs has counted what was written,
// and pending is what is yet to be.
func (a *Archives) room() (int64, error) {
	free, err := a.free()
	if err != nil {
		return 0, a.Fail(err)
	}

	return free - a.pending - spaceReserve, nil
}

// reserve sets room aside for an upload's details, and for all of an upload that stated its size: one that does not
// fit is refused before any of it is written.
func (a *Archives) reserve(size int64) (owed int64, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	room, err := a.room()
	if err != nil {
		return 0, err
	}
	if size > room-headerSize {
		return 0, ErrNoSpace
	}
	a.pending += headerSize + size

	return headerSize + size, nil
}

// fits is for an upload that stated no size, and so has no room set aside.
func (a *Archives) fits(n int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	room, err := a.room()
	if err == nil && n > room {
		err = ErrNoSpace
	}

	return err
}

type ArchiveWriter struct {
	a    *Archives
	f    *os.File
	h    hash.Hash
	key  string
	head archiveHeader
	// sized says the upload stated its size, which head.Size then is.
	sized bool
	n     int64
	owed  int64
	done  bool
}

// NewWriter starts an upload, which replaces an archive the key already has. size is what the upload stated, and below
// zero when it stated none, as a Turborepo before 2.2 does: such an upload is refused once the disk has no room for
// more of it.
func (a *Archives) NewWriter(key string, size int64, details map[string]string) (*ArchiveWriter, error) {
	if !ValidKey(key) {
		return nil, ErrKey
	}
	w := &ArchiveWriter{a: a, h: sha256.New(), key: key, sized: size >= 0}
	w.head = archiveHeader{Size: max(size, 0), SHA256: hex.EncodeToString(make([]byte, sha256.Size)), Details: details}
	longest := w.head
	longest.Size = math.MaxInt64
	if _, err := longest.block(); err != nil {
		return nil, err
	}
	owed, err := a.reserve(w.head.Size)
	if err != nil {
		return nil, err
	}
	w.owed = owed
	f, err := os.CreateTemp(filepath.Join(a.root, tmpDir), archiveDir+"-")
	if err != nil {
		w.release(w.owed)
		return nil, a.Fail(err)
	}
	w.f = f
	// The details go in at Commit, once the hash is known.
	if _, err := f.Seek(headerSize, io.SeekStart); err != nil {
		w.Abort()
		return nil, a.Fail(err)
	}

	return w, nil
}

func (w *ArchiveWriter) release(n int64) {
	w.a.mu.Lock()
	w.a.pending -= n
	w.a.mu.Unlock()
	w.owed -= n
}

func (w *ArchiveWriter) Write(p []byte) (int, error) {
	switch {
	case !w.sized:
		if err := w.a.fits(int64(len(p))); err != nil {
			return 0, err
		}
	case int64(len(p)) > w.head.Size-w.n:
		return 0, fmt.Errorf("%w: more than %d bytes", ErrSize, w.head.Size)
	}
	n, err := w.f.Write(p)
	w.h.Write(p[:n])
	w.n += int64(n)
	if w.sized {
		w.release(int64(n))
	}

	return n, w.a.Fail(err)
}

// Commit stores the upload under its key, in place of an archive the key holds.
func (w *ArchiveWriter) Commit() error { return w.commit(w.a.place) }

// CommitNew stores the upload only under a key that holds no archive, and is ErrExists for one that does: Nx's cache
// never replaces what it holds.
func (w *ArchiveWriter) CommitNew() error { return w.commit(w.a.placeNew) }

func (w *ArchiveWriter) commit(place func(tmp, dst string) error) error {
	defer w.Abort()
	if w.sized && w.n != w.head.Size {
		return fmt.Errorf("%w: %d of %d bytes", ErrSize, w.n, w.head.Size)
	}
	w.head.Size = w.n
	w.head.SHA256 = hex.EncodeToString(w.h.Sum(nil))
	block, err := w.head.block()
	if err != nil {
		return err
	}
	if _, err := w.f.WriteAt(block, 0); err != nil {
		return w.a.Fail(err)
	}
	if err := w.f.Close(); err != nil {
		return w.a.Fail(err)
	}
	if err := place(w.f.Name(), w.a.path(w.key)); err != nil {
		return err
	}
	w.release(w.owed)
	w.done = true

	return nil
}

// placeNew links tmp in at dst only where no file is: a rename would replace one. As in place, whatever else an
// earlier job left under the name goes.
func (a *Archives) placeNew(tmp, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return a.Fail(err)
	}
	info, err := a.lstat(dst)
	switch {
	case err == nil && info.Mode().IsRegular():
		return ErrExists
	case err == nil:
		a.discard(dst, info)
	case !errors.Is(err, fs.ErrNotExist):
		return a.Fail(err)
	}
	if err := os.Link(tmp, dst); errors.Is(err, fs.ErrExist) {
		return ErrExists
	} else if err != nil {
		return a.Fail(err)
	}
	_ = a.Fail(os.Remove(tmp))

	return nil
}

func (w *ArchiveWriter) Abort() {
	if w.done {
		return
	}
	w.done = true
	w.release(w.owed)
	_ = w.f.Close()
	_ = os.Remove(w.f.Name())
}
