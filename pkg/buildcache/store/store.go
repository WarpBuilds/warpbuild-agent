package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

var (
	ErrNotFound       = errors.New("not in the cache")
	ErrDigestMismatch = errors.New("data does not match its digest")
	ErrTooLarge       = errors.New("blob is too large")
	// The disk's reads can fail while its saved layers are still being fetched, and ext4 may then go read-only.
	ErrDiskFailed = errors.New("the cache disk failed")
	ErrNotAFolder = errors.New("is not a folder")
)

const (
	acDir  = "ac"
	casDir = "cas"

	MaxBlobSize = 5 << 30
	// An action result travels in one gRPC message.
	MaxActionSize = 16 << 20

	tmpDir   = "tmp"
	prefixes = 256

	TrimDays           = 30
	TrimDaysNearlyFull = 7
	TrimDaysFull       = 1
	// Touching only stale entries saves a metadata write on most hits; it stays far under TrimDaysFull so a trim keeps what a job used.
	touchAge = time.Hour
)

type Store struct {
	root     string
	lstat    func(string) (fs.FileInfo, error)
	readFile func(string) ([]byte, error)
	failed   func(error)

	lost atomic.Bool
}

// An earlier job of the repository had root in its VM, so the disk can hold anything under the store's names: a link,
// a pipe, a device. Nothing is opened, read or removed through a name before lstat calls it a folder or a file.
func Open(root string, failed func(error)) (*Store, error) {
	return openWith(root, failed, os.Lstat)
}

func openWith(root string, failed func(error), lstat func(string) (fs.FileInfo, error)) (*Store, error) {
	if err := prepare(root, lstat); err != nil {
		return nil, failure(err)
	}

	return &Store{root: root, lstat: lstat, readFile: os.ReadFile, failed: failed}, nil
}

func prepare(root string, lstat func(string) (fs.FileInfo, error)) error {
	if err := folder(lstat, root, true); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(root, tmpDir)); err != nil {
		return err
	}
	for _, dir := range []string{acDir, casDir, tmpDir} {
		if err := folder(lstat, filepath.Join(root, dir), true); err != nil {
			return err
		}
	}
	for _, kind := range []string{acDir, casDir} {
		for i := range prefixes {
			if err := folder(lstat, filepath.Join(root, kind, prefix(i)), false); err != nil {
				return err
			}
		}
	}

	return nil
}

func prefix(i int) string { return fmt.Sprintf("%02x", i) }

func folder(lstat func(string) (fs.FileInfo, error), path string, create bool) error {
	info, err := lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && create:
		return os.MkdirAll(path, 0o755)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s %w", path, ErrNotAFolder)
	}

	return nil
}

func diskFailed(err error) bool { return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) }

func failure(err error) error {
	if diskFailed(err) {
		return fmt.Errorf("%w: %w", ErrDiskFailed, err)
	}

	return err
}

func (s *Store) Fail(err error) error {
	err = failure(err)
	if errors.Is(err, ErrDiskFailed) && s.lost.CompareAndSwap(false, true) && s.failed != nil {
		s.failed(err)
	}

	return err
}

func (s *Store) Failed() bool { return s.lost.Load() }

func (s *Store) path(kind string, d digest.Digest) string {
	h := d.HashString()

	return filepath.Join(s.root, kind, h[:2], h)
}

func (s *Store) touch(path string, info fs.FileInfo) {
	now := time.Now()
	if now.Sub(info.ModTime()) >= touchAge {
		_ = s.Fail(os.Chtimes(path, now, now))
	}
}

func (s *Store) touchEntry(kind string, d digest.Digest) {
	p := s.path(kind, d)
	if info, err := s.entry(p); err == nil {
		s.touch(p, info)
	}
}

func (s *Store) Touch(ds ...digest.Digest) {
	for _, d := range ds {
		if !d.IsEmpty() {
			s.touchEntry(casDir, d)
		}
	}
}

func (s *Store) TouchAction(d digest.Digest) { s.touchEntry(acDir, d) }

// It is only a cache: whatever else an earlier job left under an entry's name is removed.
func (s *Store) entry(path string) (fs.FileInfo, error) {
	info, err := s.lstat(path)
	if err = s.Fail(err); errors.Is(err, ErrDiskFailed) {
		return nil, err
	}
	if err != nil {
		return nil, ErrNotFound
	}
	if !info.Mode().IsRegular() {
		s.discard(path)
		return nil, ErrNotFound
	}

	return info, nil
}

func (s *Store) discard(path string) { _ = s.Fail(os.RemoveAll(path)) }

func (s *Store) find(d digest.Digest) (string, fs.FileInfo, error) {
	p := s.path(casDir, d)
	info, err := s.entry(p)
	if err == nil && info.Size() != d.Size {
		return p, nil, ErrNotFound
	}

	return p, info, err
}

