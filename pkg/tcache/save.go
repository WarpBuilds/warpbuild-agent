package tcache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
	"github.com/warpbuilds/warpbuild-agent/pkg/redact"
)

const (
	twirpPrefix = "/twirp/github.actions.results.api.v1.CacheService/"

	// One entry is at most maxParts parts of partSize: 10 GB, the same limit as GitHub's cache.
	maxParts = 160
	partSize = 64 << 20
	// backendTimeout is the longest one call to backend-cache may take.
	backendTimeout = 30 * time.Second

	// backend-cache's code for "cache entry already exists".
	duplicateRequestCode = "FVE_002"
	// cacheMissCode is in backend-cache's answer when a key is not found.
	cacheMissCode = "NFE_001"
)

// entry is one save in progress. It lives in memory from CreateCacheEntry to FinalizeCacheEntryUpload.
type entry struct {
	key, version string
	upload       *proxy.S3ReserveCacheResponse

	mu    sync.Mutex
	parts map[int]string // part number -> ETag
	sizes map[int]int64  // part number -> bytes stored
	// complete is set when the client says every block is sent: its block list, or the one PUT
	// of a small file. Only then may a finalize commit the upload.
	complete bool

	// BuildKit sends 1 MiB blocks one after another. Storage needs parts of at least 5 MiB, so
	// they are collected here and sent as one part when partSize is reached.
	buf       bytes.Buffer
	nextBlock int
	nextPart  int

	// active is when the client last sent something for this upload, in Unix nanoseconds.
	active atomic.Int64
}

// An upload with no call from its client for this long is given up, so a new save of the same key
// can start. Without it, a save that failed half way would block its key until the VM is gone.
var uploadIdleAfter = 2 * time.Minute

func entryKey(key, version string) string { return key + "\x00" + version }

// clientHeader tells backend-cache that a call comes from this cache server, so its calls can be
// counted apart from the WarpCache actions'. The ready check's lookup says so, so its miss on every
// job is not counted as a cache miss.
const clientHeader = "X-WarpBuild-Transparent-Cache"

type readyCheckKey struct{}

// callBackend calls backend-cache the same way pkg/proxy does.
func (s *server) callBackend(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	u, err := url.JoinPath(s.opts.CacheBackendHost, "/v1/cache", path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, backendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.opts.AuthToken)
	req.Header.Set(clientHeader, "1")
	if ctx.Value(readyCheckKey{}) != nil {
		req.Header.Set(clientHeader, "ready-check")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &backendError{path: path, status: resp.StatusCode, body: string(data)}
	}
	return json.Unmarshal(data, out)
}

// backendError is a reply from backend-cache with a failure status.
type backendError struct {
	path   string
	status int
	body   string
}

