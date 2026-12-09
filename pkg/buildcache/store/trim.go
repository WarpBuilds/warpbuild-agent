package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

const (
	readBatch = 256
	prefixes  = 256
)

// Walking a lazy disk is slow; a random start lets trims cut short by ctx cover the cache over many jobs.
func Trim(ctx context.Context, root string, cutoff time.Time) (deleted int64, err error) {
	return trim(ctx, root, cutoff, rand.IntN(prefixes), os.Lstat)
}

func trim(ctx context.Context, root string, cutoff time.Time, start int, lstat func(string) (fs.FileInfo, error)) (int64, error) {
	if err := os.RemoveAll(filepath.Join(root, tmpDir)); err != nil {
		return 0, failure(err)
	}
	var deleted int64
	for i := range prefixes {
		prefix := fmt.Sprintf("%02x", (start+i)%prefixes)
		for _, kind := range []string{acDir, casDir} {
			n, err := trimDir(ctx, filepath.Join(root, kind, prefix), cutoff, lstat)
			deleted += n
			if err != nil {
				return deleted, err
			}
		}
	}

	return deleted, nil
}

func trimDir(ctx context.Context, dir string, cutoff time.Time, lstat func(string) (fs.FileInfo, error)) (int64, error) {
	f, err := os.Open(dir)
	if err != nil {
		if diskFailed(err) {
			return 0, failure(err)
		}
		return 0, ctx.Err()
	}
	defer f.Close()
	var deleted int64
	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		names, err := f.Readdirnames(readBatch)
		if errors.Is(err, io.EOF) {
			return deleted, nil
		}
		if err != nil {
			return deleted, failure(err)
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return deleted, err
			}
			p := filepath.Join(dir, name)
			info, err := lstat(p)
			if diskFailed(err) {
				return deleted, failure(err)
			}
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(p); diskFailed(err) {
				return deleted, failure(err)
			} else if err == nil {
				deleted++
			}
		}
	}
}
