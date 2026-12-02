package store

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

const readBatch = 256

// Walking a lazy disk is slow; a random start lets trims cut short by ctx cover the cache over many jobs.
func Trim(ctx context.Context, root string, cutoff time.Time) (deleted int64, finished bool, err error) {
	return trim(ctx, root, cutoff, rand.IntN(256), os.Lstat)
}

func trim(ctx context.Context, root string, cutoff time.Time, start int, lstat func(string) (fs.FileInfo, error)) (int64, bool, error) {
	if err := os.RemoveAll(filepath.Join(root, tmpDir)); err != nil {
		return 0, false, failure(err)
	}
	var deleted int64
	for i := range 256 {
		prefix := fmt.Sprintf("%02x", (start+i)%256)
		for _, kind := range []string{AC, CAS} {
			n, ok, err := trimDir(ctx, filepath.Join(root, kind, prefix), cutoff, lstat)
			deleted += n
			if err != nil || !ok {
				return deleted, false, err
			}
		}
	}

	return deleted, true, nil
}

func failure(err error) error {
	if diskFailed(err) {
		return fmt.Errorf("%w: %w", ErrDiskFailed, err)
	}

	return err
}

func trimDir(ctx context.Context, dir string, cutoff time.Time, lstat func(string) (fs.FileInfo, error)) (int64, bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		if diskFailed(err) {
			return 0, false, failure(err)
		}
		return 0, ctx.Err() == nil, nil
	}
	defer f.Close()
	var deleted int64
	for {
		if ctx.Err() != nil {
			return deleted, false, nil
		}
		names, readErr := f.Readdirnames(readBatch)
		if diskFailed(readErr) {
			return deleted, false, failure(readErr)
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return deleted, false, nil
			}
			p := filepath.Join(dir, name)
			info, err := lstat(p)
			if diskFailed(err) {
				return deleted, false, failure(err)
			}
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(p); diskFailed(err) {
				return deleted, false, failure(err)
			} else if err == nil {
				deleted++
			}
		}
		if readErr != nil {
			return deleted, true, nil
		}
	}
}
