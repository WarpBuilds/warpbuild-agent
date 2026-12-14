//go:build linux || darwin

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

const secret = "root:$6$salt$hash:19000:0:99999:7:::\n"

var month = time.Now().Add(-30 * 24 * time.Hour)

// outside is a folder that is not the store's, as the VM's /etc is. Nothing in it may change.
func outside(t *testing.T) (dir string, unchanged func()) {
	t.Helper()
	dir = t.TempDir()
	for _, name := range []string{"shadow", "tmp/in-use", "00/shadow"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		age(t, p, 40*24*time.Hour)
	}
	before := tree(t, dir)

	return dir, func() {
		t.Helper()
		if after := tree(t, dir); !slices.Equal(after, before) {
			t.Fatalf("the folder outside the store changed: it holds\n%q\nand held\n%q", after, before)
		}
	}
}

func tree(t *testing.T, dir string) []string {
	t.Helper()
	var seen []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		line := p + " " + info.Mode().String()
		if !d.IsDir() {
			line += " " + info.ModTime().Format(time.RFC3339Nano)
		}
		seen = append(seen, line)

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return seen
}

// plant leaves at path what an earlier job, root in its VM, can leave under any name on the disk it saves.
func plant(t *testing.T, what, path, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var err error
	switch what {
	case "link":
		err = os.Symlink(target, path)
	case "pipe":
		err = syscall.Mkfifo(path, 0o600)
	case "file":
		err = os.WriteFile(path, nil, 0o600)
	case "folder":
		if err = os.Mkdir(path, 0o755); err == nil {
			err = os.WriteFile(filepath.Join(path, "inside"), nil, 0o600)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A pipe that is opened for reading never answers.
func within(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting on what an earlier job planted")
		return nil
	}
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is still there: %v", path, err)
	}
}

func TestOpenRefusesAFolderAnEarlierJobReplaced(t *testing.T) {
	for _, name := range []string{".", "ac", "cas", "tmp", "cas/00", "ac/ff"} {
		for _, what := range []string{"link", "pipe", "file"} {
			t.Run(what+" as "+name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "bazel")
				if _, err := Open(root, nil); err != nil {
					t.Fatal(err)
				}
				dir, unchanged := outside(t)
				at := filepath.Join(root, name)
				if err := os.RemoveAll(at); err != nil {
					t.Fatal(err)
				}
				plant(t, what, at, dir)

				err := within(t, func() error {
					_, err := Open(root, nil)
					return err
				})

				if !errors.Is(err, ErrContent) {
					t.Fatalf("Open = %v", err)
				}
				unchanged()
			})
		}
	}
}

func TestOpenTellsAFailingDiskFromWrongContent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "bazel")
	late := func(p string) (fs.FileInfo, error) { return nil, ioError("lstat", p, syscall.EIO) }
	if _, err := openWith(root, nil, late); !errors.Is(err, ErrDiskFailed) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("Open on a disk whose read failed = %v", err)
	}
	plant(t, "file", root, "")
	if _, err := Open(root, nil); !errors.Is(err, ErrContent) || errors.Is(err, ErrDiskFailed) {
		t.Fatalf("Open on wrong content = %v", err)
	}
}

// sized reports a folder as the size an earlier job wrote into its inode: ext4 takes any, and walks all of it.
type sized struct {
	fs.FileInfo
	size int64
}

func (s sized) Size() int64 { return s.size }

func TestOpenRefusesAFolderTooBigToBeTheStores(t *testing.T) {
	for _, name := range []string{".", "ac", "cas", "tmp", "cas/00", "ac/ff"} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "bazel")
			if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
				t.Fatal(err)
			}
			big := filepath.Join(root, name)
			lstat := func(p string) (fs.FileInfo, error) {
				info, err := os.Lstat(p)
				if err == nil && p == big {
					return sized{info, maxFolderSize + 1}, nil
				}
				return info, err
			}
			if _, err := openWith(root, nil, lstat); !errors.Is(err, ErrContent) || errors.Is(err, ErrDiskFailed) {
				t.Fatalf("Open with %s of %d bytes = %v", name, int64(maxFolderSize+1), err)
			}
			atLimit := func(p string) (fs.FileInfo, error) {
				info, err := os.Lstat(p)
				if err == nil && p == big {
					return sized{info, maxFolderSize}, nil
				}
				return info, err
			}
			if _, err := openWith(root, nil, atLimit); err != nil {
				t.Fatalf("Open with %s of %d bytes = %v", name, int64(maxFolderSize), err)
			}
		})
	}
}