func (s *Store) Missing(ds []digest.Digest, touch bool) ([]digest.Digest, error) {
	var missing []digest.Digest
	for _, d := range ds {
		if d.IsEmpty() {
			continue
		}
		p, info, err := s.find(d)
		if errors.Is(err, ErrNotFound) {
			missing = append(missing, d)
			continue
		}
		if err != nil {
			return nil, err
		}
		if touch {
			s.touch(p, info)
		}
	}

	return missing, nil
}

func (s *Store) Has(d digest.Digest) (bool, error) {
	missing, err := s.Missing([]digest.Digest{d}, true)

	return err == nil && len(missing) == 0, err
}

func (s *Store) Get(d digest.Digest) ([]byte, error) {
	if d.IsEmpty() {
		return []byte{}, nil
	}
	p, info, err := s.find(d)
	if err != nil {
		return nil, err
	}
	b, err := s.readFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, s.Fail(err)
	}
	if digest.Of(b) != d {
		s.Remove(d)
		return nil, ErrNotFound
	}
	s.touch(p, info)

	return b, nil
}

type ReadAtCloser interface {
	io.ReaderAt
	io.Closer
}

type emptyBlob struct{ *bytes.Reader }

func (emptyBlob) Close() error { return nil }

// The caller checks the hash and passes read errors to Fail.
func (s *Store) Open(d digest.Digest) (ReadAtCloser, error) {
	if d.IsEmpty() {
		return emptyBlob{bytes.NewReader(nil)}, nil
	}
	p, info, err := s.find(d)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, s.Fail(err)
	}
	s.touch(p, info)

	return f, nil
}

func (s *Store) Remove(d digest.Digest) { s.discard(s.path(casDir, d)) }

func (s *Store) place(tmp, kind string, d digest.Digest) error {
	dst := s.path(kind, d)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return s.Fail(err)
	}
	// A rename replaces a file, a link or a pipe under the name, but not a folder.
	if info, err := s.lstat(dst); err == nil && info.IsDir() {
		s.discard(dst)
	}

	return s.Fail(os.Rename(tmp, dst))
}

func (s *Store) writeFile(kind string, d digest.Digest, b []byte) (err error) {
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), kind+"-")
	if err != nil {
		return s.Fail(err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return s.Fail(err)
	}

	return s.place(f.Name(), kind, d)
}

func (s *Store) Put(d digest.Digest, data []byte) (stored bool, err error) {
	if has, err := s.Has(d); has || err != nil {
		return false, err
	}
	if d.Size > MaxBlobSize {
		return false, ErrTooLarge
	}
	if digest.Of(data) != d {
		return false, ErrDigestMismatch
	}
	if err := s.writeFile(casDir, d, data); err != nil {
		return false, err
	}

	return true, nil
}

type Writer struct {
	s    *Store
	d    digest.Digest
	f    *os.File
	h    hash.Hash
	tee  io.Writer
	n    int64
	done bool
}

func (s *Store) NewWriter(d digest.Digest) (*Writer, error) {
	if d.Size > MaxBlobSize {
		return nil, ErrTooLarge
	}
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), casDir+"-")
	if err != nil {
		return nil, s.Fail(err)
	}
	h := sha256.New()

	return &Writer{s: s, d: d, f: f, h: h, tee: io.MultiWriter(f, h)}, nil
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.n+int64(len(p)) > w.d.Size {
		return 0, fmt.Errorf("%w: more than %d bytes", ErrDigestMismatch, w.d.Size)
	}
	n, err := w.tee.Write(p)
	w.n += int64(n)

	return n, w.s.Fail(err)
}

func (w *Writer) Commit() error {
	defer w.Abort()
	if w.n != w.d.Size || !bytes.Equal(w.h.Sum(nil), w.d.Hash[:]) {
		return ErrDigestMismatch
	}
	if err := w.f.Close(); err != nil {
		return w.s.Fail(err)
	}
	if err := w.s.place(w.f.Name(), casDir, w.d); err != nil {
		return err
	}
	w.done = true

	return nil
}

func (w *Writer) Abort() {
	if w.done {
		return
	}
	w.done = true
	_ = w.f.Close()
	_ = os.Remove(w.f.Name())
}

func (s *Store) GetAction(d digest.Digest) ([]byte, error) {
	p := s.path(acDir, d)
	info, err := s.entry(p)
	if err != nil {
		return nil, err
	}
	if info.Size() > MaxActionSize {
		s.discard(p)
		return nil, ErrNotFound
	}
	b, err := s.readFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}

	return b, s.Fail(err)
}

func (s *Store) PutAction(d digest.Digest, b []byte) error {
	if len(b) > MaxActionSize {
		return ErrTooLarge
	}

	return s.writeFile(acDir, d, b)
}
