// Package turbo serves Turborepo's remote cache API from the cache disk.
package turbo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	artifacts = "/v8/artifacts"

	loopback  = "127.0.0.1"
	localhost = "localhost"

	headerDuration  = "x-artifact-duration"
	headerTag       = "x-artifact-tag"
	headerSHA       = "x-artifact-sha"
	headerDirtyHash = "x-artifact-dirty-hash"

	// Turborepo gives a download 30 seconds. One that takes longer counts with it as the cache being down, and after
	// three it stops asking for a while; a late "not in the cache" costs one task's run.
	diskWait = 20 * time.Second

	headerTimeout  = 10 * time.Second
	idleTimeout    = 2 * time.Minute
	maxHeaderBytes = 16 << 10
	copyChunk      = 256 << 10
)

// kept are the headers of an upload that its downloads give back, with the most each may hold. Turborepo checks a
// signed archive against its tag, so a repository that signs gets only misses from a server that drops it.
var kept = []struct {
	name string
	max  int
}{{headerDuration, 20}, {headerTag, 600}, {headerSHA, 200}, {headerDirtyHash, 200}}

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

// New serves disk's archives to the job's own processes, whatever token and team they name. readOnly says the job's
// disk is not saved: Turborepo is told, and skips its uploads.
func New(disk Disk, stats Recorder, readOnly bool) *Server {
	return &Server{disk: disk, stats: stats, wait: diskWait, readOnly: readOnly}
}

// The batch lookup, POST /v8/artifacts, is not served: only dry runs use it, and they fall back to HEAD.
func (s *Server) HTTP() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+artifacts+"/status", s.status)
	mux.HandleFunc("POST "+artifacts+"/events", events)
	mux.HandleFunc("GET "+artifacts+"/{key}", s.read)
	mux.HandleFunc("PUT "+artifacts+"/{key}", s.put)
	mux.HandleFunc("OPTIONS "+artifacts+"/{key}", preflight)

	return &http.Server{Handler: local(mux), ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes}
}

// A web page that points its own name at 127.0.0.1 reaches the port, but its requests name its own site.
func local(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != loopback && !strings.EqualFold(host, localhost) {
			refuse(w, http.StatusForbidden, "forbidden", "only requests to "+loopback+" or "+localhost+" are served")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, code int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func refuse(w http.ResponseWriter, code int, name, message string) {
	reply(w, code, struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{name, message})
}

// The status call does not touch the disk: a job that restores nothing and stores nothing leaves it unmounted.
func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, struct {
		Status   string `json:"status"`
		ReadOnly bool   `json:"readOnly,omitempty"`
	}{"enabled", s.readOnly})
}

func events(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	reply(w, http.StatusOK, struct{}{})
}

// A repository can have Turborepo send one of these ahead of every request, and Turborepo then goes where a Location
// in the answer says. There is none: the request that follows comes here.
func preflight(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, User-Agent, "+headerDuration+", "+headerTag+", "+headerSHA+", "+headerDirtyHash)
	w.WriteHeader(http.StatusNoContent)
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

func wellFormed(value string, limit int) bool {
	if value == "" || len(value) > limit {
		return false
	}
	for _, c := range []byte(value) {
		if c < '!' || c > '~' {
			return false
		}
	}

	return true
}

func detailsOf(h http.Header) (map[string]string, bool) {
	details := map[string]string{}
	for _, k := range kept {
		values := h.Values(k.name)
		switch {
		case len(values) == 0:
			continue
		case len(values) > 1 || !wellFormed(values[0], k.max):
			return nil, false
		}
		details[k.name] = values[0]
	}
	// Turborepo fails a download whose duration is not a number.
	if d, ok := details[headerDuration]; ok {
		if _, err := strconv.ParseUint(d, 10, 64); err != nil {
			return nil, false
		}
	}

	return details, true
}

// describe puts an archive's size and details on a response. The details were read from the disk, which an earlier job
// may have written: false is for an archive with details no upload could have left.
func describe(h http.Header, info store.ArchiveInfo) bool {
	stored := http.Header{}
	for name, value := range info.Details {
		stored.Add(name, value)
	}
	details, ok := detailsOf(stored)
	if !ok {
		return false
	}
	for name, value := range details {
		h.Set(name, value)
	}
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(info.Size, 10))

	return true
}

