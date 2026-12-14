package tcache

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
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
	// Each part goes to storage as splitParts smaller parts sent at once: one connection to
	// storage carries about 30 MB/s, so one part at a time made a save about twice as slow as
	// GitHub's cache. Storage wants parts of at least 5 MiB.
	splitParts = 4
	smallPart  = partSize / splitParts
	// uploadBuffers is how many small parts may wait in memory for storage at once, for all
	// uploads together: 256 MiB.
	uploadBuffers = 16
	// minPart is the smallest part storage takes, but for the last part of a file.
	minPart = 5 << 20
	// maxBytes is the most one entry holds, and maxLinks the upload links a save asks for: enough
	// for maxBytes in parts of minPart.
	maxBytes = maxParts * partSize
	maxLinks = maxBytes / minPart
	// saveTries is how many times a save asks backend-cache before it gives up.
	saveTries = 3
	// After a call to backend-cache gets no answer in backendTimeout, the next calls for
	// backendDownFor are not made: each would hold its cache step as long again.
	backendDownFor = time.Minute

	// backend-cache's code for "cache entry already exists".
	duplicateRequestCode = "FVE_002"
	// cacheMissCode is in backend-cache's answer when a key is not found.
	cacheMissCode = "NFE_001"
)

// partTries is how many times a collected part is sent before the save is given up. partRetryWait
// is the wait after the first failed try; each try after it waits longer.
const partTries = 5

var partRetryWait = time.Second

// backendTimeout is the longest one call to backend-cache may take.
var backendTimeout = 30 * time.Second

// saveRetryWait is the wait before the second try of a save's call to backend-cache. Each try
// after it waits longer.
var saveRetryWait = time.Second