func (e *backendError) Error() string {
	return fmt.Sprintf("backend-cache %s failed with status %d: %s", e.path, e.status, e.body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// Texts for the job log. They say that the cache is WarpBuild's and what happened, and leave the
// answers of backend-cache and storage to the agent's own log.
const (
	textNotSaved    = "WarpBuild cache: could not save this entry. The cache service did not answer."
	textNoStorage   = "WarpBuild cache: could not save this entry. This runner's cache storage is not supported."
	textInterrupted = "WarpBuild cache: this upload was interrupted and was not saved."
	textIncomplete  = "WarpBuild cache: this upload is not complete and was not saved."
	textRefused     = "WarpBuild cache: storage refused this entry and it was not saved."
	textTooLarge    = "WarpBuild cache: this entry is over the 10 GB limit and was not saved."
	textUnsupported = "WarpBuild cache: this cache client is not supported, and the entry was not saved."
	textUnreadable  = "WarpBuild cache: the request could not be read."
	// BuildKit fails the whole build when a cache save fails, unless it is told not to.
	textBuildKit = " To keep the build going when a cache save fails, add ignore-error=true to cache-to."
)

// twirpError answers a cache call with an error. text is for the job log, err for the agent's log.
// The clients print "msg", and BuildKit prints "message".
func twirpError(w http.ResponseWriter, r *http.Request, status int, code, text string, err error) {
	log.Logger().Errorf("transparent cache: %s: %v", code, err)
	if strings.Contains(r.UserAgent(), "buildkit") && code != "already_exists" {
		text += textBuildKit
	}
	body := map[string]string{"code": code, "msg": text}
	// BuildKit takes an already_exists answer by its code. It gets no message, as before.
	if code != "already_exists" {
		body["message"] = text
	}
	writeJSON(w, status, body)
}

var (
	// errOverLimit is an upload that is larger than one entry may be.
	errOverLimit = errors.New("over the limit")
	// errUnsupported is an upload in a shape that only an unknown client sends.
	errUnsupported = errors.New("not supported")
)

type twirpRequest struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	// SizeBytes is the size of the whole file, sent with a finalize: a number from BuildKit, a
	// string from actions/cache.
	SizeBytes json.RawMessage `json:"size_bytes"`
}

// createEntry handles CreateCacheEntry: reserve the upload at backend-cache and hand the client
// an upload address on this server.
func (s *server) createEntry(w http.ResponseWriter, r *http.Request) {
	var req twirpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		twirpError(w, r, http.StatusBadRequest, "malformed", textUnreadable, err)
		return
	}

	// A finalize names its upload by key and version only, so one key can have one upload at a
	// time. A second one, as from two Docker builds that export the same layer, is told the key
	// exists: the first upload stores it.
	if id, running := s.entryIDs.Load(entryKey(req.Key, req.Version)); running {
		v, ok := s.entries.Load(id)
		if ok && time.Since(time.Unix(0, v.(*entry).active.Load())) < uploadIdleAfter {
			twirpError(w, r, http.StatusConflict, "already_exists", "an upload for this key is already running", fmt.Errorf("an upload for key %q is already running", req.Key))
			return
		}
		// The earlier upload was given up. Its parts are left to storage's own clean-up.
		s.entries.Delete(id)
		s.entryIDs.Delete(entryKey(req.Key, req.Version))
	}
	// An upload that its client gave up long ago still holds the blocks it had collected, up to
	// one part of them. Each new save drops those, so a job with many saves does not pile them up.
	s.entries.Range(func(id, v any) bool {
		if e := v.(*entry); time.Since(time.Unix(0, e.active.Load())) > 5*uploadIdleAfter {
			s.entries.Delete(id)
			s.entryIDs.CompareAndDelete(entryKey(e.key, e.version), id)
		}
		return true
	})

	var res proxy.ReserveCacheResponse
	err := s.callBackend(r.Context(), "/reserve", proxy.ReserveCacheRequest{
		CacheKey:       req.Key,
		CacheVersion:   req.Version,
		NumberOfChunks: maxParts,
		ContentType:    "application/octet-stream",
	}, &res)
	if err != nil {
		// A saved key must be already_exists, not ok:false: BuildKit loops on a refused save.
		if strings.Contains(err.Error(), duplicateRequestCode) {
			twirpError(w, r, http.StatusConflict, "already_exists", "this key is already saved", err)
			return
		}
		twirpError(w, r, http.StatusInternalServerError, "internal", textNotSaved, err)
		return
	}
	if res.S3 == nil || len(res.S3.PreSignedURLs) == 0 {
		twirpError(w, r, http.StatusInternalServerError, "internal", textNoStorage, fmt.Errorf("storage provider %q is not supported", res.Provider))
		return
	}

	idBytes := make([]byte, 16)
	rand.Read(idBytes)
	id := hex.EncodeToString(idBytes)

	if _, running := s.entryIDs.LoadOrStore(entryKey(req.Key, req.Version), id); running {
		twirpError(w, r, http.StatusConflict, "already_exists", "an upload for this key is already running", fmt.Errorf("an upload for key %q is already running", req.Key))
		return
	}
	e := &entry{key: req.Key, version: req.Version, upload: res.S3, parts: map[int]string{}, sizes: map[int]int64{}, nextPart: 1}
	e.active.Store(time.Now().UnixNano())
	s.entries.Store(id, e)

	// The Azure SDK in both clients accepts this shape: an Azurite-style path and a sig.
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"signed_upload_url": "http://" + r.Host + "/devstoreaccount1/upload/" + id + "?sig=" + id,
		"message":           "",
	})
}

