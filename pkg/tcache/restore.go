package tcache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
	"github.com/warpbuilds/warpbuild-agent/pkg/redact"
)

const (
	// A download is fetched from storage in pieces of pieceSize, many at once.
	pieceSize = 8 << 20
	// downloadSlots is how many pieces the whole VM fetches from storage at once, across every
	// download. It caps the VM's connections to storage. A download also keeps at most this many
	// fetched pieces waiting for its client.
	downloadSlots = 16
	// Bytes from storage are read limitChunk at a time. With a download limit, there is a pause in between.
	limitChunk = 256 << 10
	// A try that is slow gets up to slowTries more next to it: some connections to storage are
	// many times slower than the rest, and the cache step gives up on a download after 5 seconds
	// with no data. A try that fails is made again up to failTries times, after a wait that
	// doubles from failWait. A piece that still fails ends the download, and the client gets a
	// short file.
	slowTries = 2
	failTries = 4
	// A try is slow when it takes slowFactor times as long as pieces usually do, and never
	// before minSlowAfter. Measuring against the usual time keeps a network that is slow as a
	// whole from having every piece fetched twice.
	slowFactor   = 2
	minSlowAfter = 1500 * time.Millisecond
	failWait     = 100 * time.Millisecond
	// The cache step gives up on a download after 5 seconds with no data. A piece can take longer
	// than that, even with more tries next to it. So the last keepBack bytes of each piece are
	// held back, and while the next piece is not there, trickle of them go to the client every
	// trickleEvery. That keeps the client waiting for about four minutes. When the next piece is
	// there in time, the bytes held back go out with it, so nothing is slower.
	keepBack     = 256 << 10
	trickle      = 1 << 10
	trickleEvery = time.Second
	// windowTime is how long the pieces in flight of one download may take to arrive together.
	windowTime = 2 * time.Second
	// A download always may keep 2 fetched pieces waiting for its client. Every piece more comes
	// out of downloadBudget, which all downloads on the VM share, so many downloads at once cannot
	// fill the VM's memory. One download alone still gets its full window.
	downloadBudget = 32
)