// A read that fails, for whatever reason, answers "not in the cache": Turborepo then runs the task, where an error
// would count with it towards the cache being down.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.stats.Miss()
	}
	refuse(w, http.StatusNotFound, "not_found", "not in the cache")
}

// Dry runs ask with HEAD whether an archive is there. That is no use of it, and is counted as neither a hit nor a
// miss.
func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !store.ValidKey(key) {
		s.notFound(w, r)
		return
	}
	a, err := s.archives(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	open := a.Open
	if r.Method == http.MethodHead {
		open = a.Peek
	}
	ar, err := open(key)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			lose(a, err)
		}
		s.notFound(w, r)
		return
	}
	defer ar.Close()
	if !describe(w.Header(), ar.ArchiveInfo) {
		ar.Discard()
		s.notFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		return
	}
	switch n, err := ar.WriteTo(w); {
	case err == nil:
		s.stats.Hit()
		s.stats.Read(n)
	// The client is gone.
	case !errors.Is(err, store.ErrCorrupt) && !errors.Is(err, store.ErrDiskFailed):
	// An archive that fails its check before its first byte went out is a plain miss.
	case n == 0:
		for _, k := range kept {
			w.Header().Del(k.name)
		}
		s.notFound(w, r)
	// One that fails later ends short of its Content-Length, and the connection with it: to Turborepo that is a failed
	// download, and the task runs.
	default:
		s.stats.Miss()
	}
}

// reject answers an upload only once all of it has arrived. An answer that cuts an upload short can reach Turborepo
// as a broken connection, which counts with it towards the cache being down; a 4xx is one warning.
func reject(w http.ResponseWriter, r *http.Request, code int, name, message string) {
	_, _ = io.Copy(io.Discard, r.Body)
	refuse(w, code, name, message)
}

func (s *Server) put(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	details, ok := detailsOf(r.Header)
	switch {
	case !store.ValidKey(key):
		reject(w, r, http.StatusBadRequest, "bad_request", store.ErrKey.Error())
	case !ok:
		reject(w, r, http.StatusBadRequest, "bad_request", "an x-artifact header is not one Turborepo sends")
	default:
		s.store(w, r, key, details)
	}
}

// No failure of an upload answers 5xx: Turborepo sends those again, and counts them towards the cache being down.
func (s *Server) store(w http.ResponseWriter, r *http.Request, key string, details map[string]string) {
	a, err := s.archives(r)
	switch {
	case errors.Is(err, store.ErrNoSpace):
		reject(w, r, http.StatusRequestEntityTooLarge, "too_large", store.ErrNoSpace.Error())
		return
	case err != nil:
		reject(w, r, http.StatusPreconditionFailed, "cache_unavailable", "the cache disk is not attached")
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
		case errors.Is(err, store.ErrNoSpace), errors.Is(err, syscall.ENOSPC):
			reject(w, r, http.StatusRequestEntityTooLarge, "too_large", store.ErrNoSpace.Error())
		case errors.Is(err, store.ErrKey), errors.Is(err, store.ErrSize), errors.Is(err, store.ErrDetails):
			reject(w, r, http.StatusBadRequest, "bad_request", err.Error())
		default:
			lose(a, err)
			reject(w, r, http.StatusPreconditionFailed, "cache_unavailable", store.ErrDiskFailed.Error())
		}
	}
	// A Turborepo before 2.2 sends an upload in chunks and states no size: its ContentLength is -1.
	up, err = a.NewWriter(key, r.ContentLength, details)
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
		// The body stopped before its end. A client that is gone gets no answer, and one that is not is told.
		if readErr != nil {
			up.Abort()
			refuse(w, http.StatusBadRequest, "bad_request", "the upload ended before its end")
			return
		}
	}
	if err := up.Commit(); err != nil {
		failed(err)
		return
	}
	s.stats.Wrote(stored)
	reply(w, http.StatusAccepted, struct {
		URLs []string `json:"urls"`
	}{[]string{}})
}