// entry is one save in progress. It lives in memory from CreateCacheEntry to FinalizeCacheEntryUpload.
type entry struct {
	key, version string
	upload       *proxy.S3ReserveCacheResponse
	// docker is a save from BuildKit. dropped is why a Docker save was given up, "" while it goes on.
	docker  bool
	dropped string

	mu    sync.Mutex
	parts map[int]string // part number -> ETag
	sizes map[int]int64  // part number -> bytes stored
	// complete is set when the client says every block is sent: its block list, or the one PUT
	// of a small file. Only then may a finalize commit the upload.
	complete bool

	// BuildKit sends 1 MiB blocks one after another. Storage needs parts of at least 5 MiB, so
	// they are collected here and sent as one part when smallPart is reached. The parts are sent
	// in the background, so BuildKit can go on with the next blocks.
	buf       bytes.Buffer
	nextBlock int
	nextPart  int
	sending   sync.WaitGroup
	// sendErr is the first part that failed in the background. Guarded by sentMu, not mu: the
	// background sends do not take mu.
	sentMu    sync.Mutex
	sendErr   error
	sentParts map[int]string
	sentSizes map[int]int64
	// spooled is the blocks of actions/cache that were written to disk and go to storage from
	// there, by the number of their first part. Guarded by sentMu.
	spooled map[int]spooledBlock
	// committing is set while a save that was answered early is committed in the background. A
	// new save never sweeps it away.
	committing atomic.Bool

	// sendSlots limits the parts of this upload that flush sends in the background at once, so
	// one Docker save does not take every buffer.
	sendSlots chan struct{}

	// blockSize is the size of the first block of actions/cache, set once when firstBlock is
	// closed. Every block but the last has this size. See layout.
	blockSize    int64
	firstBlock   chan struct{}
	setBlockSize sync.Once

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
	readyCheck := ctx.Value(readyCheckKey{}) != nil
	if !readyCheck && time.Now().UnixNano() < s.backendDown.Load() {
		return errBackendDown
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	u, err := url.JoinPath(s.opts.CacheBackendHost, "/v1/cache", path)
	if err != nil {
		return err
	}
	caller := ctx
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
	if readyCheck {
		req.Header.Set(clientHeader, "ready-check")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		// Only a call that waited its whole time: a refused or dropped connection fails at once
		// and is tried again, and a client that went away is not backend-cache.
		if ctx.Err() == context.DeadlineExceeded && !errors.Is(caller.Err(), context.Canceled) {
			s.backendDown.Store(time.Now().Add(backendDownFor).UnixNano())
		}
		return err
	}
	s.backendDown.Store(0)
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

// callBackendForSave calls backend-cache and tries again after an error that may pass: no answer,
// or a failure on backend-cache's side. Lookups use it too, within the time of one call.
func (s *server) callBackendForSave(ctx context.Context, path string, in, out any) error {
	var err error
	for try := 1; ; try++ {
		err = s.callBackend(ctx, path, in, out)
		var backendErr *backendError
		if err == nil || try == saveTries || ctx.Err() != nil || time.Now().UnixNano() < s.backendDown.Load() || (errors.As(err, &backendErr) && backendErr.status < 500) {
			return err
		}
		log.Logger().Warnf("transparent cache: backend-cache %s failed, try %d: %v", path, try, err)
		select {
		case <-time.After(time.Duration(try) * saveRetryWait):
		case <-ctx.Done():
			return err
		}
	}
}

// errBackendDown is the error of a call that is not made, see backendDownFor.
var errBackendDown = errors.New("backend-cache did not answer a moment ago")

// notSaved tells actions/cache that its save failed. An answer of 500 would make it ask 5 times,
// each time after the server's own tries; ok:false ends the step with a warning.
func notSaved(w http.ResponseWriter, err error) {
	log.Logger().Errorf("transparent cache: internal: %v", err)
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": textNotSaved})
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
	textSmallBlocks = "WarpBuild cache: upload blocks under 5 MiB are not supported, and the entry was not saved. Use a larger CACHE_UPLOAD_CHUNK_SIZE."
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

// GitHub gives every job a token that lists the refs whose caches the job may read and write: its
// "ac" claim, as in [{"Scope":"refs/heads/main","Permission":3}]. A job with cache-mode read, or
// one started by an event that GitHub does not trust, gets no scope it may write, and a job with
// cache-mode none gets no "ac" claim at all. GitHub's cache refuses such a job with these texts,
// which the clients know by their start.
const (
	textWriteDenied = "cache write denied: token has no writable scopes"
	textReadDenied  = "cache read denied: token has no readable scopes"
	scopeRead       = 1
	scopeWrite      = 2
)

// tokenAllows says if the token of a cache call has a scope with this permission. A call with no
// token, or one that cannot be read as GitHub's, is allowed as before: only a token that plainly
// lacks the permission is refused.
func tokenAllows(r *http.Request, permission int) bool {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return true
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	var claims map[string]json.RawMessage
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return true
	}
	ac, has := claims["ac"]
	if !has {
		return false
	}
	// The claim is a string that holds the list.
	var list string
	var scopes []struct{ Permission int }
	if json.Unmarshal(ac, &list) != nil || json.Unmarshal([]byte(list), &scopes) != nil {
		return true
	}
	for _, scope := range scopes {
		if scope.Permission&permission != 0 {
			return true
		}
	}
	return false
}

// isDocker says if a call comes from BuildKit. BuildKit fails the whole build when a cache save
// fails, so a Docker save that cannot be stored is answered as done, and noted. See drops.
func isDocker(r *http.Request) bool { return strings.Contains(r.UserAgent(), "buildkit") }

// dockerUploadPrefix starts the upload id of a Docker save. A server that was started again in the
// middle of the save does not know the upload, and still knows from the id that it is Docker's.
// Other ids are hex, so they never start with it.
const dockerUploadPrefix = "docker"

func newUploadID(docker bool) string {
	b := make([]byte, 16)
	rand.Read(b)
	if docker {
		return dockerUploadPrefix + hex.EncodeToString(b)
	}
	return hex.EncodeToString(b)
}

// dropLocked gives up a Docker save: it takes no more data and its finalize answers done. The
// caller holds e.mu.
func (s *server) dropLocked(e *entry, reason string, err error) {
	if e.dropped != "" {
		return
	}
	e.dropped = reason
	e.buf = bytes.Buffer{}
	s.drops.note(e.key, reason, err)
}

// startDropped answers a Docker save that cannot be stored as if it could. Its data is taken and
// thrown away, and its finalize answers done.
func (s *server) startDropped(w http.ResponseWriter, r *http.Request, req twirpRequest, reason string, err error) {
	s.drops.note(req.Key, reason, err)
	id := newUploadID(true)
	e := &entry{key: req.Key, version: req.Version, docker: true, dropped: reason}
	e.active.Store(time.Now().UnixNano())
	s.entries.Store(id, e)
	s.entryIDs.Store(entryKey(req.Key, req.Version), id)
	writeUploadAddress(w, r, id)
}

// writeUploadAddress hands the client an upload address on this server. The Azure SDK in both
// clients accepts this shape: an Azurite-style path and a sig.
func writeUploadAddress(w http.ResponseWriter, r *http.Request, id string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"signed_upload_url": "http://" + r.Host + "/devstoreaccount1/upload/" + id + "?sig=" + id,
		"message":           "",
	})
}

