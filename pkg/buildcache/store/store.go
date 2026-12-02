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
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

var (
	ErrNotFound       = errors.New("not in the cache")
	ErrDigestMismatch = errors.New("data does not match its digest")
	ErrTooLarge       = errors.New("blob is too large")
	// A lazily fetched disk's reads fail once its read token expires, and ext4 may then go read-only.
	ErrDiskFailed = errors.New("the cache disk failed")
)

const (
	AC  = "ac"
	CAS = "cas"

	MaxBlobSize = 5 << 30

	tmpDir = "tmp"
	// Touching only stale entries saves a metadata write on most hits.
	touchAge = 24 * time.Hour
)

type Store struct {
	root     string
	now      func() time.Time
	stat     func(string) (fs.FileInfo, error)
	readFile func(string) ([]byte, error)
	failed   func(error)

	failOnce sync.Once
	lost     atomic.Bool
}

func Open(root string, failed func(error)) (*Store, error) {
	if err := os.RemoveAll(filepath.Join(root, tmpDir)); err != nil {
		return nil, err
	}
	for _, dir := range []string{AC, CAS, tmpDir} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			return nil, err
		}
	}

	return &Store{root: root, now: time.Now, stat: os.Stat, readFile: os.ReadFile, failed: failed}, nil
}

func diskFailed(err error) bool { return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) }

func (s *Store) Fail(err error) error {
	if !diskFailed(err) {
		return err
	}
	err = fmt.Errorf("%w: %w", ErrDiskFailed, err)
	s.failOnce.Do(func() {
		s.lost.Store(true)
		if s.failed != nil {
			s.failed(err)
		}
	})

	return err
}

func (s *Store) Failed() bool { return s.lost.Load() }

func (s *Store) path(kind string, d digest.Digest) string {
	h := d.HashString()

	return filepath.Join(s.root, kind, h[:2], h)
}

func (s *Store) touch(path string, info fs.FileInfo) {
	now := s.now()
	if now.Sub(info.ModTime()) >= touchAge {
		_ = s.Fail(os.Chtimes(path, now, now))
	}
}

func (s *Store) Touch(kind string, ds ...digest.Digest) {
	for _, d := range ds {
		if kind == CAS && d.IsEmpty() {
			continue
		}
		p := s.path(kind, d)
		info, err := s.stat(p)
		if err != nil {
			_ = s.Fail(err)
			continue
		}
		s.touch(p, info)
	}
}

func (s *Store) find(d digest.Digest) (string, fs.FileInfo, error) {
	p := s.path(CAS, d)
	info, err := s.stat(p)
	if err != nil {
		if err = s.Fail(err); errors.Is(err, ErrDiskFailed) {
			return p, nil, err
		}
		return p, nil, nil
	}
	if !info.Mode().IsRegular() || info.Size() != d.Size {
		return p, nil, nil
	}

	return p, info, nil
}

func (s *Store) Missing(ds []digest.Digest, touch bool) ([]digest.Digest, error) {
	var missing []digest.Digest
	for _, d := range ds {
		if d.IsEmpty() {
			continue
		}
		p, info, err := s.find(d)
		if err != nil {
			return nil, err
		}
		if info == nil {
			missing = append(missing, d)
			continue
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
	if info == nil {
		return nil, ErrNotFound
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

type emptyBlob struct{ *bytes.Reader }

func (emptyBlob) Close() error { return nil }

// The caller checks the hash and passes read errors to Fail.
func (s *Store) Open(d digest.Digest) (io.ReadSeekCloser, error) {
	if d.IsEmpty() {
		return emptyBlob{bytes.NewReader(nil)}, nil
	}
	p, info, err := s.find(d)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, ErrNotFound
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

func (s *Store) Remove(d digest.Digest) { _ = s.Fail(os.Remove(s.path(CAS, d))) }

func (s *Store) place(tmp, kind string, d digest.Digest) error {
	dst := s.path(kind, d)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return s.Fail(err)
	}

	return s.Fail(os.Rename(tmp, dst))
}

func (s *Store) Put(d digest.Digest, data []byte) (stored bool, err error) {
	if has, err := s.Has(d); has || err != nil {
		return false, err
	}
	w, err := s.NewWriter(d)
	if err != nil {
		return false, err
	}
	defer w.Abort()
	if _, err := w.Write(data); err != nil {
		return false, err
	}
	if err := w.Commit(); err != nil {
		return false, err
	}

	return true, nil
}

type Writer struct {
	s *Store
	d digest.Digest
	f *os.File
	h hash.Hash
	n int64
}

func (s *Store) NewWriter(d digest.Digest) (*Writer, error) {
	if d.Size > MaxBlobSize {
		return nil, ErrTooLarge
	}
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), "cas-")
	if err != nil {
		return nil, s.Fail(err)
	}

	return &Writer{s: s, d: d, f: f, h: sha256.New()}, nil
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.n+int64(len(p)) > w.d.Size {
		return 0, fmt.Errorf("%w: more than %d bytes", ErrDigestMismatch, w.d.Size)
	}
	n, err := w.f.Write(p)
	w.h.Write(p[:n])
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

	return w.s.place(w.f.Name(), CAS, w.d)
}

func (w *Writer) Abort() {
	_ = w.f.Close()
	_ = os.Remove(w.f.Name())
}

func (s *Store) GetAction(d digest.Digest) ([]byte, error) {
	b, err := s.readFile(s.path(AC, d))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}

	return b, s.Fail(err)
}

func (s *Store) PutAction(d digest.Digest, b []byte) error {
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), "ac-")
	if err != nil {
		return s.Fail(err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return s.Fail(err)
	}

	return s.place(f.Name(), AC, d)
}
