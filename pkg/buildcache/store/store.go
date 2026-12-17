package store

import (
	"bytes"
	"crypto/rand"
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
	ErrContent    = errors.New("the cache disk does not hold what the store left on it")
)

const (
	// BazelDir, TurboDir and NxDir are the stores' folders on a cache disk.
	BazelDir = "bazel"
	TurboDir = "turbo"
	NxDir    = "nx"

	acDir  = "ac"
	casDir = "cas"

	MaxBlobSize = 5 << 30
	// An action result travels in one gRPC message.
	MaxActionSize = 16 << 20

	tmpDir   = "tmp"
	prefixes = 256
	// A prefix folder of a full disk holds a megabyte or two of names. ext4 walks a folder to the size its inode
	// states, so one an earlier job made huge keeps every lookup under it in the kernel for a minute.
	maxFolderSize = 64 << 20
	// A stopped server leaves one file in tmp for each upload it had open.
	maxLeftovers = 4096

	TrimDays           = 30
	TrimDaysNearlyFull = 7
	TrimDaysFull       = 1
	// Touching only stale entries saves a metadata write on most hits; it stays far under TrimDaysFull so a trim keeps what a job used.
	touchAge = time.Hour
)

// health is one cache disk's: the stores on it share it, so once one of them sees the disk fail, all have lost it.
type health struct {
	failed func(error)
	lost   atomic.Bool
}

// base is a store's folder on the disk: its uploads in tmp, and its entries in 256 prefix folders under each of its
// kinds.
type base struct {
	*health
	root  string
	lstat func(string) (fs.FileInfo, error)
}

type Store struct {
	base
	readFile func(string) ([]byte, error)
}

// Caches are the stores on one cache disk. Turbo and Nx are nil on a disk with no room for their folders.
type Caches struct {
	Bazel *Store
	Turbo *Archives
	Nx    *Archives
}

// A test's stand-in for a disk with no room for a folder.
var mkdirAll = os.MkdirAll

var bazelKinds = []string{acDir, casDir}

// An earlier job of the repository had root in its VM, so the disk can hold anything under the store's names: a link,
// a pipe, a device. Nothing is opened, read or removed through a name before lstat calls it a folder or a file, and
// nothing is done here whose time that job could choose: a caller of Open makes such a disk again instead.
func Open(root string, failed func(error)) (*Store, error) {
	return openWith(root, failed, os.Lstat)
}

// OpenAll opens every store of the disk mounted at mount, making the ones it does not have yet.
func OpenAll(mount string, failed func(error)) (*Caches, error) {
	disk := &health{failed: failed}
	bazel, err := openStore(filepath.Join(mount, BazelDir), disk, os.Lstat)
	if err != nil {
		return nil, err
	}
	held := &reserved{}
	turbo, err := openTool(filepath.Join(mount, TurboDir), disk, held)
	if err != nil {
		return nil, err
	}
	nx, err := openTool(filepath.Join(mount, NxDir), disk, held)
	if err != nil {
		return nil, err
	}

	return &Caches{Bazel: bazel, Turbo: turbo, Nx: nx}, nil
}

// A disk that filled up before it had a tool's folders has no room to make them. That is no reason to make the disk
// again: the other stores are served, and the tool's is off until a job that saves has trimmed the disk.
func openTool(root string, disk *health, held *reserved) (*Archives, error) {
	a, err := openArchives(root, disk, held, os.Lstat)
	if errors.Is(err, syscall.ENOSPC) {
		return nil, nil
	}

	return a, err
}

func openWith(root string, failed func(error), lstat func(string) (fs.FileInfo, error)) (*Store, error) {
	return openStore(root, &health{failed: failed}, lstat)
}

func openStore(root string, disk *health, lstat func(string) (fs.FileInfo, error)) (*Store, error) {
	if err := prepare(root, bazelKinds, lstat); err != nil {
		return nil, failure(err)
	}

	return &Store{base: base{health: disk, root: root, lstat: lstat}, readFile: os.ReadFile}, nil
}

func prepare(root string, kinds []string, lstat func(string) (fs.FileInfo, error)) error {
	for _, dir := range append([]string{"", tmpDir}, kinds...) {
		if err := folder(lstat, filepath.Join(root, dir), true); err != nil {
			return err
		}
	}
	if err := sweep(filepath.Join(root, tmpDir), lstat); err != nil {
		return err
	}
	for _, kind := range kinds {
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
		return mkdirAll(path, 0o755)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%w: %s is not a folder", ErrContent, path)
	case info.Size() > maxFolderSize:
		return fmt.Errorf("%w: %s is a folder of %d bytes", ErrContent, path, info.Size())
	}

	return nil
}

// sweep removes what a stopped server left of its uploads. A folder in tmp is one that was moved out of an entry's
// way, or one an earlier job planted: removing it could take as long as that job cared to make it.
func sweep(tmp string, lstat func(string) (fs.FileInfo, error)) error {
	f, err := os.Open(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	names, err := f.Readdirnames(maxLeftovers + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(names) > maxLeftovers {
		return fmt.Errorf("%w: %s holds more than %d leftovers", ErrContent, tmp, maxLeftovers)
	}
	for _, name := range names {
		p := filepath.Join(tmp, name)
		info, err := lstat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("%w: %s is a folder", ErrContent, p)
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	}

	return nil
}

// moveAside takes a folder out from under a name in one step. Open then finds it in tmp, and its caller makes the
// disk again.
func moveAside(dir, tmp string) error {
	return os.Rename(dir, filepath.Join(tmp, "planted-"+rand.Text()))
}

func diskFailed(err error) bool { return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) }

func failure(err error) error {
	if diskFailed(err) {
		return fmt.Errorf("%w: %w", ErrDiskFailed, err)
	}

	return err
}

func (s *health) Fail(err error) error {
	err = failure(err)
	if errors.Is(err, ErrDiskFailed) && s.lost.CompareAndSwap(false, true) && s.failed != nil {
		s.failed(err)
	}

	return err
}

func (s *health) Failed() bool { return s.lost.Load() }

func (s *Store) path(kind string, d digest.Digest) string {
	h := d.HashString()

	return filepath.Join(s.root, kind, h[:2], h)
}

func (s *base) touch(path string, info fs.FileInfo) {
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
func (s *base) entry(path string) (fs.FileInfo, error) {
	info, err := s.lstat(path)
	if err = s.Fail(err); errors.Is(err, ErrDiskFailed) {
		return nil, err
	}
	if err != nil {
		return nil, ErrNotFound
	}
	if !info.Mode().IsRegular() {
		s.discard(path, info)
		return nil, ErrNotFound
	}

	return info, nil
}

func (s *base) discard(path string, info fs.FileInfo) {
	if info.IsDir() {
		_ = s.Fail(moveAside(path, filepath.Join(s.root, tmpDir)))
		return
	}
	_ = s.Fail(os.Remove(path))
}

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

func (s *Store) Remove(d digest.Digest) { _ = s.Fail(os.Remove(s.path(casDir, d))) }

func (s *base) place(tmp, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return s.Fail(err)
	}
	// A rename replaces a file, a link or a pipe under the name, but not a folder.
	if info, err := s.lstat(dst); err == nil && info.IsDir() {
		s.discard(dst, info)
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

	return s.place(f.Name(), s.path(kind, d))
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
	if err := w.s.place(w.f.Name(), w.s.path(casDir, w.d)); err != nil {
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
		s.discard(p, info)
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
