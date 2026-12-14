package tcache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/mem"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
	"github.com/warpbuilds/warpbuild-agent/pkg/redact"
)

// textNoLookup is for the job log when a lookup is told to ask again.
const textNoLookup = "WarpBuild cache: the cache service did not answer this lookup. Asking again."

const (
	// A download is fetched from storage in pieces of pieceSize, many at once. Storage is slow to
	// start on data that was never read, so bigger pieces make the first read of an entry faster.
	pieceSize = 16 << 20
	// Bytes from storage are read limitChunk at a time. With a download limit, there is a pause in between.
	limitChunk = 256 << 10
	// A try that is slow gets up to slowTries more next to it: some connections to storage are
	// many times slower than the rest, and the cache step gives up on a download after 5 seconds
	// with no data. A try that fails is made again up to failTries times, after a wait that
	// doubles from failWait. A piece that still fails ends the download, and the client gets a
	// short file.
	slowTries = 2
	failTries = 4
	// A try is slow by its own bytes, not by how long it runs: when it brought under slowFloor
	// bytes a second over the last slowAfter, which is also when it got no answer at all. A try
	// that takes long but keeps moving is left to finish: pieces that share a slow link are all
	// far above the floor, and fetching them twice would make the link slower still. The floor is
	// twice the speed storage crawls at when it is slow to fill in a file, and a third of its
	// slowest healthy connection. More tries of such a file wait for the same fill, so the wait
	// doubles for each try more.
	slowFloor = 256 << 10
	slowAfter = 3 * time.Second
	failWait  = 100 * time.Millisecond
	// The cache step gives up on a download after 5 seconds with no data. A piece can take longer
	// than that, even with more tries next to it. So the last keepBack bytes of each piece are
	// held back, and while the next piece is not there, trickle of them go to the client every
	// trickleEvery. That keeps the client waiting for about four minutes. When the next piece is
	// there in time, the bytes held back go out with it, so nothing is slower.
	keepBack     = 256 << 10
	trickle      = 1 << 10
	trickleEvery = time.Second
	// A download asks for as many pieces at once as came from storage in windowTime at the speed
	// it measured over the last rateEvery, and one more. So it asks for no more than the link
	// carries: on a slow or capped link the pieces in flight share the speed, and more of them
	// would only make each one late. Where every connection brings its own speed, as on data that
	// was never read, each piece more adds speed and the window opens fast. The one piece more is
	// what finds that out. In windowTime a connection of 1.7 MB a second brings a piece: below
	// that, the speed alone never asks for more pieces at once.
	windowTime = 10 * time.Second
	rateEvery  = 250 * time.Millisecond
	// So every probeEvery the download also tries twice the pieces. When each piece still brings
	// at least probeKeep of what it brought before, the connections do not share one speed, and
	// the download keeps the pieces and tries twice as many again. When each brings less, the
	// link is what is slow: the window goes back to what it was and is not tried again.
	probeEvery = 3 * time.Second
	probeKeep  = 0.75
	// A try is probed only from a window of up to probeFrom pieces: a window that the speed
	// opened further is on a link that carries it, and twice as many would be far too many.
	probeFrom = 4
	// lookupAgain is after how many seconds BuildKit asks again, see lookupPatience.
	lookupAgain = "1"
)

// A lookup that backend-cache fails is not a miss. For BuildKit a miss on a layer that its index
// names ends the build with "blob not found", so BuildKit is told to ask again, which it does
// for a 429 only. That goes on for lookupPatience from the first failed lookup: after it the
// answer is a miss again, so a build never waits long for a backend-cache that stays down.
var lookupPatience = 30 * time.Second

// vmMemory reads the VM's memory in bytes, 0 when it cannot be read.
var vmMemory = func() uint64 {
	if vm, err := mem.VirtualMemory(); err == nil {
		return vm.Total
	}
	return 0
}