// getDownloadURL handles GetCacheEntryDownloadURL: look the key up at backend-cache and hand the
// client a download address on this server.
func (s *server) getDownloadURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		twirpRequest
		RestoreKeys []string `json:"restore_keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		twirpError(w, r, http.StatusBadRequest, "malformed", textUnreadable, err)
		return
	}

	if l, ok := s.copies.Load(entryKey(req.Key, req.Version)); ok {
		// This VM saved this key in this job, so it is served from the copy on disk.
		idBytes := make([]byte, 16)
		rand.Read(idBytes)
		id := hex.EncodeToString(idBytes)
		s.downloads.Store(id, l)
		log.Logger().Infof("transparent cache: hit for key %q from the copy on this VM", req.Key)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                  true,
			"signed_download_url": "http://" + r.Host + "/download/" + id,
			"matched_key":         req.Key,
		})
		return
	}
	lookup := proxy.GetCacheRequest{CacheKey: req.Key, CacheVersion: req.Version, RestoreKeys: req.RestoreKeys}
	var res proxy.GetCacheResponse
	err := s.callBackend(r.Context(), "/get", lookup, &res)
	if err != nil || res.CacheEntry == nil || res.S3 == nil {
		// backend-cache answers a miss with an error. Any other failure is also a miss for the job.
		log.Logger().Infof("transparent cache: miss for key %q: %v", req.Key, err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "signed_download_url": "", "matched_key": ""})
		return
	}

	idBytes := make([]byte, 16)
	rand.Read(idBytes)
	id := hex.EncodeToString(idBytes)
	// A later lookup must find the same file, not a newer one with the same prefix.
	lookup.CacheKey, lookup.RestoreKeys = res.CacheEntry.CacheUserGivenKey, nil
	s.downloads.Store(id, &storageLink{lookup: lookup, url: res.S3.PreSignedURL, issued: time.Now()})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"signed_download_url": "http://" + r.Host + "/download/" + id,
		"matched_key":         res.CacheEntry.CacheUserGivenKey,
	})
}

// A storage link works for 15 minutes. A client can ask for a download address long before it
// uses it, and one download can run long, so an older link is replaced by a new one.
var linkRefreshAfter = 10 * time.Minute

type piece struct {
	data []byte
	err  error
}

// piecePool holds the memory of pieces that were written to their client, for the next pieces.
// Without it every piece is new memory, faster than it is given back.
var piecePool = sync.Pool{New: func() any { return make([]byte, 0, pieceSize) }}

// storageLink is the signed storage address of one file, with the lookup that gets a new one.
type storageLink struct {
	mu     sync.Mutex
	lookup proxy.GetCacheRequest
	url    string
	issued time.Time
	// etag is the version of the file that the first piece came from. Every later piece must be
	// of the same version: a save of the same key by another job replaces the file in storage, and
	// pieces of two files must never be stitched into one download.
	etag string
}

// storageURL returns a signed address that is young enough to use.
func (s *server) storageURL(ctx context.Context, l *storageLink) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.issued) < linkRefreshAfter {
		return l.url, nil
	}
	var res proxy.GetCacheResponse
	if err := s.callBackend(ctx, "/get", l.lookup, &res); err != nil {
		return "", err
	}
	if res.S3 == nil {
		return "", fmt.Errorf("backend-cache gave no storage address")
	}
	l.url, l.issued = res.S3.PreSignedURL, time.Now()
	return l.url, nil
}

// download streams one file to the client as a single reply. Behind it, the file is fetched from
// storage in many pieces at once and written out in order.
func (s *server) download(w http.ResponseWriter, r *http.Request) {
	v, ok := s.downloads.Load(r.PathValue("id"))
	if !ok {
		// After a restart of the cache server its download addresses are gone. BuildKit asks for a
		// new address on a 403, and on nothing else.
		http.Error(w, "WarpBuild cache: this download address is no longer valid", http.StatusForbidden)
		return
	}
	if l, ok := v.(*localCopy); ok {
		if r.Header.Get("Range") == "" && r.Header.Get("x-ms-range") != "" {
			r.Header.Set("Range", r.Header.Get("x-ms-range"))
		}
		http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(l, 0, l.size))
		return
	}
	link := v.(*storageLink)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Clients resume with Range or x-ms-range: "bytes=start-" or "bytes=start-end".
	start, end, ranged := int64(0), int64(-1), false
	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		rangeHeader = r.Header.Get("x-ms-range")
	}
	if from, to, ok := strings.Cut(strings.TrimPrefix(rangeHeader, "bytes="), "-"); ok && from != "" {
		if n, err := strconv.ParseInt(from, 10, 64); err == nil {
			start, ranged = n, true
			if n, err := strconv.ParseInt(to, 10, 64); err == nil {
				end = n
			}
		}
	}

	// The first piece also tells us the size of the file. A HEAD only wants the size.
	firstEnd := start + pieceSize - 1
	if end >= 0 && end < firstEnd {
		firstEnd = end
	}
	if r.Method == http.MethodHead {
		firstEnd = start
	}
	first, total, status, err := s.fetchPiece(ctx, link, start, firstEnd)
	if status == http.StatusRequestedRangeNotSatisfiable {
		if ranged {
			// A resume at or past the end of the file.
			http.Error(w, "range not satisfiable", status)
			return
		}
		// An empty file.
		w.Header().Set("Content-Length", "0")
		return
	}
	if err != nil {
		log.Logger().Errorf("transparent cache: download failed: %v", err)
		http.Error(w, "WarpBuild cache: storage did not answer", http.StatusBadGateway)
		return
	}
	if end < 0 || end >= total {
		end = total - 1
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	if ranged {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.WriteHeader(http.StatusPartialContent)
	}
	if r.Method == http.MethodHead {
		return
	}
	// held is the piece whose last bytes, tail, the client does not have yet. See keepBack.
	held, tail := first, first[len(first)-min(keepBack, len(first)):]
	if _, err := w.Write(first[:len(first)-len(tail)]); err != nil {
		return
	}

	// Start the pieces in order. A piece first takes a place in this download's queue, then a
	// slot for the fetch only. So a client that stops reading fills its own queue and holds no
	// slot, and the other downloads on the VM go on.
	//
	// The pieces in flight share the link, so they all arrive at about the same time, and the
	// client then waits for the next group. On a slow link a group of 16 takes longer than the 5
	// seconds the cache step waits for data. So a download starts with a window of 2 pieces, and
	// the window grows only as far as the measured speed fills it in windowTime.
	window, fromBudget := 2, 0
	defer func() {
		for range fromBudget {
			<-s.budget
		}
	}()
	tokens := make(chan struct{}, downloadSlots)
	for range window {
		tokens <- struct{}{}
	}
	pieces := make(chan chan piece, downloadSlots)
	go func() {
		defer close(pieces)
		for from := start + int64(len(first)); from <= end; from += pieceSize {
			select {
			case <-tokens:
			case <-ctx.Done():
				return
			}
			c := make(chan piece, 1)
			select {
			case pieces <- c:
			case <-ctx.Done():
				return
			}
			select {
			case s.slots <- struct{}{}:
			case <-ctx.Done():
				c <- piece{err: ctx.Err()}
				return
			}
			to := min(from+pieceSize-1, end)
			go func() {
				data, _, _, err := s.fetchPiece(ctx, link, from, to)
				<-s.slots
				c <- piece{data, err}
			}()
		}
	}()

	// The time spent waiting for the next piece from storage, and for the client to take a piece.
	// One of them is where a slow download loses its time.
	began := time.Now()
	var onStorage, onClient time.Duration
	var written int64
	var failed error
	flush := http.NewResponseController(w).Flush
	for c := range pieces {
		t := time.Now()
		var p piece
		for waiting := true; waiting; {
			select {
			case p = <-c:
				waiting = false
			case <-time.After(trickleEvery):
				if failed == nil && len(tail) > 0 {
					n := min(trickle, len(tail))
					if _, failed = w.Write(tail[:n]); failed == nil {
						failed = flush()
					}
					tail = tail[n:]
					if failed != nil {
						cancel()
					}
				}
			}
		}
		onStorage += time.Since(t)
		if failed != nil {
			continue
		}
		if p.err != nil {
			failed = p.err
		} else {
			t = time.Now()
			if _, failed = w.Write(tail); failed == nil {
				keep := min(keepBack, len(p.data))
				_, failed = w.Write(p.data[:len(p.data)-keep])
				if held != nil {
					piecePool.Put(held[:0]) //nolint:staticcheck // a slice of pieceSize, not worth a pointer
				}
				held, tail = p.data, p.data[len(p.data)-keep:]
			}
			onClient += time.Since(t)
		}
		if failed != nil {
			cancel()
			continue
		}
		// Give the piece's place back, and one more when the download is fast enough for it.
		written += int64(len(p.data))
		tokens <- struct{}{}
		perSecond := float64(written) / time.Since(began).Seconds()
		if window < downloadSlots && float64(window*pieceSize) < perSecond*windowTime.Seconds() {
			select {
			case s.budget <- struct{}{}:
				window, fromBudget = window+1, fromBudget+1
				tokens <- struct{}{}
			default:
				// The VM's downloads hold as many pieces as they may. This one goes on at its window.
			}
		}
	}
	if failed == nil {
		_, failed = w.Write(tail)
	}
	log.Logger().Infof("transparent cache: download of %d bytes ended after %s: waited %s for storage, %s for the client",
		end-start+1, time.Since(began).Round(time.Millisecond), onStorage.Round(time.Millisecond), onClient.Round(time.Millisecond))
	if failed != nil {
		// The status is already sent. Drop the connection so the client sees a short file, not a
		// complete one.
		log.Logger().Errorf("transparent cache: download stopped: %v", failed)
		panic(http.ErrAbortHandler)
	}
}

// fetchPiece gets bytes from-to of a file from storage, and the file's total size. A try that
// fails is repeated. A try that is slow gets a second one next to it on another connection, and
// the first to finish wins: the slow connection is then closed and not used again.
func (s *server) fetchPiece(ctx context.Context, link *storageLink, from, to int64) ([]byte, int64, int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		data   []byte
		total  int64
		status int
		err    error
	}
	results := make(chan result, 1+slowTries+failTries)
	try := func() {
		go func() {
			data, total, status, err := s.fetchPieceOnce(ctx, link, from, to)
			results <- result{data, total, status, err}
		}()
	}
	began := time.Now()
	try()
	slowAfter := max(minSlowAfter, slowFactor*time.Duration(s.pieceTime.Load()))
	slow := time.NewTimer(slowAfter)
	defer slow.Stop()

	// retry is when to make a failed try again; nil while none is due.
	var retry <-chan time.Time
	for slows, fails, running := 0, 0, 1; ; {
		select {
		case r := <-results:
			running--
			if r.err == nil || r.status == http.StatusRequestedRangeNotSatisfiable || r.status == http.StatusPreconditionFailed {
				if r.err == nil && to-from+1 == pieceSize {
					// A running average over the last few full pieces.
					s.pieceTime.Store((7*s.pieceTime.Load() + int64(time.Since(began))) / 8)
				}
				return r.data, r.total, r.status, r.err
			}
			fails++
			if ctx.Err() == nil && fails <= failTries {
				log.Logger().Warnf("transparent cache: bytes %d-%d from storage failed, try %d: %v", from, to, fails, r.err)
				if running == 0 && retry == nil {
					retry = time.After(failWait << (fails - 1))
				}
			} else if running == 0 && retry == nil {
				return nil, 0, r.status, r.err
			}
		case <-retry:
			retry = nil
			if running == 0 {
				try()
				running++
			}
		case <-slow.C:
			if running == 0 {
				// Waiting to make a failed try again: nothing is slow.
				slow.Reset(slowAfter)
			} else if slows < slowTries {
				slows++
				log.Logger().Warnf("transparent cache: bytes %d-%d from storage are slow, try %d on another connection", from, to, slows+1)
				try()
				running++
				slow.Reset(slowAfter)
			}
		}
	}
}

func (s *server) fetchPieceOnce(ctx context.Context, link *storageLink, from, to int64) ([]byte, int64, int, error) {
	storageURL, err := s.storageURL(ctx, link)
	if err != nil {
		return nil, 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, storageURL, nil)
	if err != nil {
		return nil, 0, 0, redact.URLError(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	link.mu.Lock()
	etag := link.etag
	link.mu.Unlock()
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, 0, redact.URLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return nil, 0, resp.StatusCode, fmt.Errorf("the file in storage was replaced while it was being downloaded")
	}
	if etag == "" && resp.StatusCode == http.StatusPartialContent {
		link.mu.Lock()
		if link.etag == "" {
			link.etag = resp.Header.Get("ETag")
		}
		link.mu.Unlock()
	}
	if resp.StatusCode == http.StatusOK && resp.ContentLength == 0 {
		// An empty file: some storage answers a Range on it with 200, some with 416.
		return nil, 0, resp.StatusCode, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		return nil, 0, resp.StatusCode, fmt.Errorf("storage answered bytes %d-%d with status %d", from, to, resp.StatusCode)
	}
	// Content-Range: bytes 0-8388607/2097152000
	_, size, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
	total, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return nil, 0, resp.StatusCode, fmt.Errorf("storage sent no file size: %q", resp.Header.Get("Content-Range"))
	}

	// Read in chunks, no faster than the VM's download limit. The limit is shared by every piece
	// of every download, so many restores at once on a host cannot fill its network line.
	// Room for exactly this piece: a buffer that grows by itself ends up twice as large.
	buf := bytes.NewBuffer(piecePool.Get().([]byte))
	for {
		n, err := io.CopyN(buf, resp.Body, limitChunk)
		if err == io.EOF {
			return buf.Bytes(), total, resp.StatusCode, nil
		}
		if err != nil {
			return nil, 0, resp.StatusCode, err
		}
		if s.limit != nil {
			if err := s.limit.WaitN(ctx, int(n)); err != nil {
				return nil, 0, resp.StatusCode, err
			}
		}
	}
}
