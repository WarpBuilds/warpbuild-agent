package store

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

const readBatch = 256

// A random start lets trims cut short by ctx cover the cache over many jobs.
func Trim(ctx context.Context, root string, cutoff time.Time) (deleted int64, err error) {
	return trim(ctx, root, cutoff, rand.IntN(prefixes), os.Lstat)
}

func trim(ctx context.Context, root string, cutoff time.Time, start int, lstat func(string) (fs.FileInfo, error)) (int64, error) {
	// As in Open, a name is opened only once lstat calls it a folder.
	tmp := filepath.Join(root, tmpDir)
	for _, dir := range []string{root, filepath.Join(root, acDir), filepath.Join(root, casDir), tmp} {
		if err := folder(os.Lstat, dir, false); err != nil {
			return 0, failure(err)
		}
	}
	// A folder in tmp stays for the next Open, which has the disk made again.
	if err := sweep(tmp, os.Lstat); diskFailed(err) {
		return 0, failure(err)
	}
	var deleted int64
	for i := range prefixes {
		for _, kind := range []string{acDir, casDir} {
			n, err := trimDir(ctx, filepath.Join(root, kind, prefix((start+i)%prefixes)), tmp, cutoff, lstat)
			deleted += n
			if err != nil {
				return deleted, err
			}
		}
	}

	return deleted, nil
}

func trimDir(ctx context.Context, dir, tmp string, cutoff time.Time, lstat func(string) (fs.FileInfo, error)) (int64, error) {
	if err := folder(os.Lstat, dir, false); err != nil {
		return 0, failure(err)
	}
	f, err := os.Open(dir)
	if err != nil {
		if diskFailed(err) {
			return 0, failure(err)
		}
		return 0, ctx.Err()
	}
	defer f.Close()
	now := time.Now()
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
			if err != nil {
				continue
			}
			switch {
			case info.IsDir():
				err = moveAside(p, tmp)
			case !info.Mode().IsRegular():
				err = os.Remove(p)
			case info.ModTime().After(now):
				// An entry dated after now would never be trimmed.
				if err := os.Chtimes(p, now, now); diskFailed(err) {
					return deleted, failure(err)
				}
				continue
			case info.ModTime().Before(cutoff):
				err = os.Remove(p)
			default:
				continue
			}
			if diskFailed(err) {
				return deleted, failure(err)
			} else if err == nil {
				deleted++
			}
		}
	}
}
