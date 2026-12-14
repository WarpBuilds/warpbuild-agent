package tcache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
)

func TestMain(m *testing.M) {
	log.Init(&log.InitOptions{})
	os.Exit(m.Run())
}

// fakeBackend stands in for backend-cache and for storage.
type fakeBackend struct {
	*httptest.Server
	mu        sync.Mutex
	parts     map[int][]byte
	committed []proxy.S3CompletedPart
	saved     bool
	failPuts  int // storage refuses this many part uploads
	// hold makes storage wait before it takes a part, until it is closed. sending is how many
	// parts storage is taking now, and mostSending the most it took at once.
	hold                 chan struct{}
	sending, mostSending int
	// discard makes storage read the parts and keep nothing.
	discard  bool
	reserves int // how many reserve calls came
	// reserveFails answers every reserve with this status, when set.
	reserveFails int
	// urls is how many part addresses a reserve hands out, maxParts when 0.
	urls int
	// failCommit answers every commit with an error.
	failCommit bool
	// commits is how many commits came.
	commits int
}

func newFakeBackend(t *testing.T) *fakeBackend {
	f := &fakeBackend{parts: map[int][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/cache/reserve", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("reserve: wrong Authorization header")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reserves++
		if f.reserveFails != 0 {
			w.WriteHeader(f.reserveFails)
			return
		}
		if f.saved {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":"FVE","sub_code":"FVE_002","message":"cache entry already exists"}`)
			return
		}
		var urls []string
		count := maxParts * splitParts
		if f.urls != 0 {
			count = f.urls
		}
		for n := 1; n <= count; n++ {
			urls = append(urls, fmt.Sprintf("%s/storage/%d", f.URL, n))
		}
		json.NewEncoder(w).Encode(proxy.ReserveCacheResponse{Provider: proxy.ProviderR2, S3: &proxy.S3ReserveCacheResponse{PreSignedURLs: urls, UploadKey: "k", UploadID: "u"}})
	})
	mux.HandleFunc("PUT /storage/{n}", func(w http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscan(r.PathValue("n"), &n)
		f.mu.Lock()
		f.sending++
		f.mostSending = max(f.mostSending, f.sending)
		hold, discard := f.hold, f.discard
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.sending--
			f.mu.Unlock()
		}()
		if hold != nil {
			<-hold
		}
		if discard {
			io.Copy(io.Discard, r.Body)
			return
		}
		data, _ := io.ReadAll(r.Body)
		if int64(len(data)) != r.ContentLength {
			t.Errorf("part %d: no Content-Length", n)
		}
		f.mu.Lock()
		if f.failPuts > 0 {
			f.failPuts--
			f.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.parts[n] = data
		f.mu.Unlock()
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
	})
	mux.HandleFunc("POST /v1/cache/commit", func(w http.ResponseWriter, r *http.Request) {
		var req proxy.CommitCacheRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.commits++
		if f.failCommit {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.committed, f.saved = req.Parts, true
		fmt.Fprint(w, `{}`)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// file returns what storage holds after the commit: the committed parts joined in order.
func (f *fakeBackend) file(t *testing.T) []byte {
	var out []byte
	last := int32(0)
	for i, p := range f.committed {
		if *p.PartNumber <= last || *p.ETag != fmt.Sprintf(`"etag-%d"`, *p.PartNumber) {
			t.Fatalf("committed part %d is wrong: number %d etag %s", i+1, *p.PartNumber, *p.ETag)
		}
		last = *p.PartNumber
		out = append(out, f.parts[int(last)]...)
	}
	return out
}

// partSizes are the sizes of the committed parts, in order.
func (f *fakeBackend) partSizes() []int {
	var sizes []int
	for _, p := range f.committed {
		sizes = append(sizes, len(f.parts[int(*p.PartNumber)]))
	}
	return sizes
}

// wantEqualParts fails the test unless the committed parts are count parts of smallPart bytes and
// a smaller last one. R2 refuses an upload whose parts but the last differ in size.
func wantEqualParts(t *testing.T, f *fakeBackend, count int) {
	t.Helper()
	sizes := f.partSizes()
	if len(sizes) != count+1 {
		t.Fatalf("want %d parts of %d bytes and a smaller last one, got %v", count, smallPart, sizes)
	}
	for _, n := range sizes[:count] {
		if n != smallPart {
			t.Fatalf("want %d parts of %d bytes and a smaller last one, got %v", count, smallPart, sizes)
		}
	}
}

func twirp(t *testing.T, base, method, body string) (int, map[string]any) {
	resp, err := http.Post(base+twirpPrefix+method, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func put(t *testing.T, url string, body []byte) {
	req, _ := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("x-ms-request-id") == "" {
		t.Errorf("PUT got status %d, x-ms-request-id %q", resp.StatusCode, resp.Header.Get("x-ms-request-id"))
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func startSave(t *testing.T) (*fakeBackend, string, string) {
	backend := newFakeBackend(t)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token"}))
	t.Cleanup(srv.Close)

	status, res := twirp(t, srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create: status %d, %v", status, res)
	}
	uploadURL := res["signed_upload_url"].(string)
	if !strings.HasPrefix(uploadURL, srv.URL+"/devstoreaccount1/upload/") || !strings.Contains(uploadURL, "?sig=") {
		t.Fatalf("unexpected upload url %s", uploadURL)
	}
	return backend, srv.URL, uploadURL
}

func finishSave(t *testing.T, backend *fakeBackend, base string, sizeBytes string, want []byte) {
	status, res := twirp(t, base, "FinalizeCacheEntryUpload", `{"key":"k1","version":"v1","size_bytes":`+sizeBytes+`}`)
	if status != 200 || res["ok"] != true || res["entry_id"] != "1" {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if !bytes.Equal(backend.file(t), want) {
		t.Fatalf("stored file differs from what was uploaded")
	}

	// A saved key must be refused with already_exists.
	status, res = twirp(t, base, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != http.StatusConflict || res["code"] != "already_exists" {
		t.Fatalf("second create: status %d, %v", status, res)
	}
}

// actions/cache: big blocks, many at once, in any order. size_bytes is a string.
func TestSaveToolkit(t *testing.T) {
	backend, base, uploadURL := startSave(t)

	blocks := [][]byte{randomBytes(partSize), randomBytes(20 << 20)}
	var wg sync.WaitGroup
	for i := len(blocks) - 1; i >= 0; i-- {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s%012d", "4c7a2e8e-11f6-4a0c-9d3c-5b5e3a1f0b77", i))
			put(t, uploadURL+"&comp=block&blockid="+id, blocks[i])
		}()
	}
	wg.Wait()
	put(t, uploadURL+"&comp=blocklist", []byte("<BlockList></BlockList>"))

	finishSave(t, backend, base, fmt.Sprintf(`"%d"`, partSize+20<<20), bytes.Join(blocks, nil))
	// Each block is sent as parts of smallPart: the first fills 1 to 4, the last 5 and 6.
	wantEqualParts(t, backend, 5)
}

// Blocks smaller than partSize but a whole number of small parts (CACHE_UPLOAD_CHUNK_SIZE of 32 MiB)
// still save.
func TestSaveToolkitSmallerBlocks(t *testing.T) {
	backend, base, uploadURL := startSave(t)
	blocks := [][]byte{randomBytes(2 * smallPart), randomBytes(2 * smallPart), randomBytes(3 << 20)}
	for i, b := range blocks {
		id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s%012d", "4c7a2e8e-11f6-4a0c-9d3c-5b5e3a1f0b77", i))
		put(t, uploadURL+"&comp=block&blockid="+id, b)
	}
	put(t, uploadURL+"&comp=blocklist", []byte("<BlockList></BlockList>"))
	finishSave(t, backend, base, fmt.Sprintf(`"%d"`, 4*smallPart+3<<20), bytes.Join(blocks, nil))
	wantEqualParts(t, backend, 4)
}

func blockURL(uploadURL string, i int) string {
	return uploadURL + "&comp=block&blockid=" + base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s%012d", "4c7a2e8e-11f6-4a0c-9d3c-5b5e3a1f0b77", i))
}

// A CACHE_UPLOAD_CHUNK_SIZE other than 64 MiB still saves, with every part but the last the same
// size: blocks bigger than partSize are cut into small parts, and blocks that are not a whole
// number of small parts are one part each. The blocks come at once, the last one first.
func TestSaveToolkitOtherBlockSizes(t *testing.T) {
	for _, test := range []struct {
		block, last int
		want        []int
	}{
		{2 * partSize, 20 << 20, []int{smallPart, smallPart, smallPart, smallPart, smallPart, smallPart, smallPart, smallPart, smallPart, 4 << 20}},
		{40 << 20, 30 << 20, []int{40 << 20, 40 << 20, 30 << 20}},
	} {
		backend, base, uploadURL := startSave(t)
		blocks := [][]byte{randomBytes(test.block), randomBytes(test.last)}
		if test.block < partSize {
			blocks = [][]byte{blocks[0], randomBytes(test.block), blocks[1]}
		}
		var wg sync.WaitGroup
		for i := len(blocks) - 1; i >= 0; i-- {
			wg.Add(1)
			go func() {
				defer wg.Done()
				put(t, blockURL(uploadURL, i), blocks[i])
			}()
			time.Sleep(50 * time.Millisecond)
		}
		wg.Wait()
		put(t, uploadURL+"&comp=blocklist", nil)
		want := bytes.Join(blocks, nil)
		finishSave(t, backend, base, fmt.Sprintf(`"%d"`, len(want)), want)
		if got := backend.partSizes(); !slices.Equal(got, test.want) {
			t.Fatalf("blocks of %d bytes: want parts %v, got %v", test.block, test.want, got)
		}
	}
}

// Blocks under 5 MiB can never be stored as parts. The second block is refused at once with the
// reason, not the finalize after the whole upload.
func TestSaveToolkitRefusesSmallBlocks(t *testing.T) {
	_, _, uploadURL := startSave(t)
	put(t, blockURL(uploadURL, 0), randomBytes(1<<20))
	req, _ := http.NewRequest(http.MethodPut, blockURL(uploadURL, 1), bytes.NewReader(randomBytes(1<<20)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || strings.TrimSpace(string(body)) != textSmallBlocks {
		t.Fatalf("second small block: %d %q", resp.StatusCode, body)
	}
}

// The parts of a save are read into buffers that are used again, so a save does not fill memory
// with a new buffer for every part.
func TestSaveUsesItsBuffersAgain(t *testing.T) {
	backend, _, uploadURL := startSave(t)
	backend.discard = true
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range 3 {
		req, _ := http.NewRequest(http.MethodPut, blockURL(uploadURL, i), io.LimitReader(zeros{}, partSize))
		req.ContentLength = partSize
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("block %d: status %d", i, resp.StatusCode)
		}
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 2*partSize {
		t.Fatalf("3 blocks one after another allocated %d MiB, want about one block of %d MiB", got>>20, partSize>>20)
	}
}

// zeros is an endless stream of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// One Docker save sends at most splitParts parts to storage at once, however many buffers are free.
func TestSaveBuildKitSendsFourPartsAtOnce(t *testing.T) {
	backend, base, uploadURL := startSave(t)
	backend.hold = make(chan struct{})
	block := make([]byte, smallPart)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2 * splitParts {
			id := make([]byte, 64)
			binary.BigEndian.PutUint32(id[16:], uint32(i))
			put(t, uploadURL+"&comp=block&blockid="+base64.StdEncoding.EncodeToString(id), block)
		}
	}()
	// Wait for splitParts parts to be at storage, on a slow machine too, then long enough for one
	// more to get there, were there no limit.
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		backend.mu.Lock()
		most := backend.mostSending
		backend.mu.Unlock()
		if most >= splitParts {
			break
		}
	}
	time.Sleep(500 * time.Millisecond)
	close(backend.hold)
	<-done
	put(t, uploadURL+"&comp=blocklist", nil)
	finishSave(t, backend, base, fmt.Sprint(2*splitParts*smallPart), bytes.Repeat(block, 2*splitParts))
	if backend.mostSending != splitParts {
		t.Fatalf("storage took %d parts at once, want %d", backend.mostSending, splitParts)
	}
}

// A try of a part is given the time its bytes need on a slow link, not one fixed time.
func TestPartTimeoutGrowsWithThePart(t *testing.T) {
	// 1 megabit a second.
	if need := smallPart / 125000 * time.Second; partTimeout(smallPart) < need {
		t.Fatalf("a part of %d bytes gets %s, and needs %s at 1 megabit a second", smallPart, partTimeout(smallPart), need)
	}
}

// BuildKit: 1 MiB blocks one after another. size_bytes is a number.
func TestSaveBuildKit(t *testing.T) {
	backend, base, uploadURL := startSave(t)

	var want []byte
	for i := 0; i < 70; i++ {
		block := randomBytes(1 << 20)
		want = append(want, block...)
		id := make([]byte, 64)
		binary.BigEndian.PutUint32(id[16:], uint32(i))
		url := uploadURL + "&comp=block&blockid=" + base64.URLEncoding.EncodeToString(id)
		url = strings.NewReplacer("-", "%2B", "_", "%2F").Replace(url)
		put(t, url, block)
		if i == 5 {
			put(t, url, block) // a retried block must not be stored twice
		}
	}
	put(t, uploadURL+"&comp=blocklist", nil)

	finishSave(t, backend, base, "73400320", want)
	wantEqualParts(t, backend, 4)
}

// A small file comes as one PUT with no block id.
func TestSaveSinglePut(t *testing.T) {
	backend, base, uploadURL := startSave(t)
	want := randomBytes(1000)
	put(t, uploadURL, want)
	finishSave(t, backend, base, "1000", want)
}

// Storage refuses a part a few times; the server tries it again in the background until it is
// stored. Every part but the last must still be exactly smallPart. The blocks do not divide a part
// evenly.
func TestSaveBuildKitAfterStorageErrors(t *testing.T) {
	backend, base, uploadURL := startSave(t)
	block := 5 << 20
	blocks := 30

	var want []byte
	for i := 0; i < blocks; i++ {
		data := randomBytes(block)
		want = append(want, data...)
		id := make([]byte, 64)
		binary.BigEndian.PutUint32(id[16:], uint32(i))
		url := uploadURL + "&comp=block&blockid=" + base64.URLEncoding.EncodeToString(id)
		url = strings.NewReplacer("-", "%2B", "_", "%2F").Replace(url)
		if i == 12 {
			backend.mu.Lock()
			backend.failPuts = partTries - 1
			backend.mu.Unlock()
		}
		put(t, url, data)
	}
	put(t, uploadURL+"&comp=blocklist", nil)

	finishSave(t, backend, base, fmt.Sprint(blocks*block), want)
	wantEqualParts(t, backend, blocks*block/smallPart)
}

// The retries of a part that storage refused are quick in tests.
func init() {
	// For every test, and set once: a part of one test can still be on its way to storage when
	// the next test starts.
	partRetryWait = time.Millisecond
}

// Two builds can export the same layer at once. The second save of a key is told it exists while
// the first is running, and a finalize that comes twice is refused, not mixed up with another upload.
func TestSaveSameKeyTwice(t *testing.T) {
	backend, base, uploadURL := startSave(t)

	status, res := twirp(t, base, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != http.StatusConflict || res["code"] != "already_exists" {
		t.Fatalf("second create while the first is running: status %d, %v", status, res)
	}
	// Another key is not affected.
	if status, res := twirp(t, base, "CreateCacheEntry", `{"key":"k2","version":"v1"}`); status != 200 || res["ok"] != true {
		t.Fatalf("create of another key: status %d, %v", status, res)
	}

	data := randomBytes(1 << 20)
	put(t, uploadURL, data)
	finishSave(t, backend, base, "1048576", data)
	if status, res := twirp(t, base, "FinalizeCacheEntryUpload", `{"key":"k1","version":"v1","size_bytes":1048576}`); status != http.StatusNotFound {
		t.Fatalf("second finalize: status %d, %v", status, res)
	}
}

// A save that was given up half way must not block its key for the rest of the job.
func TestSaveAfterAGivenUpUpload(t *testing.T) {
	old := uploadIdleAfter
	uploadIdleAfter = 200 * time.Millisecond
	defer func() { uploadIdleAfter = old }()

	backend, base, _ := startSave(t) // the first upload of k1, never finished
	time.Sleep(300 * time.Millisecond)

	status, res := twirp(t, base, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create after a given-up upload: status %d, %v", status, res)
	}
	data := randomBytes(1 << 20)
	put(t, res["signed_upload_url"].(string), data)
	finishSave(t, backend, base, "1048576", data)
}

// Only a whole file is committed: a finalize before the client's block list, with a part missing,
// or with a size that differs from what was stored, is refused and nothing is saved.
func TestSaveRefusesAnIncompleteUpload(t *testing.T) {
	refused := func(backend *fakeBackend, base, sizeBytes string) {
		t.Helper()
		status, res := twirp(t, base, "FinalizeCacheEntryUpload", `{"key":"k1","version":"v1","size_bytes":`+sizeBytes+`}`)
		if status != http.StatusPreconditionFailed || res["code"] != "failed_precondition" || backend.saved {
			t.Fatalf("finalize: status %d, %v, saved %v", status, res, backend.saved)
		}
	}

	// No block list yet: this is how the finalize of a given-up upload meets a newer one.
	backend, base, uploadURL := startSave(t)
	put(t, blockURL(uploadURL, 0), randomBytes(100))
	refused(backend, base, "100")

	// Block 1 of 3 never arrived.
	backend, base, uploadURL = startSave(t)
	put(t, blockURL(uploadURL, 0), randomBytes(smallPart))
	put(t, blockURL(uploadURL, 2), randomBytes(100))
	put(t, uploadURL+"&comp=blocklist", nil)
	refused(backend, base, fmt.Sprint(2*smallPart+100))

	// Fewer bytes than the client says.
	backend, base, uploadURL = startSave(t)
	put(t, uploadURL, randomBytes(100))
	refused(backend, base, `"999"`)
}

// An error says in the job log that the cache is WarpBuild's and what happened. BuildKit, which
// fails the build on a failed cache save, is also told how to keep the build going. An upload
// that can never work gets an answer the client does not try again.
func TestSaveErrorsForTheJobLog(t *testing.T) {
	_, base, uploadURL := startSave(t)

	call := func(userAgent string) map[string]any {
		req, _ := http.NewRequest(http.MethodPost, base+twirpPrefix+"FinalizeCacheEntryUpload", strings.NewReader(`{"key":"k1","version":"v1","size_bytes":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	if got := call("actions/cache-4.0.3"); got["msg"] != textIncomplete || got["message"] != textIncomplete {
		t.Fatalf("actions/cache: %v", got)
	}
	if got := call("buildkit/v0.35"); got["message"] != textIncomplete+textBuildKit {
		t.Fatalf("BuildKit: %v", got)
	}

	put := func(url string) (int, string) {
		req, _ := http.NewRequest(http.MethodPut, url, strings.NewReader("x"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	// The first block sets the size of the blocks. With blocks of partSize, block maxParts is over the limit.
	req, _ := http.NewRequest(http.MethodPut, blockURL(uploadURL, 0), io.LimitReader(zeros{}, partSize))
	req.ContentLength = partSize
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("first block: %v %v", resp, err)
	}
	if status, body := put(blockURL(uploadURL, maxParts)); status != http.StatusRequestEntityTooLarge || body != textTooLarge {
		t.Fatalf("a part over the limit: %d %q", status, body)
	}
	unknown := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	if status, body := put(uploadURL + "&comp=block&blockid=" + unknown); status != http.StatusBadRequest || body != textUnsupported {
		t.Fatalf("a block id of another client: %d %q", status, body)
	}
}

// The layout of an upload's blocks: no block past the size limit, and no wait without end for a
// first block that does not come.
func TestBlockLayoutLimits(t *testing.T) {
	e := &entry{firstBlock: make(chan struct{})}
	if _, _, err := e.layout(context.Background(), 0, 8<<20); err != nil {
		t.Fatal(err)
	}
	if first, each, err := e.layout(context.Background(), maxBytes/(8<<20)-1, 8<<20); err != nil || first != maxBytes/(8<<20) || each != 8<<20 {
		t.Fatalf("the last block under the limit: part %d of %d bytes, %v", first, each, err)
	}
	if _, _, err := e.layout(context.Background(), maxBytes/(8<<20), 8<<20); !errors.Is(err, errOverLimit) {
		t.Fatalf("a block past the limit: %v", err)
	}
	// A block size that does not divide the limit: the block that crosses it is refused.
	e = &entry{firstBlock: make(chan struct{})}
	e.layout(context.Background(), 0, 48<<20)
	if _, _, err := e.layout(context.Background(), maxBytes/(48<<20), 48<<20); !errors.Is(err, errOverLimit) {
		t.Fatalf("a block that crosses the limit: %v", err)
	}
	if _, _, err := e.layout(context.Background(), maxBytes/(48<<20), maxBytes%(48<<20)); err != nil {
		t.Fatalf("a last block that ends at the limit: %v", err)
	}
	if maxLinks < maxBytes/minPart {
		t.Fatalf("%d upload links do not cover %d bytes in parts of %d", maxLinks, maxBytes, minPart)
	}

	wait := uploadIdleAfter
	uploadIdleAfter = 50 * time.Millisecond
	t.Cleanup(func() { uploadIdleAfter = wait })
	e = &entry{firstBlock: make(chan struct{})}
	if _, _, err := e.layout(context.Background(), 3, 8<<20); err == nil {
		t.Fatal("a block was laid out with no first block")
	}
}

// jobToken makes a token in the shape of GitHub's, with these claims. The server does not check
// the signature: GitHub's own services do.
func jobToken(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc([]byte(claims)) + "." + enc([]byte("signature"))
}

// The "ac" claims that GitHub gave jobs on a push to a branch with each cache-mode, read from
// real tokens. cache-mode none has no "ac" claim.
var (
	tokenWrite     = jobToken(`{"ac":"[{\"Scope\":\"refs/heads/feature\",\"Permission\":3},{\"Scope\":\"refs/heads/main\",\"Permission\":1}]","iss":"x"}`)
	tokenRead      = jobToken(`{"ac":"[{\"Scope\":\"refs/heads/feature\",\"Permission\":1},{\"Scope\":\"refs/heads/main\",\"Permission\":1}]","iss":"x"}`)
	tokenWriteOnly = jobToken(`{"ac":"[{\"Scope\":\"refs/heads/feature\",\"Permission\":2}]","iss":"x"}`)
	tokenNone      = jobToken(`{"iss":"x"}`)
)

// twirpWith makes a cache call with the job's token, as the clients do.
func twirpWith(t *testing.T, token, userAgent, base, method, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+twirpPrefix+method, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// A job whose token has no scope it may write is refused the save with GitHub's own answer, and
// nothing is reserved. Any other token saves as before.
func TestSaveRefusedWhenTheTokenMayNotWrite(t *testing.T) {
	for _, c := range []struct {
		name, token string
		saves       bool
	}{
		{"cache-mode write", tokenWrite, true},
		{"cache-mode write-only", tokenWriteOnly, true},
		{"cache-mode read", tokenRead, false},
		{"cache-mode none", tokenNone, false},
		{"no token", "", true},
		{"not a token of GitHub", "token", true},
		{"claims that cannot be read", "a." + base64.RawURLEncoding.EncodeToString([]byte("{")) + ".c", true},
		{"scopes that cannot be read", jobToken(`{"ac":"not a list"}`), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			backend := newFakeBackend(t)
			srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token"}))
			defer srv.Close()
			status, res := twirpWith(t, c.token, "actions/cache", srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
			backend.mu.Lock()
			defer backend.mu.Unlock()
			if c.saves {
				if status != 200 || res["ok"] != true || backend.reserves != 1 {
					t.Fatalf("create: status %d, %v, %d reserves; want an upload address", status, res, backend.reserves)
				}
				return
			}
			if status != 200 || res["ok"] != false || res["message"] != "cache write denied: token has no writable scopes" || backend.reserves != 0 {
				t.Fatalf("create: status %d, %v, %d reserves; want GitHub's refusal and no reserve", status, res, backend.reserves)
			}
		})
	}
}

// BuildKit fails the build when a save is refused. So its save with a token that may not write
// is answered as done, nothing is stored, and the reason is noted for the job log.
func TestDockerSaveGivenUpWhenTheTokenMayNotWrite(t *testing.T) {
	backend := newFakeBackend(t)
	dropsFile := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, dropsFile)

	status, res := twirpWith(t, tokenRead, buildKitAgent, base, "CreateCacheEntry", `{"key":"buildkit-blob-1-sha256:aaa","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create: status %d, %v", status, res)
	}
	uploadURL := res["signed_upload_url"].(string)
	id := make([]byte, 64)
	put(t, strings.NewReplacer("-", "%2B", "_", "%2F").Replace(uploadURL+"&comp=block&blockid="+base64.URLEncoding.EncodeToString(id)), randomBytes(1<<20))
	put(t, uploadURL+"&comp=blocklist", nil)
	finalizeDocker(t, base, "buildkit-blob-1-sha256:aaa", 1<<20)

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.reserves != 0 || backend.saved {
		t.Fatalf("the save reached the cache service: %d reserves, saved %v", backend.reserves, backend.saved)
	}
	wantDrops(t, dropsFile, dropDenied)
}

// A job whose token has no scope it may read gets GitHub's refusal for a lookup, and BuildKit a
// miss. The cache service is not asked.
func TestLookupRefusedWhenTheTokenMayNotRead(t *testing.T) {
	var lookups atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		http.Error(w, `{"code":"NFE_001"}`, http.StatusNotFound)
	}))
	defer backend.Close()
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()
	const body = `{"key":"k1","version":"v1"}`

	for _, token := range []string{tokenWriteOnly, tokenNone} {
		status, res := twirpWith(t, token, "actions/cache", srv.URL, "GetCacheEntryDownloadURL", body)
		if status != http.StatusForbidden || res["msg"] != "cache read denied: token has no readable scopes" {
			t.Fatalf("lookup: status %d, %v; want GitHub's refusal", status, res)
		}
		status, res = twirpWith(t, token, buildKitAgent, srv.URL, "GetCacheEntryDownloadURL", body)
		if status != 200 || res["ok"] != false {
			t.Fatalf("lookup by BuildKit: status %d, %v; want a miss", status, res)
		}
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("the cache service was asked %d times", n)
	}
	for _, token := range []string{tokenWrite, tokenRead, ""} {
		status, res := twirpWith(t, token, "actions/cache", srv.URL, "GetCacheEntryDownloadURL", body)
		if status != 200 || res["ok"] != false {
			t.Fatalf("lookup: status %d, %v; want a miss from the cache service", status, res)
		}
	}
	if n := lookups.Load(); n != 3 {
		t.Fatalf("the cache service was asked %d times, want 3", n)
	}
}

// backend-cache takes calls and never answers. The save waits for one call, not 3 calls by the
// server and 5 by the client: it ends with ok:false. For a minute the next calls are not made, so
// the job's other cache steps end at once; after that backend-cache is asked again.
func TestBackendThatDoesNotAnswerIsNotAskedAgainForAMinute(t *testing.T) {
	timeout := backendTimeout
	backendTimeout = 200 * time.Millisecond
	t.Cleanup(func() { backendTimeout = timeout })
	var calls atomic.Int32
	hang := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(backend.Close)
	t.Cleanup(func() { close(hang) })
	s, handler := newServer(Options{CacheBackendHost: backend.URL, AuthToken: "token"})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	began := time.Now()
	status, res := twirp(t, srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != http.StatusOK || res["ok"] != false || res["message"] != textNotSaved {
		t.Fatalf("create: status %d, %v", status, res)
	}
	if _, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"k1","version":"v1"}`); res["ok"] != false {
		t.Fatalf("lookup: %v", res)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("backend-cache was asked %d times, want 1", n)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("the save and the lookup took %v, want about one call's time", took)
	}

	// A minute later.
	s.backendDown.Store(0)
	twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"k1","version":"v1"}`)
	if n := calls.Load(); n < 2 {
		t.Errorf("backend-cache was not asked again after the pause")
	}
}

// A connection that backend-cache drops once is not taken as backend-cache being down: the save
// is tried again at once and succeeds.
func TestDroppedConnectionToBackendIsTriedAgain(t *testing.T) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })
	backend := newFakeBackend(t)
	var dropped atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dropped.CompareAndSwap(false, true) {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: front.URL, AuthToken: "token"}))
	t.Cleanup(srv.Close)

	if status, res := twirp(t, srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`); status != http.StatusOK || res["ok"] != true {
		t.Fatalf("create after one dropped connection: status %d, %v", status, res)
	}
}

// The upload buffers go back to the VM once no save needs them, not at the end of the job.
func TestUploadBuffersGoBackWhenIdle(t *testing.T) {
	old := idleFree
	idleFree = 100 * time.Millisecond
	t.Cleanup(func() { idleFree = old })
	backend := newFakeBackend(t)
	s, handler := newServer(Options{CacheBackendHost: backend.URL, AuthToken: "token"})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	file := randomBytes(3 * smallPart)
	_, res := twirp(t, srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	put(t, res["signed_upload_url"].(string), file)
	if status, res := twirp(t, srv.URL, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, len(file))); status != 200 || res["ok"] != true {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if !backend.saved {
		t.Fatal("not saved")
	}
	eventually(t, "the upload buffers to be given back", func() bool { return len(s.idle) == 0 })
}