// placesFor is how many pieces a VM with this much memory fetches from storage at once, across
// every download. It caps the VM's connections to storage and the memory that downloads hold, see
// memoryLimit. A place for every 400 MiB, so the pieces of all the places are 4% of the VM's
// memory: 10 on a VM of 4 GB, 17 on one of 7 GB and 32 from 13 GB up. A small VM gets fewer, so
// the job keeps its memory: 8 on a VM of 2 GB, where the pieces of 8 downloads at once are 272 MiB
// at most.
func placesFor(memory uint64) int {
	if memory == 0 {
		return 16
	}
	return int(min(max(memory/(400<<20), 8), 32))
}

// share is how many places of the budget one download may hold. The downloads that run on the VM
// split the places evenly. One that runs alone takes half: a client that stops reading keeps its
// places, and a second download must still find its share.
func (s *server) share() int {
	return max(1, cap(s.budget)/max(2, int(s.running.Load())))
}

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

	// A job that may not read GitHub's cache may not read this one, see tokenAllows. BuildKit
	// fails the build on a refusal, so it gets a miss.
	if !tokenAllows(r, scopeRead) {
		if isDocker(r) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "signed_download_url": "", "matched_key": ""})
			return
		}
		twirpError(w, r, http.StatusForbidden, "permission_denied", textReadDenied, fmt.Errorf("lookup of key %q refused", req.Key))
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
	// A failed lookup is tried again like a save's calls, but all tries together get the time of
	// one call, so a job waits no longer for a lookup than before.
	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), backendTimeout)
	defer cancel()
	err := s.callBackendForSave(ctx, "/get", lookup, &res)
	var backendErr *backendError
	if err != nil && (!errors.As(err, &backendErr) || backendErr.status >= 500 || backendErr.status == http.StatusTooManyRequests) {
		// backend-cache did not say that the key is not there. See lookupPatience.
		s.lookupFailed.CompareAndSwap(0, began.UnixNano())
		if isDocker(r) && time.Since(time.Unix(0, s.lookupFailed.Load())) < lookupPatience {
			log.Logger().Warnf("transparent cache: lookup of key %q failed, BuildKit is told to ask again: %v", req.Key, err)
			w.Header().Set("Retry-After", lookupAgain)
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"code": "unavailable", "msg": textNoLookup, "message": textNoLookup})
			return
		}
	} else {
		s.lookupFailed.Store(0)
	}
	if err != nil || res.CacheEntry == nil || res.S3 == nil {
		// backend-cache answers a miss with an error. A failure that stays is also a miss for the job.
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

// progress is what the tries of one piece do, for the check that finds a slow one.
type progress struct {
	got     atomic.Int64 // bytes from storage since the last check
	limited atomic.Int32 // tries that wait for the VM's download limit now
}

// takePiece gives the memory for a full piece: one that was written to its client and waits to
// be used again, or new memory when none waits. Without the pieces that wait every piece is new
// memory, faster than it is given back. Every download finds them, so new memory is made only
// when none waits, and the pieces in memory are never more than downloads held at one time. A
// sync.Pool keeps them apart for each CPU, where the others do not find them: up to two pieces
// more for every CPU.
func (s *server) takePiece() []byte {
	var data []byte
	select {
	case data = <-s.pieces:
	default:
		data = make([]byte, pieceSize)
	}
	// The fewest that waited since freeMemory last ran: those are the ones no download needed.
	if n := int32(len(s.pieces)); n < s.unused.Load() {
		s.unused.Store(n)
	}
	return data
}

// recycle keeps the memory of a full piece for the next pieces.
func (s *server) recycle(data []byte) {
	if cap(data) == pieceSize {
		select {
		case s.pieces <- data[:pieceSize]:
		default:
		}
	}
}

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
	if s.running.Add(1) == 1 {
		s.idleTimer.Reset(s.idleFree)
	}
	defer func() {
		if s.running.Add(-1) == 0 {
			s.idleTimer.Reset(s.idleFree)
		}
	}()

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
	// The first piece takes a slot like every other piece.
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	// got counts the bytes that come from storage for this download, and since when.
	var got atomic.Int64
	since := time.Now()
	first, total, status, err := s.fetchPiece(ctx, link, start, firstEnd, &got)
	<-s.slots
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
	// tail is the last bytes of the piece before, which the client does not have yet. See
	// keepBack. They are copied to kept, so the piece's memory is free for the next piece.
	kept := append([]byte(nil), first[len(first)-min(keepBack, len(first)):]...)
	tail := kept
	_, err = w.Write(first[:len(first)-len(tail)])
	s.recycle(first)
	if err != nil {
		return
	}

	// Start the pieces in order. A piece first takes a place in this download's queue, then a
	// slot for the fetch only. So a client that stops reading fills its own queue and holds no
	// slot, and the other downloads on the VM go on.
	//
	// The window is how many pieces the download has asked for and not yet written to its
	// client. It follows the speed that storage brings, see windowTime, and is never more than
	// the download's share or the pieces it still has to ask for.
	//
	// The first place of the window is the download's own, so it always goes on. Every place
	// more comes out of s.budget, which all downloads on the VM share, so many downloads at once
	// cannot fill the VM's memory.
	window, want, floor := 0, 0, 0
	left := (end - start - int64(len(first)) + pieceSize) / pieceSize
	// free gives a place of the window back.
	free := func() {
		if window--; window >= 1 {
			<-s.budget
		}
	}
	defer func() {
		for window > 0 {
			free()
		}
	}()
	tokens := make(chan struct{}, cap(s.slots))
	// seen and probed are the bytes from storage at the last look at the speed and at the last
	// probe. good is the window of the last probe that each piece kept its speed in, and each is
	// that speed. See probeEvery.
	seen, probed, probedAt := int64(0), got.Load(), time.Now()
	good, each, settled := 0, 0.0, false
	// open opens the window as far as the speed allows and the budget has places.
	open := func() {
		n := got.Load()
		// The first piece gives the first speed, however fast it came.
		if d := time.Since(since); d >= rateEvery || want == 0 {
			want = max(2, 1+int(float64(n-seen)/d.Seconds()*windowTime.Seconds()/pieceSize))
			since, seen = time.Now(), n
		}
		if d := time.Since(probedAt); d >= probeEvery && !settled && window > 0 && (floor > 0 || window <= probeFrom) {
			// With no bytes at all there is nothing to compare: the next probe decides.
			if now := float64(n-probed) / d.Seconds() / float64(window); now >= probeKeep*each && now > 0 {
				good, each, floor = window, now, 2*window
			} else if now > 0 {
				floor, settled = good, true
			}
			probed, probedAt = n, time.Now()
		}
		for window < min(max(want, floor), 1+s.share()) && left > 0 {
			if window >= 1 {
				select {
				case s.budget <- struct{}{}:
				default:
					// The VM's downloads hold as many pieces as they may. This one goes on at its window.
					return
				}
			}
			window, left = window+1, left-1
			tokens <- struct{}{}
		}
	}
	open()
	pieces := make(chan chan piece, cap(s.slots))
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
				data, _, _, err := s.fetchPiece(ctx, link, from, to, &got)
				<-s.slots
				c <- piece{data, err}
			}()
		}
	}()

	// The time spent waiting for the next piece from storage, and for the client to take a piece.
	// One of them is where a slow download loses its time.
	began := time.Now()
	var onStorage, onClient time.Duration
	var failed error
	flush := http.NewResponseController(w).Flush
	for c := range pieces {
		t := time.Now()
		trickled := t
		var p piece
		for waiting := true; waiting; {
			select {
			case p = <-c:
				waiting = false
			case <-time.After(rateEvery):
				if failed != nil {
					continue
				}
				// The speed can show that more pieces fit while this one is on its way.
				open()
				if len(tail) > 0 && time.Since(trickled) >= trickleEvery {
					trickled = time.Now()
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
			s.recycle(p.data)
			continue
		}
		if p.err != nil {
			failed = p.err
		} else {
			t = time.Now()
			if _, failed = w.Write(tail); failed == nil {
				keep := min(keepBack, len(p.data))
				_, failed = w.Write(p.data[:len(p.data)-keep])
				kept = append(kept[:0], p.data[len(p.data)-keep:]...)
				tail = kept
			}
			s.recycle(p.data)
			onClient += time.Since(t)
		}
		if failed != nil {
			cancel()
			continue
		}
		// The piece's place is free. The download takes it again for its next piece, unless its
		// window is smaller now: storage got slower, or others started and its share is less.
		free()
		open()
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
// the first to finish wins: the slow connection is then closed and not used again. A try next to
// another holds a piece of memory more, so the VM runs only as many of them as s.spare has room for.
func (s *server) fetchPiece(ctx context.Context, link *storageLink, from, to int64, got *atomic.Int64) ([]byte, int64, int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		data   []byte
		total  int64
		status int
		err    error
	}
	results := make(chan result, 1+slowTries+failTries)
	var mine progress
	try := func(spare bool) {
		go func() {
			data, total, status, err := s.fetchPieceOnce(ctx, link, from, to, got, &mine)
			if spare {
				<-s.spare
			}
			results <- result{data, total, status, err}
		}()
	}
	try(false)
	// The tries are looked at after every wait, see slowFloor.
	wait := slowAfter
	slow := time.NewTimer(wait)
	defer slow.Stop()

	// retry is when to make a failed try again; nil while none is due.
	var retry <-chan time.Time
	for slows, fails, running := 0, 0, 1; ; {
		select {
		case r := <-results:
			running--
			if r.err == nil || r.status == http.StatusRequestedRangeNotSatisfiable || r.status == http.StatusPreconditionFailed {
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
				try(false)
				running++
			}
		case <-slow.C:
			// Nothing is slow while a failed try waits to be made again, or while the VM's download
			// limit is what holds the bytes back.
			crawls := mine.got.Swap(0) < slowFloor*int64(wait/time.Second)
			if crawls && running > 0 && mine.limited.Load() == 0 && slows < slowTries {
				select {
				case s.spare <- struct{}{}:
					slows++
					log.Logger().Warnf("transparent cache: bytes %d-%d from storage are slow, try %d on another connection", from, to, slows+1)
					try(true)
					running++
					wait *= 2
				default:
					// Other slow pieces have the VM's tries. This one is looked at again after the wait.
				}
			}
			slow.Reset(wait)
		}
	}
}

func (s *server) fetchPieceOnce(ctx context.Context, link *storageLink, from, to int64, got *atomic.Int64, mine *progress) ([]byte, int64, int, error) {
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
	// Room for exactly the bytes asked for that the file has: a small file takes little memory, and
	// a buffer that grows by itself ends up twice as large. A try that storage cuts short has
	// failed, also when storage did not say how much it sends: a short piece would leave a hole
	// in the download.
	length := max(0, min(to, total-1)-from+1)
	var data []byte
	if length == pieceSize {
		data = s.takePiece()
	} else {
		data = make([]byte, length)
	}
	for done := int64(0); done < length; {
		n, err := io.ReadFull(resp.Body, data[done:min(done+limitChunk, length)])
		if err == nil && s.limit != nil {
			mine.limited.Add(1)
			err = s.limit.WaitN(ctx, n)
			mine.limited.Add(-1)
		}
		if err != nil {
			s.recycle(data)
			return nil, 0, resp.StatusCode, err
		}
		// Counted after the wait, so the speed a download measures is the speed the limit lets through.
		got.Add(int64(n))
		mine.got.Add(int64(n))
		done += int64(n)
	}
	return data[:length], total, resp.StatusCode, nil
}