// dropReason is the reason for the job log for an upload that failed with err.
func dropReason(err error) string {
	switch {
	case errors.Is(err, errOverLimit):
		return dropTooLarge
	case errors.Is(err, errUnsupported):
		return dropUnsupported
	default:
		return dropRefused
	}
}

var (
	// errOverLimit is an upload that is larger than one entry may be.
	errOverLimit = errors.New("over the limit")
	// errUnsupported is an upload in a shape that only an unknown client sends.
	errUnsupported = errors.New("not supported")
	// errSmallBlocks is an upload in blocks that are smaller than storage takes.
	errSmallBlocks = errors.New("blocks under 5 MiB")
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
	docker := isDocker(r)
	// A job that may not write GitHub's cache may not write this one. actions/cache gets GitHub's
	// own answer and warns. BuildKit fails the build on it, so its save is given up like any
	// other Docker save that cannot be stored.
	if !tokenAllows(r, scopeWrite) {
		if docker {
			s.startDropped(w, r, req, dropDenied, errors.New(textWriteDenied))
			return
		}
		log.Logger().Infof("transparent cache: save of key %q refused: %s", req.Key, textWriteDenied)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "signed_upload_url": "", "message": textWriteDenied})
		return
	}
	// The cache index of a Docker build lists its layers. With a layer missing, the next build
	// that reads the index fails, so the index is not saved once a layer was given up.
	if docker && strings.HasPrefix(req.Key, "index-") && s.drops.any.Load() {
		s.startDropped(w, r, req, dropEarlier, errors.New("a layer of this job was not saved"))
		return
	}

	// A finalize names its upload by key and version only, so one key can have one upload at a
	// time. A second one, as from two Docker builds that export the same layer, is told the key
	// exists: the first upload stores it.
	if id, running := s.entryIDs.Load(entryKey(req.Key, req.Version)); running {
		v, ok := s.entries.Load(id)
		if ok && (v.(*entry).committing.Load() || time.Since(time.Unix(0, v.(*entry).active.Load())) < uploadIdleAfter) {
			twirpError(w, r, http.StatusConflict, "already_exists", "an upload for this key is already running", fmt.Errorf("an upload for key %q is already running", req.Key))
			return
		}
		// The earlier upload was given up. Its parts are left to storage's own clean-up.
		if ok {
			s.removeSpooled(v.(*entry))
		}
		s.entries.Delete(id)
		s.entryIDs.Delete(entryKey(req.Key, req.Version))
	}
	// An upload that its client gave up long ago still holds the blocks it had collected, up to
	// one part of them. Each new save drops those, so a job with many saves does not pile them up.
	s.entries.Range(func(id, v any) bool {
		if e := v.(*entry); !e.committing.Load() && time.Since(time.Unix(0, e.active.Load())) > 5*uploadIdleAfter {
			s.removeSpooled(e)
			s.entries.Delete(id)
			s.entryIDs.CompareAndDelete(entryKey(e.key, e.version), id)
		}
		return true
	})

	// A Docker save only has parts of smallPart, so it needs fewer links.
	links := uint(maxLinks)
	if docker {
		links = maxBytes / smallPart
	}
	var res proxy.ReserveCacheResponse
	err := s.callBackendForSave(r.Context(), "/reserve", proxy.ReserveCacheRequest{
		CacheKey:       req.Key,
		CacheVersion:   req.Version,
		NumberOfChunks: links,
		ContentType:    "application/octet-stream",
	}, &res)
	if err != nil {
		// A saved key must be already_exists, not ok:false: BuildKit loops on a refused save.
		// backend-cache answers 409 when another runner is saving the key now. actions/cache is
		// told the same, so it does not ask again. Docker is not: that save may still fail, and
		// its index must not point at a layer that is not in storage.
		var backendErr *backendError
		if strings.Contains(err.Error(), duplicateRequestCode) || (!docker && errors.As(err, &backendErr) && backendErr.status == http.StatusConflict) {
			twirpError(w, r, http.StatusConflict, "already_exists", "this key is already saved", err)
			return
		}
		if docker {
			s.startDropped(w, r, req, dropNoAnswer, err)
			return
		}
		notSaved(w, err)
		return
	}
	if res.S3 == nil || len(res.S3.PreSignedURLs) == 0 {
		err := fmt.Errorf("storage provider %q is not supported", res.Provider)
		if docker {
			s.startDropped(w, r, req, dropNoStorage, err)
			return
		}
		twirpError(w, r, http.StatusInternalServerError, "internal", textNoStorage, err)
		return
	}

	id := newUploadID(docker)

	if _, running := s.entryIDs.LoadOrStore(entryKey(req.Key, req.Version), id); running {
		twirpError(w, r, http.StatusConflict, "already_exists", "an upload for this key is already running", fmt.Errorf("an upload for key %q is already running", req.Key))
		return
	}
	e := &entry{key: req.Key, version: req.Version, upload: res.S3, docker: docker, parts: map[int]string{}, sizes: map[int]int64{}, nextPart: 1, sendSlots: make(chan struct{}, splitParts), firstBlock: make(chan struct{})}
	e.active.Store(time.Now().UnixNano())
	s.entries.Store(id, e)
	writeUploadAddress(w, r, id)
}