// upload handles the file PUTs from the Azure SDK.
func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	v, ok := s.entries.Load(id)
	if !ok {
		http.Error(w, textInterrupted, http.StatusNotFound)
		return
	}
	e := v.(*entry)
	e.active.Store(time.Now().UnixNano())
	defer func() { e.active.Store(time.Now().UnixNano()) }()

	var err error
	q := r.URL.Query()
	switch q.Get("comp") {
	case "blocklist":
		// The parts are committed in FinalizeCacheEntryUpload.
		e.mu.Lock()
		e.complete = true
		e.mu.Unlock()
	case "block":
		// A "+" in the block id arrives as a space when the client does not escape it.
		var blockID []byte
		blockID, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(q.Get("blockid"), " ", "+"))
		switch {
		case err != nil:
		case len(blockID) == 48:
			// actions/cache: 36-char uuid + 12-digit index. Big blocks, many at once: each block
			// is one part and is streamed straight through.
			var index int
			if index, err = strconv.Atoi(string(blockID[36:])); err == nil {
				err = s.putPart(r.Context(), e, index+1, r.Body, r.ContentLength)
			}
		case len(blockID) == 64:
			// BuildKit: index is big-endian at bytes 16-19.
			err = s.addBlock(r.Context(), e, int(binary.BigEndian.Uint32(blockID[16:20])), r.Body, r.ContentLength)
		default:
			err = fmt.Errorf("%w: block id of %d bytes", errUnsupported, len(blockID))
		}
	case "":
		// The whole file in one PUT.
		if err = s.putPart(r.Context(), e, 1, r.Body, r.ContentLength); err == nil {
			e.mu.Lock()
			e.complete = true
			e.mu.Unlock()
		}
	default:
		err = fmt.Errorf("%w: comp=%s", errUnsupported, q.Get("comp"))
	}
	if err != nil {
		log.Logger().Errorf("transparent cache: upload failed: %v", err)
		// The client tries a 500 again, many times. An upload that can never work must not get one.
		switch {
		case errors.Is(err, errOverLimit):
			http.Error(w, textTooLarge, http.StatusRequestEntityTooLarge)
		case errors.Is(err, errUnsupported):
			http.Error(w, textUnsupported, http.StatusBadRequest)
		default:
			http.Error(w, textRefused, http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("x-ms-request-id", id)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// putPart streams one part to storage and records its ETag.
func (s *server) putPart(ctx context.Context, e *entry, part int, body io.Reader, size int64) error {
	etag, err := s.sendPart(ctx, e, part, body, size)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.parts[part], e.sizes[part] = etag, size
	e.mu.Unlock()
	return nil
}

func (s *server) sendPart(ctx context.Context, e *entry, part int, body io.Reader, size int64) (string, error) {
	if part < 1 || part > len(e.upload.PreSignedURLs) {
		return "", fmt.Errorf("%w: part %d of %d", errOverLimit, part, len(e.upload.PreSignedURLs))
	}
	if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, e.upload.PreSignedURLs[part-1], body)
	if err != nil {
		return "", redact.URLError(err)
	}
	req.ContentLength = size

	resp, err := s.client.Do(req)
	if err != nil {
		return "", redact.URLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("storage refused part %d with status %d: %s", part, resp.StatusCode, data)
	}
	return resp.Header.Get("ETag"), nil
}

// addBlock collects one small block. Blocks must come in order.
func (s *server) addBlock(ctx context.Context, e *entry, index int, body io.Reader, size int64) error {
	// A block is held in memory until its part is full. BuildKit sends 1 MiB blocks, with their size.
	if size < 0 || size > partSize {
		return fmt.Errorf("%w: a block of %d bytes", errUnsupported, size)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if index > e.nextBlock {
		return fmt.Errorf("%w: block %d came before block %d", errUnsupported, index, e.nextBlock)
	}
	if index == e.nextBlock {
		before := e.buf.Len()
		// A buffer that grows by itself ends up at twice a part. Past a quarter of a part it is
		// given the room of one part and one block at once, and does not grow again.
		if room := partSize + int(size); before > partSize/4 && e.buf.Cap() < room {
			e.buf.Grow(room - before)
		}
		if _, err := io.Copy(&e.buf, io.LimitReader(body, size)); err != nil {
			e.buf.Truncate(before)
			return err
		}
		e.nextBlock++
	}
	// Also for a retry of a block we already have: its first try may have failed in this step.
	return s.flushFullParts(ctx, e)
}

// flushFullParts sends the collected blocks as parts of exactly partSize, and keeps the rest.
// Storage wants every part but the last to be the same size. The caller holds e.mu.
func (s *server) flushFullParts(ctx context.Context, e *entry) error {
	for e.buf.Len() >= partSize {
		if err := s.flush(ctx, e, partSize); err != nil {
			return err
		}
	}
	return nil
}

// flush sends the first n collected bytes as the next part, trying up to 3 times. The caller holds e.mu.
func (s *server) flush(ctx context.Context, e *entry, n int) error {
	var etag string
	var err error
	for try := 1; try <= 3; try++ {
		if etag, err = s.sendPart(ctx, e, e.nextPart, bytes.NewReader(e.buf.Bytes()[:n]), int64(n)); err == nil {
			break
		}
		log.Logger().Warnf("transparent cache: part %d not stored, try %d: %v", e.nextPart, try, err)
		if ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return err
	}
	e.parts[e.nextPart], e.sizes[e.nextPart] = etag, int64(n)
	e.nextPart++
	e.buf.Next(n)
	return nil
}

// finalizeEntry handles FinalizeCacheEntryUpload: commit the parts at backend-cache.
func (s *server) finalizeEntry(w http.ResponseWriter, r *http.Request) {
	var req twirpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		twirpError(w, r, http.StatusBadRequest, "malformed", textUnreadable, err)
		return
	}
	id, ok := s.entryIDs.Load(entryKey(req.Key, req.Version))
	if !ok {
		twirpError(w, r, http.StatusNotFound, "not_found", textInterrupted, fmt.Errorf("no upload in progress for key %q", req.Key))
		return
	}
	v, ok := s.entries.Load(id)
	if !ok {
		// A second finalize for an upload that the first one has just finished.
		twirpError(w, r, http.StatusNotFound, "not_found", textInterrupted, fmt.Errorf("no upload in progress for key %q", req.Key))
		return
	}
	e := v.(*entry)

	e.mu.Lock()
	defer e.mu.Unlock()
	e.active.Store(time.Now().UnixNano())
	defer func() { e.active.Store(time.Now().UnixNano()) }()

	// A finalize names its upload by key only, so it can be the finalize of an earlier upload of
	// this key that was given up. Nothing is committed, or even flushed, before this upload's own
	// client has said that every block is sent.
	if !e.complete {
		twirpError(w, r, http.StatusPreconditionFailed, "failed_precondition", textIncomplete, fmt.Errorf("the upload for key %q is not complete", req.Key))
		return
	}

	err := s.flushFullParts(r.Context(), e)
	if err == nil && e.buf.Len() > 0 {
		err = s.flush(r.Context(), e, e.buf.Len())
	}
	if err != nil {
		twirpError(w, r, http.StatusInternalServerError, "internal", textRefused, err)
		return
	}

	// Commit only a whole file: parts 1 to n with none missing, and as many bytes as the client
	// says the file has. A file that is cut short must never become a cache entry.
	var parts []proxy.S3CompletedPart
	var stored int64
	for n := 1; n <= len(e.parts); n++ {
		etag, ok := e.parts[n]
		if !ok {
			twirpError(w, r, http.StatusPreconditionFailed, "failed_precondition", textIncomplete, fmt.Errorf("the upload for key %q has no part %d", req.Key, n))
			return
		}
		partNumber := int32(n)
		parts = append(parts, proxy.S3CompletedPart{ETag: &etag, PartNumber: &partNumber})
		stored += e.sizes[n]
	}
	if want := strings.Trim(string(req.SizeBytes), `"`); want != "" && want != "null" && want != strconv.FormatInt(stored, 10) {
		twirpError(w, r, http.StatusPreconditionFailed, "failed_precondition", textIncomplete, fmt.Errorf("the upload for key %q has %d bytes, the client sent %s", req.Key, stored, want))
		return
	}

	var res proxy.CommitCacheResponse
	if err := s.callBackend(r.Context(), "/commit", proxy.CommitCacheRequest{
		CacheKey:     e.key,
		CacheVersion: e.version,
		UploadKey:    e.upload.UploadKey,
		UploadID:     e.upload.UploadID,
		Parts:        parts,
		VCSType:      "github",
	}, &res); err != nil {
		twirpError(w, r, http.StatusInternalServerError, "internal", textNotSaved, err)
		return
	}

	s.entries.Delete(id)
	s.entryIDs.CompareAndDelete(entryKey(req.Key, req.Version), id)

	// The clients want entry_id as digits in a string.
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"entry_id": strconv.FormatInt(s.saved.Add(1), 10),
		"message":  "",
	})
}
