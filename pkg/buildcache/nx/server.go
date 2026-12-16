// Package nx serves Nx's self-hosted remote cache API from the cache disk.
package nx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/loopback"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

// Nx before 24.1.1 stops the whole run on any answer it does not expect, and on a body that ends short of its length.
// So a read answers 200 with all of an archive, or 404, and a write 200, 409 or 403, the two refusals Nx passes over
// without a word.
const (
	cachePath = "/v1/cache"

	// Nx from 24.1.1 gives up on a download after 120 seconds without a byte, and Nx before it waits for as long as it
	// takes. A read that waits longer than this for the disk is a miss: the task runs.
	diskWait = 20 * time.Second

	headerTimeout  = 10 * time.Second
	idleTimeout    = 2 * time.Minute
	maxHeaderBytes = 16 << 10
	copyChunk      = 256 << 10
)

type Disk interface {
	Archives(ctx context.Context) (*store.Archives, error)
}

type Recorder interface {
	Hit()
	Miss()
	Read(n int64)
	Wrote(n int64)
}

type Server struct {
	disk     Disk
	stats    Recorder
	wait     time.Duration
	readOnly bool
}

// New serves disk's archives to the job's own processes, whatever token they name. readOnly says the job's disk is not
// saved: its uploads are refused.
func New(disk Disk, stats Recorder, readOnly bool) *Server {
	return &Server{disk: disk, stats: stats, wait: diskWait, readOnly: readOnly}
}

func (s *Server) HTTP() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+cachePath+"/{hash}", s.read)
	mux.HandleFunc("PUT "+cachePath+"/{hash}", s.put)

	return &http.Server{Handler: local(mux), ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes}
}

func local(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopback.Named(r) {
			answer(w, http.StatusForbidden, "only requests to "+loopback.Address+" or localhost are served")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func answer(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(message)))
	w.WriteHeader(code)
	_, _ = io.WriteString(w, message)
}

func (s *Server) archives(r *http.Request) (*store.Archives, error) {
	ctx, cancel := context.WithTimeout(r.Context(), s.wait)
	defer cancel()
	a, err := s.disk.Archives(ctx)
	if err == nil && a.Failed() {
		return nil, store.ErrDiskFailed
	}

	return a, err
}

// As with Bazel's calls, a store error that is neither the client's nor a full disk turns the cache off for the rest
// of the job.
func lose(a *store.Archives, err error) {
	if !errors.Is(err, store.ErrDiskFailed) {
		_ = a.Fail(fmt.Errorf("%w: %w", store.ErrDiskFailed, err))
	}
}

func (s *Server) miss(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.stats.Miss()
	}
	answer(w, http.StatusNotFound, "not in the cache")
}

// A HEAD asks only whether an archive is there, and is counted as neither a hit nor a miss.
func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if !store.ValidKey(hash) {
		s.miss(w, r)
		return
	}
	a, err := s.archives(r)
	if err != nil {
		s.miss(w, r)
		return
	}
	open := a.Open
	if r.Method == http.MethodHead {
		open = a.Peek
	}
	ar, err := open(hash)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			lose(a, err)
		}
		s.miss(w, r)
		return
	}
	defer ar.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(ar.Size, 10))
	if r.Method == http.MethodHead {
		return
	}
	// An archive is checked through before its first byte goes out. Verify has told the disk of a failure already.
	if err := ar.Verify(r.Context()); err != nil {
		if r.Context().Err() == nil {
			s.miss(w, r)
		}
		return
	}
	switch n, err := ar.WriteTo(w); {
	case err == nil:
		s.stats.Hit()
		s.stats.Read(n)
	// The client is gone.
	case !errors.Is(err, store.ErrCorrupt) && !errors.Is(err, store.ErrDiskFailed):
	// It changed on the disk after Verify, and nothing of it went out yet.
	case n == 0:
		s.miss(w, r)
	default:
		s.stats.Miss()
	}
}

// refuse answers an upload only once all of it has arrived: an answer that cuts it short can reach Nx as a broken
// connection, which stops a run before 24.1.1.
func refuse(w http.ResponseWriter, r *http.Request, code int, message string) {
	_, _ = io.Copy(io.Discard, r.Body)
	answer(w, code, message)
}

func (s *Server) put(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	switch {
	// The disk of a job that does not save it is thrown away, so the upload would only cost the task its time.
	case s.readOnly:
		refuse(w, r, http.StatusForbidden, "this job's cache is not saved")
	case !store.ValidKey(hash):
		refuse(w, r, http.StatusForbidden, store.ErrKey.Error())
	default:
		s.store(w, r, hash)
	}
}

func (s *Server) store(w http.ResponseWriter, r *http.Request, hash string) {
	a, err := s.archives(r)
	switch {
	case errors.Is(err, store.ErrNoSpace):
		refuse(w, r, http.StatusForbidden, store.ErrNoSpace.Error())
		return
	case err != nil:
		refuse(w, r, http.StatusForbidden, "the cache disk is not attached")
		return
	}
	if ar, err := a.Peek(hash); err == nil {
		ar.Close()
		refuse(w, r, http.StatusConflict, store.ErrExists.Error())
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		lose(a, err)
		refuse(w, r, http.StatusForbidden, store.ErrDiskFailed.Error())
		return
	}
	var up *store.ArchiveWriter
	// The upload's file and the room set aside for it are given up before the rest of it is taken in, which lasts as
	// long as the client takes to send it.
	failed := func(err error) {
		if up != nil {
			up.Abort()
		}
		switch {
		case errors.Is(err, store.ErrExists):
			refuse(w, r, http.StatusConflict, store.ErrExists.Error())
		case errors.Is(err, store.ErrNoSpace), errors.Is(err, syscall.ENOSPC):
			refuse(w, r, http.StatusForbidden, store.ErrNoSpace.Error())
		case errors.Is(err, store.ErrKey), errors.Is(err, store.ErrSize):
			refuse(w, r, http.StatusForbidden, err.Error())
		default:
			lose(a, err)
			refuse(w, r, http.StatusForbidden, store.ErrDiskFailed.Error())
		}
	}
	up, err = a.NewWriter(hash, r.ContentLength, nil)
	if err != nil {
		failed(err)
		return
	}
	defer up.Abort()
	var stored int64
	buf := make([]byte, copyChunk)
	for {
		n, readErr := r.Body.Read(buf)
		if n > 0 {
			if _, err := up.Write(buf[:n]); err != nil {
				failed(err)
				return
			}
			stored += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		// The body stopped before its end, and its client is most likely gone.
		if readErr != nil {
			up.Abort()
			answer(w, http.StatusForbidden, "the upload ended before its end")
			return
		}
	}
	if err := up.CommitNew(); err != nil {
		failed(err)
		return
	}
	s.stats.Wrote(stored)
	w.WriteHeader(http.StatusOK)
}