// upload handles the file PUTs from the Azure SDK.
func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	v, ok := s.entries.Load(id)
	if !ok {
		if !strings.HasPrefix(id, dockerUploadPrefix) {
			http.Error(w, textInterrupted, http.StatusNotFound)
			return
		}
		// A Docker save from before the server was started again. Its finalize notes it, as only
		// the finalize names the key.
		lost := &entry{docker: true, dropped: dropRestarted}
		lost.active.Store(time.Now().UnixNano())
		v, _ = s.entries.LoadOrStore(id, lost)
		s.drops.any.Store(true)
	}
	e := v.(*entry)
	e.active.Store(time.Now().UnixNano())
	defer func() { e.active.Store(time.Now().UnixNano()) }()

	e.mu.Lock()
	dropped := e.dropped != ""
	e.mu.Unlock()
	if dropped {
		io.Copy(io.Discard, r.Body)
		uploaded(w, id)
		return
	}

	var err error
	q := r.URL.Query()
	switch q.Get("comp") {
	case "blocklist":
		// The last blocks go to storage here, not in FinalizeCacheEntryUpload: the client tries
		// a failed PUT again, and BuildKit does not try a failed finalize again. The parts are
		// committed in the finalize.
		e.mu.Lock()
		if err = s.flushFullParts(r.Context(), e); err == nil && e.buf.Len() > 0 {
			err = s.flush(r.Context(), e, e.buf.Len())
		}
		if err == nil && !e.isSpooled() {
			err = waitSent(e)
		}
		e.complete = err == nil
		e.mu.Unlock()
	case "block":
		// A "+" in the block id arrives as a space when the client does not escape it.
		var blockID []byte
		blockID, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(q.Get("blockid"), " ", "+"))
		switch {
		case err != nil:
		case len(blockID) == 48:
			// actions/cache: 36-char uuid + 12-digit index. Big blocks, many at once: each block
			// is written to disk and sent from there (see spool.go), or sent directly.
			var index, first int
			var each int64
			if index, err = strconv.Atoi(string(blockID[36:])); err == nil {
				first, each, err = e.layout(r.Context(), index, r.ContentLength)
			}
			if err == nil {
				err = s.putOrSpool(r.Context(), e, first, each, r.Body, r.ContentLength)
			}
		case len(blockID) == 64:
			// BuildKit: index is big-endian at bytes 16-19.
			err = s.addBlock(r.Context(), e, int(binary.BigEndian.Uint32(blockID[16:20])), r.Body, r.ContentLength)
		default:
			err = fmt.Errorf("%w: block id of %d bytes", errUnsupported, len(blockID))
		}
	case "":
		// The whole file in one PUT.
		if r.ContentLength > maxBytes {
			err = fmt.Errorf("%w: a file of %d bytes", errOverLimit, r.ContentLength)
		} else if err = s.putOrSpool(r.Context(), e, 1, smallPart, r.Body, r.ContentLength); err == nil {
			e.mu.Lock()
			e.complete = true
			e.mu.Unlock()
		}
	default:
		err = fmt.Errorf("%w: comp=%s", errUnsupported, q.Get("comp"))
	}
	if err != nil && e.docker {
		io.Copy(io.Discard, r.Body)
		e.mu.Lock()
		s.dropLocked(e, dropReason(err), err)
		e.mu.Unlock()
		uploaded(w, id)
		return
	}
	if err != nil {
		log.Logger().Errorf("transparent cache: upload failed: %v", err)
		// The client tries a 500 again, many times. An upload that can never work must not get one.
		// Its answer is read by the client only after the client has sent the whole block.
		if errors.Is(err, errOverLimit) || errors.Is(err, errSmallBlocks) || errors.Is(err, errUnsupported) {
			io.Copy(io.Discard, r.Body)
		}
		switch {
		case errors.Is(err, errOverLimit):
			http.Error(w, textTooLarge, http.StatusRequestEntityTooLarge)
		case errors.Is(err, errSmallBlocks):
			http.Error(w, textSmallBlocks, http.StatusBadRequest)
		case errors.Is(err, errUnsupported):
			http.Error(w, textUnsupported, http.StatusBadRequest)
		default:
			http.Error(w, textRefused, http.StatusInternalServerError)
		}
		return
	}
	uploaded(w, id)
}