func TestOpenSweepsWhatAStoppedServerLeft(t *testing.T) {
	root := t.TempDir()
	dir, unchanged := outside(t)
	tmp := filepath.Join(root, tmpDir)
	for i := range maxLeftovers {
		plant(t, "file", filepath.Join(tmp, fmt.Sprintf("cas-%d", i)), "")
	}
	if err := os.Remove(filepath.Join(tmp, "cas-0")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(tmp, "cas-1")); err != nil {
		t.Fatal(err)
	}
	plant(t, "link", filepath.Join(tmp, "link"), filepath.Join(dir, "shadow"))
	plant(t, "pipe", filepath.Join(tmp, "pipe"), "")

	err := within(t, func() error {
		_, err := Open(root, nil)
		return err
	})

	if err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Fatalf("tmp/ holds %d entries: %v", len(left), err)
	}
	unchanged()
}

func TestOpenRefusesATmpItCannotSweepInBoundedTime(t *testing.T) {
	t.Run("a folder in it", func(t *testing.T) {
		root := t.TempDir()
		plant(t, "folder", filepath.Join(root, tmpDir, "planted"), "")
		if _, err := Open(root, nil); !errors.Is(err, ErrContent) {
			t.Fatalf("Open = %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, tmpDir, "planted", "inside")); err != nil {
			t.Fatalf("Open went into the folder: %v", err)
		}
	})
	t.Run("more leftovers than a server leaves", func(t *testing.T) {
		root := t.TempDir()
		for i := range maxLeftovers + 1 {
			plant(t, "file", filepath.Join(root, tmpDir, fmt.Sprintf("cas-%d", i)), "")
		}
		if _, err := Open(root, nil); !errors.Is(err, ErrContent) {
			t.Fatalf("Open = %v", err)
		}
	})
}

func TestAFolderUnderAnEntrysNameIsMovedAsideForTheNextOpen(t *testing.T) {
	s, root := open(t)
	action := digest.Of([]byte("action"))
	plant(t, "folder", s.path(acDir, action), "")

	if _, err := s.GetAction(action); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAction = %v", err)
	}

	gone(t, s.path(acDir, action))
	moved, err := filepath.Glob(filepath.Join(root, tmpDir, "planted-*", "inside"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("the folder was emptied here, not moved into tmp: %v, %v", moved, err)
	}
	if err := s.PutAction(action, []byte("result")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root, nil); !errors.Is(err, ErrContent) {
		t.Fatalf("the next Open = %v; want the disk made again", err)
	}
}

func TestWhatIsNotAFileUnderAnEntrysNameIsAMiss(t *testing.T) {
	blob := digest.Digest{Hash: digest.Of([]byte("any")).Hash, Size: int64(len(secret))}
	action := digest.Of([]byte("action"))
	notFound := func(err error) error {
		if !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("answered %v", err)
		}
		return nil
	}
	calls := map[string]struct {
		kind string
		d    digest.Digest
		call func(s *Store) error
	}{
		"Missing": {casDir, blob, func(s *Store) error {
			if missing, err := s.Missing([]digest.Digest{blob}, true); err != nil || len(missing) != 1 {
				return fmt.Errorf("answered %v, %v", missing, err)
			}
			return nil
		}},
		"Get": {casDir, blob, func(s *Store) error {
			_, err := s.Get(blob)
			return notFound(err)
		}},
		"Open": {casDir, blob, func(s *Store) error {
			_, err := s.Open(blob)
			return notFound(err)
		}},
		"Touch": {casDir, blob, func(s *Store) error {
			s.Touch(blob)
			return nil
		}},
		"GetAction": {acDir, action, func(s *Store) error {
			_, err := s.GetAction(action)
			return notFound(err)
		}},
		"TouchAction": {acDir, action, func(s *Store) error {
			s.TouchAction(action)
			return nil
		}},
	}
	for name, tc := range calls {
		for _, what := range []string{"link", "pipe", "folder"} {
			t.Run(name+" of a "+what, func(t *testing.T) {
				s, _ := open(t)
				dir, unchanged := outside(t)
				plant(t, what, s.path(tc.kind, tc.d), filepath.Join(dir, "shadow"))

				if err := within(t, func() error { return tc.call(s) }); err != nil {
					t.Fatal(err)
				}

				gone(t, s.path(tc.kind, tc.d))
				unchanged()
				if s.Failed() {
					t.Fatal("one planted entry turned the cache off")
				}
			})
		}
	}
}