// uploaded answers a file PUT the way Azure storage does.
func uploaded(w http.ResponseWriter, id string) {
	w.Header().Set("x-ms-request-id", id)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// layout says how block number index of an actions/cache save goes to storage: the number of its
// first part, and the size its parts are cut to. Storage wants every part of a file but the last
// to be the same size, and the blocks come many at once, so the parts of all blocks are laid out by
// the size of the first block: every block but the last has that size (CACHE_UPLOAD_CHUNK_SIZE).
// A block of a whole number of small parts is cut into them. Any other block is one part, as
// big as it is. A later block waits here until the first block has come.
func (e *entry) layout(ctx context.Context, index int, size int64) (int, int64, error) {
	if index == 0 && size >= 0 {
		e.setBlockSize.Do(func() {
			e.blockSize = size
			close(e.firstBlock)
		})
	}
	select {
	case <-e.firstBlock:
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case <-time.After(uploadIdleAfter):
		// The client is gone, or it sends its first block last, which none does.
		return 0, 0, fmt.Errorf("the first block of the upload did not come")
	}
	switch {
	case size < 0 || size > e.blockSize:
		return 0, 0, fmt.Errorf("%w: a block of %d bytes, the first block has %d", errUnsupported, size, e.blockSize)
	case int64(index)*e.blockSize+size > maxBytes:
		return 0, 0, fmt.Errorf("%w: block %d of %d bytes", errOverLimit, index, e.blockSize)
	case e.blockSize%smallPart == 0:
		return index*int(e.blockSize/smallPart) + 1, smallPart, nil
	case index > 0 && e.blockSize < minPart:
		// Only the last part of a file may be this small, so it is refused before more is sent.
		return 0, 0, fmt.Errorf("%w: the first block has %d bytes", errSmallBlocks, e.blockSize)
	}
	return index + 1, e.blockSize, nil
}

// takeBuffer waits for one of the uploadBuffers buffers of smallPart bytes. They are made when
// first needed and used again, so the parts in memory never take more than the buffers do.
func (s *server) takeBuffer() []byte {
	s.buffers <- struct{}{}
	select {
	case buf := <-s.idle:
		return buf
	default:
		return make([]byte, smallPart)
	}
}

func (s *server) giveBuffer(buf []byte) {
	s.idle <- buf[:smallPart]
	<-s.buffers
	// With no part waiting for storage, the buffers go back to the VM after idleFree, see
	// freeMemory. Kept, they would hold 256 MiB until the job ends.
	if len(s.buffers) == 0 {
		s.idleTimer.Reset(s.idleFree)
	}
}

// putPart sends size bytes of body to storage as parts of each bytes, numbered from first, and
// records their ETags. Small parts are sent all at once. The one PUT of a whole file can be any
// size, and is cut into as many small parts as it needs. The last block of a file is cut too: R2
// refuses an upload whose last part is bigger than the others.
func (s *server) putPart(ctx context.Context, e *entry, first int, each int64, body io.Reader, size int64) error {
	if size < 0 {
		return fmt.Errorf("%w: a block of %d bytes", errUnsupported, size)
	}
	if each != smallPart {
		// One part that fits no buffer: it is streamed straight through.
		etag, err := s.sendPart(ctx, e, first, body, size)
		if err != nil {
			return err
		}
		e.mu.Lock()
		e.parts[first], e.sizes[first] = etag, size
		e.mu.Unlock()
		return nil
	}
	n := max(1, int((size+smallPart-1)/smallPart))
	type sent struct {
		part int
		etag string
		size int64
		err  error
	}
	results := make(chan sent, n)
	started := 0
	var err error
	for i := range n {
		sz := min(smallPart, size-int64(i)*smallPart)
		data := s.takeBuffer()[:sz]
		if _, err = io.ReadFull(body, data); err != nil {
			s.giveBuffer(data)
			break
		}
		part := first + i
		started++
		go func() {
			defer s.giveBuffer(data)
			etag, err := s.sendPart(ctx, e, part, bytes.NewReader(data), sz)
			results <- sent{part, etag, sz, err}
		}()
	}
	got := make([]sent, 0, started)
	for range started {
		r := <-results
		if err == nil {
			err = r.err
		}
		got = append(got, r)
	}
	if err != nil {
		return err
	}
	e.mu.Lock()
	for _, r := range got {
		e.parts[r.part], e.sizes[r.part] = r.etag, r.size
	}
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
	if size < 0 || size > smallPart {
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
		if room := smallPart + int(size); before > smallPart/4 && e.buf.Cap() < room {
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

// flushFullParts sends the collected blocks as parts of exactly smallPart, and keeps the rest.
// Storage wants every part but the last to be the same size. The caller holds e.mu.
func (s *server) flushFullParts(ctx context.Context, e *entry) error {
	for e.buf.Len() >= smallPart {
		if err := s.flush(ctx, e, smallPart); err != nil {
			return err
		}
	}
	return nil
}

// flush sends the first n collected bytes as the next part, in the background: it waits only for
// room in memory, and for a place among the splitParts parts one upload sends at once. The
// client's own retry of a block cannot send a part again, as its bytes have left the buffer, so
// the part is tried partTries times, waiting longer each time. waitSent reports a part that
// failed. The caller holds e.mu.
func (s *server) flush(_ context.Context, e *entry, n int) error {
	e.sentMu.Lock()
	err := e.sendErr
	e.sentMu.Unlock()
	if err != nil {
		return err
	}
	if e.nextPart > maxBytes/smallPart {
		return fmt.Errorf("%w: part %d of %d", errOverLimit, e.nextPart, maxBytes/smallPart)
	}
	e.sendSlots <- struct{}{}
	data := s.takeBuffer()[:n]
	copy(data, e.buf.Bytes())
	part := e.nextPart
	e.nextPart++
	e.buf.Next(n)
	s.sendLater(e, part, bytes.NewReader(data), n, func() {
		s.giveBuffer(data)
		<-e.sendSlots
	})
	return nil
}

// sendLater sends the n bytes of body to storage as one part, in the background, and records it
// for waitSent. done is called when the part is sent, to give back what the caller took for it.
func (s *server) sendLater(e *entry, part int, body io.ReaderAt, n int, done func()) {
	e.sending.Add(1)
	go func() {
		defer e.sending.Done()
		defer done()
		var etag string
		var err error
		for try := 1; try <= partTries; try++ {
			// The client's request may be over before the part is stored.
			ctx, cancel := context.WithTimeout(context.Background(), partTimeout(n))
			etag, err = s.sendPart(ctx, e, part, io.NewSectionReader(body, 0, int64(n)), int64(n))
			cancel()
			if err == nil {
				break
			}
			log.Logger().Warnf("transparent cache: part %d not stored, try %d: %v", part, try, err)
			if try < partTries {
				time.Sleep(time.Duration(try) * partRetryWait)
			}
		}
		e.sentMu.Lock()
		defer e.sentMu.Unlock()
		if err != nil {
			e.sendErr = cmp.Or(e.sendErr, err)
			return
		}
		if e.sentParts == nil {
			e.sentParts, e.sentSizes = map[int]string{}, map[int]int64{}
		}
		e.sentParts[part], e.sentSizes[part] = etag, int64(n)
	}()
}

// partTimeout is the longest one try of a part of n bytes may take: backendTimeout, and the time
// the bytes take on a link as slow as 128 KiB a second.
func partTimeout(n int) time.Duration {
	return backendTimeout + time.Duration(n>>17)*time.Second
}

// waitSent waits for the parts that flush sends in the background, and records them. The caller
// holds e.mu.
func waitSent(e *entry) error {
	e.sending.Wait()
	e.sentMu.Lock()
	defer e.sentMu.Unlock()
	if e.sendErr != nil {
		return e.sendErr
	}
	for part, etag := range e.sentParts {
		e.parts[part], e.sizes[part] = etag, e.sentSizes[part]
	}
	return nil
}

// finalizeEntry handles FinalizeCacheEntryUpload: commit the parts at backend-cache.
func (s *server) finalizeEntry(w http.ResponseWriter, r *http.Request) {
	var req twirpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		twirpError(w, r, http.StatusBadRequest, "malformed", textUnreadable, err)
		return
	}
	docker := isDocker(r)
	id, ok := s.entryIDs.Load(entryKey(req.Key, req.Version))
	if !ok {
		err := fmt.Errorf("no upload in progress for key %q", req.Key)
		if docker {
			// The upload was lost when the server was started again.
			s.drops.note(req.Key, dropRestarted, err)
			finalized(w, s.saved.Add(1))
			return
		}
		twirpError(w, r, http.StatusNotFound, "not_found", textInterrupted, err)
		return
	}
	v, ok := s.entries.Load(id)
	if !ok {
		// A second finalize for an upload that the first one has just finished.
		if docker {
			finalized(w, s.saved.Add(1))
			return
		}
		twirpError(w, r, http.StatusNotFound, "not_found", textInterrupted, fmt.Errorf("no upload in progress for key %q", req.Key))
		return
	}
	e := v.(*entry)
	// A second finalize of a save that was answered early, and is being committed in the
	// background, gets the same answer. Nothing is committed twice.
	if e.committing.Load() {
		finalized(w, s.saved.Load())
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	// The same for a finalize that waited here while the first one ended the upload.
	if _, running := s.entries.Load(id); e.committing.Load() || !running {
		finalized(w, s.saved.Load())
		return
	}
	e.active.Store(time.Now().UnixNano())
	defer func() { e.active.Store(time.Now().UnixNano()) }()

	// fail answers a finalize that cannot commit. A Docker save is given up and answered as done.
	fail := func(status int, code, text, reason string, err error) {
		if !e.docker {
			twirpError(w, r, status, code, text, err)
			return
		}
		s.dropLocked(e, reason, err)
		s.entries.Delete(id)
		s.entryIDs.CompareAndDelete(entryKey(req.Key, req.Version), id)
		finalized(w, s.saved.Add(1))
	}
	if e.dropped != "" {
		fail(0, "", "", e.dropped, nil)
		return
	}

	// A finalize names its upload by key only, so it can be the finalize of an earlier upload of
	// this key that was given up. Nothing is committed, or even flushed, before this upload's own
	// client has said that every block is sent.
	if !e.complete {
		err := fmt.Errorf("the upload for key %q is not complete", req.Key)
		if !e.docker {
			twirpError(w, r, http.StatusPreconditionFailed, "failed_precondition", textIncomplete, err)
			return
		}
		// The upload may be a newer one that is still running, so it is left to go on.
		s.drops.note(req.Key, dropIncomplete, err)
		finalized(w, s.saved.Add(1))
		return
	}

	err := s.flushFullParts(r.Context(), e)
	if err == nil && e.buf.Len() > 0 {
		err = s.flush(r.Context(), e, e.buf.Len())
	}
	if err != nil {
		fail(http.StatusInternalServerError, "internal", textRefused, dropRefused, err)
		return
	}
	if e.isSpooled() {
		s.finishInBackground(w, r, e, req, id)
		return
	}
	s.commitLocked(w, r, e, req, id)
}

// commitLocked waits for the parts in the background and commits the entry at backend-cache. The
// caller holds e.mu.
func (s *server) commitLocked(w http.ResponseWriter, r *http.Request, e *entry, req twirpRequest, id any) {
	fail := func(status int, code, text, reason string, err error) {
		if !e.docker {
			twirpError(w, r, status, code, text, err)
			return
		}
		s.dropLocked(e, reason, err)
		s.entries.Delete(id)
		s.entryIDs.CompareAndDelete(entryKey(req.Key, req.Version), id)
		finalized(w, s.saved.Add(1))
	}
	if err := waitSent(e); err != nil {
		fail(http.StatusInternalServerError, "internal", textRefused, dropRefused, err)
		return
	}

	// Commit only a whole file: no part missing, and as many bytes as the client says the file
	// has. A file that is cut short must never become a cache entry. Storage wants every part but
	// the last to be the same size.
	var parts []proxy.S3CompletedPart
	var stored int64
	numbers := slices.Sorted(maps.Keys(e.parts))
	for i, n := range numbers {
		want := 1
		if i > 0 {
			prev := numbers[i-1]
			want = prev + 1
			if e.sizes[prev] != e.sizes[numbers[0]] {
				fail(http.StatusPreconditionFailed, "failed_precondition", textIncomplete, dropIncomplete, fmt.Errorf("the upload for key %q has part %d of %d bytes before its last part", req.Key, prev, e.sizes[prev]))
				return
			}
		}
		if n != want {
			fail(http.StatusPreconditionFailed, "failed_precondition", textIncomplete, dropIncomplete, fmt.Errorf("the upload for key %q has no part %d", req.Key, want))
			return
		}
		etag := e.parts[n]
		partNumber := int32(n)
		parts = append(parts, proxy.S3CompletedPart{ETag: &etag, PartNumber: &partNumber})
		stored += e.sizes[n]
	}
	if want := strings.Trim(string(req.SizeBytes), `"`); want != "" && want != "null" && want != strconv.FormatInt(stored, 10) {
		fail(http.StatusPreconditionFailed, "failed_precondition", textIncomplete, dropIncomplete, fmt.Errorf("the upload for key %q has %d bytes, the client sent %s", req.Key, stored, want))
		return
	}

	var res proxy.CommitCacheResponse
	if err := s.callBackendForSave(r.Context(), "/commit", proxy.CommitCacheRequest{
		CacheKey:     e.key,
		CacheVersion: e.version,
		UploadKey:    e.upload.UploadKey,
		UploadID:     e.upload.UploadID,
		Parts:        parts,
		VCSType:      "github",
	}, &res); err != nil {
		if !e.docker {
			notSaved(w, err)
			return
		}
		fail(0, "", "", dropNoAnswer, err)
		return
	}

	s.entries.Delete(id)
	s.entryIDs.CompareAndDelete(entryKey(req.Key, req.Version), id)
	finalized(w, s.saved.Add(1))
}

// finalized answers a finalize that is done. The clients want entry_id as digits in a string.
func finalized(w http.ResponseWriter, entryID int64) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"entry_id": strconv.FormatInt(entryID, 10),
		"message":  "",
	})
}