func TestAWriteReplacesWhatAnEarlierJobPlanted(t *testing.T) {
	for _, what := range []string{"link", "pipe", "folder"} {
		t.Run(what, func(t *testing.T) {
			s, _ := open(t)
			dir, unchanged := outside(t)
			batched, streamed, result := []byte("a batched blob"), []byte("a streamed blob"), []byte("a result")
			action := digest.Of([]byte("action"))
			for _, p := range []string{s.path(casDir, digest.Of(batched)), s.path(casDir, digest.Of(streamed)), s.path(acDir, action)} {
				plant(t, what, p, filepath.Join(dir, "shadow"))
			}

			err := within(t, func() error {
				if stored, err := s.Put(digest.Of(batched), batched); err != nil || !stored {
					return fmt.Errorf("Put = %v, %v", stored, err)
				}
				w, err := s.NewWriter(digest.Of(streamed))
				if err != nil {
					return err
				}
				if _, err := w.Write(streamed); err != nil {
					return err
				}
				if err := w.Commit(); err != nil {
					return fmt.Errorf("Commit = %w", err)
				}
				return s.PutAction(action, result)
			})

			if err != nil {
				t.Fatal(err)
			}
			for _, data := range [][]byte{batched, streamed} {
				if got, err := s.Get(digest.Of(data)); err != nil || string(got) != string(data) {
					t.Fatalf("Get = %q, %v", got, err)
				}
			}
			if got, err := s.GetAction(action); err != nil || string(got) != string(result) {
				t.Fatalf("GetAction = %q, %v", got, err)
			}
			unchanged()
			if s.Failed() {
				t.Fatal("one planted entry turned the cache off")
			}
		})
	}
}

func TestAnActionResultIsAtMostOneMessage(t *testing.T) {
	s, _ := open(t)
	action := digest.Of([]byte("action"))
	p := s.path(acDir, action)
	plant(t, "file", p, "")
	if err := os.Truncate(p, MaxActionSize+1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAction(action); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a result an earlier job made bigger than a message = %v", err)
	}
	gone(t, p)
	if err := s.PutAction(action, make([]byte, MaxActionSize+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("PutAction of more than a message = %v", err)
	}
	if err := s.PutAction(action, make([]byte, MaxActionSize)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetAction(action); err != nil || len(got) != MaxActionSize {
		t.Fatalf("GetAction = %d bytes, %v", len(got), err)
	}
}

func TestTrimRemovesWhatIsNotAnEntry(t *testing.T) {
	s, root := open(t)
	dir, unchanged := outside(t)
	fresh := s.path(casDir, put(t, s, []byte("fresh")))
	ahead := s.path(casDir, put(t, s, []byte("dated ten years ahead")))
	later := time.Now().Add(10 * 365 * 24 * time.Hour)
	if err := os.Chtimes(ahead, later, later); err != nil {
		t.Fatal(err)
	}
	planted := []string{"link", "pipe", "folder"}
	for _, what := range planted {
		plant(t, what, filepath.Join(filepath.Dir(fresh), what), filepath.Join(dir, "shadow"))
	}

	var n int64
	err := within(t, func() (err error) {
		n, err = Trim(t.Context(), root, month)
		return err
	})

	if err != nil || n != int64(len(planted)) {
		t.Fatalf("trim = %d, %v; want %d", n, err, len(planted))
	}
	for _, what := range planted {
		gone(t, filepath.Join(filepath.Dir(fresh), what))
	}
	unchanged()
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal(err)
	}
	if when := mtime(t, ahead); when.After(time.Now()) {
		t.Fatalf("an entry dated %s would never be trimmed", when.Format(time.DateOnly))
	}
}

func TestTrimFollowsNoFolderAnEarlierJobReplaced(t *testing.T) {
	for _, name := range []string{".", "ac", "cas", "cas/00"} {
		for _, what := range []string{"link", "pipe"} {
			t.Run(what+" as "+name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "bazel")
				if _, err := Open(root, nil); err != nil {
					t.Fatal(err)
				}
				dir, unchanged := outside(t)
				at := filepath.Join(root, name)
				if err := os.RemoveAll(at); err != nil {
					t.Fatal(err)
				}
				plant(t, what, at, dir)

				err := within(t, func() error {
					_, err := trim(t.Context(), root, month, 0, os.Lstat)
					return err
				})

				if !errors.Is(err, ErrContent) {
					t.Fatalf("trim = %v", err)
				}
				unchanged()
			})
		}
	}
}
