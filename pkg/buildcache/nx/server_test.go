package nx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

// A task hash as Nx sends it: decimal, 19 or 20 digits.
const hash = "17615622717072653869"

type recorder struct{ hits, misses, read, wrote atomic.Int64 }

func (r *recorder) Hit()          { r.hits.Add(1) }
func (r *recorder) Miss()         { r.misses.Add(1) }
func (r *recorder) Read(n int64)  { r.read.Add(n) }
func (r *recorder) Wrote(n int64) { r.wrote.Add(n) }

func (r *recorder) String() string {
	return fmt.Sprintf("hits=%d misses=%d read=%d wrote=%d", r.hits.Load(), r.misses.Load(), r.read.Load(), r.wrote.Load())
}

type disk struct {
	archives *store.Archives
	err      error
	// never keeps every caller waiting, as a disk that does not appear does.
	never bool
	asked atomic.Int64
}

func (d *disk) Archives(ctx context.Context) (*store.Archives, error) {
	d.asked.Add(1)
	if d.never {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	return d.archives, d.err
}

type harness struct {
	t     *testing.T
	root  string
	disk  *disk
	stats *recorder
	srv   *Server
	url   string
}

func newHarness(t *testing.T, readOnly bool, free func() (int64, error)) *harness {
	t.Helper()
	root := t.TempDir()
	archives, err := store.OpenArchives(root, nil, free)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, root: root, disk: &disk{archives: archives}, stats: &recorder{}}
	h.srv = New(h.disk, h.stats, readOnly)
	ts := httptest.NewServer(h.srv.HTTP().Handler)
	t.Cleanup(ts.Close)
	h.url = ts.URL

	return h
}

type response struct {
	header http.Header
	body   string
	err    error
	status int
}

func (h *harness) do(method, path string, body io.Reader, headers map[string]string) response {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.url+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if host, ok := headers["Host"]; ok {
		req.Host = host
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)

	return response{status: res.StatusCode, header: res.Header, body: string(b), err: err}
}

func (h *harness) put(key string, data []byte) response {
	h.t.Helper()

	return h.do(http.MethodPut, cachePath+"/"+key, bytes.NewReader(data), nil)
}

func (h *harness) get(key string) response {
	h.t.Helper()

	return h.do(http.MethodGet, cachePath+"/"+key, nil, nil)
}

func (h *harness) wantStats(want string) {
	h.t.Helper()
	if got := h.stats.String(); got != want {
		h.t.Fatalf("stats: %s, want %s", got, want)
	}
}

func (h *harness) path(key string) string {
	sum := sha256.Sum256([]byte(key))

	return filepath.Join(h.root, "archives", fmt.Sprintf("%02x", sum[0]), key)
}

func (h *harness) leftovers() int {
	entries, err := os.ReadDir(filepath.Join(h.root, "tmp"))
	if err != nil {
		h.t.Fatal(err)
	}

	return len(entries)
}

// Nx before 24.1.1 stops the whole run on any other answer.
func (h *harness) wantNxAnswer(got response, method string) {
	h.t.Helper()
	allowed := map[string][]int{
		http.MethodGet: {http.StatusOK, http.StatusNotFound},
		http.MethodPut: {http.StatusOK, http.StatusForbidden, http.StatusConflict},
	}[method]
	if !slices.Contains(allowed, got.status) || got.err != nil {
		h.t.Fatalf("%s answered %d (%v), which stops Nx before 24.1.1: %s", method, got.status, got.err, got.body)
	}
}

func TestAMissAnUploadAndAHit(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.get(hash); got.status != http.StatusNotFound || got.body != "not in the cache" {
		t.Fatalf("GET before the upload = %d %q", got.status, got.body)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=0")

	data := bytes.Repeat([]byte("a task's outputs, as a gzip tar\n"), 40<<10)
	if got := h.do(http.MethodPut, cachePath+"/"+hash, bytes.NewReader(data), map[string]string{"Authorization": "Bearer any token"}); got.status != http.StatusOK || got.body != "" {
		t.Fatalf("PUT = %d %q", got.status, got.body)
	}
	h.wantStats(fmt.Sprintf("hits=0 misses=1 read=0 wrote=%d", len(data)))

	got := h.get(hash)
	if got.status != http.StatusOK || got.err != nil || got.body != string(data) {
		t.Fatalf("GET = %d, %d bytes, %v", got.status, len(got.body), got.err)
	}
	if got.header.Get("Content-Type") != "application/octet-stream" || got.header.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("headers: %v", got.header)
	}
	// A HEAD only asks whether the archive is there.
	if got := h.do(http.MethodHead, cachePath+"/"+hash, nil, nil); got.status != http.StatusOK || got.header.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("HEAD = %d, Content-Length %s", got.status, got.header.Get("Content-Length"))
	}
	h.wantStats(fmt.Sprintf("hits=1 misses=1 read=%d wrote=%d", len(data), len(data)))
	if h.leftovers() != 0 {
		t.Fatal("tmp keeps a file")
	}
}

// Nx asks that a stored task's outputs are never replaced. It passes over the 409 without a word.
func TestASecondUploadOfAHashIsAConflict(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(hash, []byte("first")); got.status != http.StatusOK {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	if got := h.put(hash, []byte("a forced rerun's outputs")); got.status != http.StatusConflict {
		t.Fatalf("a second PUT = %d %s", got.status, got.body)
	}
	if got := h.get(hash); got.body != "first" {
		t.Fatalf("GET after a second upload = %q", got.body)
	}
	h.wantStats("hits=1 misses=0 read=5 wrote=5")
	if h.leftovers() != 0 {
		t.Fatal("tmp keeps the refused upload")
	}
}

func TestUploadsOfOneHashAtOnceStoreOne(t *testing.T) {
	h := newHarness(t, false, nil)
	const uploads = 8
	codes := make([]int, uploads)
	var wg sync.WaitGroup
	for i := range uploads {
		wg.Go(func() { codes[i] = h.put(hash, fmt.Appendf(nil, "upload %d", i)).status })
	}
	wg.Wait()
	slices.Sort(codes)
	if codes[0] != http.StatusOK || codes[1] != http.StatusConflict || codes[uploads-1] != http.StatusConflict {
		t.Fatalf("answers %v, want one 200 and the rest 409", codes)
	}
}

// The disk of a job that does not save it is thrown away, and an upload costs the task its time: Nx passes over the
// 403 at once, from 20.8 to 24.1.1.
func TestAReadOnlyJobsUploadsAreRefused(t *testing.T) {
	h := newHarness(t, true, nil)
	big := bytes.Repeat([]byte("x"), 4<<20)
	for _, data := range [][]byte{[]byte("outputs"), big} {
		got := h.put(hash, data)
		if got.status != http.StatusForbidden {
			t.Fatalf("PUT of %d bytes = %d %s", len(data), got.status, got.body)
		}
		h.wantNxAnswer(got, http.MethodPut)
	}
	if asked := h.disk.asked.Load(); asked != 0 {
		t.Fatalf("a read-only job's uploads asked for the disk %d times", asked)
	}
	if _, err := os.Lstat(h.path(hash)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the upload was stored: %v", err)
	}
	h.wantStats("hits=0 misses=0 read=0 wrote=0")

	w, err := h.disk.archives.NewWriter(hash, 6, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("stored")); err != nil {
		t.Fatal(err)
	}
	if err := w.CommitNew(); err != nil {
		t.Fatal(err)
	}
	if got := h.get(hash); got.status != http.StatusOK || got.body != "stored" {
		t.Fatalf("a read-only job's GET = %d %q", got.status, got.body)
	}
}

// Before 24.1.1, Nx stops the run on an archive it cannot read, and on a body that ends short of its length. An
// archive that no longer matches is not sent at all, however large: it is a miss, and the next upload replaces it.
func TestADamagedArchiveIsAMiss(t *testing.T) {
	for name, size := range map[string]int{"small": 100, "larger than what WriteTo holds back": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, false, nil)
			data := bytes.Repeat([]byte{'o'}, size)
			if got := h.put(hash, data); got.status != http.StatusOK {
				t.Fatalf("PUT = %d", got.status)
			}
			f, err := os.OpenFile(h.path(hash), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt([]byte("X"), int64(4<<10+size-1)); err != nil {
				t.Fatal(err)
			}
			f.Close()

			got := h.get(hash)
			if got.status != http.StatusNotFound || got.body != "not in the cache" {
				t.Fatalf("GET of a damaged archive = %d, %d bytes", got.status, len(got.body))
			}
			h.wantNxAnswer(got, http.MethodGet)
			if _, err := os.Lstat(h.path(hash)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the damaged archive is kept: %v", err)
			}
			if got := h.put(hash, []byte("rebuilt")); got.status != http.StatusOK {
				t.Fatalf("PUT after the miss = %d", got.status)
			}
			if got := h.get(hash); got.body != "rebuilt" {
				t.Fatalf("GET = %q", got.body)
			}
			if h.disk.archives.Failed() {
				t.Fatal("a damaged archive turned the disk off")
			}
		})
	}
}

func TestEveryFailureIsAnAnswerNxPassesOver(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*harness)
		key   string
		free  func() (int64, error)
	}{
		"the disk is not attached":    {setup: func(h *harness) { h.disk.err = errors.New("the cache disk is not attached: no device") }},
		"no room for Nx's folders":    {setup: func(h *harness) { h.disk.archives, h.disk.err = nil, store.ErrNoSpace }},
		"the disk failed":             {setup: func(h *harness) { _ = h.disk.archives.Fail(&os.PathError{Op: "read", Path: "x", Err: syscall.EIO}) }},
		"no room for the upload":      {free: func() (int64, error) { return 1 << 20, nil }},
		"the disk cannot tell a room": {free: func() (int64, error) { return 0, &os.PathError{Op: "statfs", Path: "x", Err: syscall.EIO} }},
		"a hash with a dot":           {key: "1.2"},
		"a hash too long":             {key: strings.Repeat("7", 200)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, false, tc.free)
			if tc.setup != nil {
				tc.setup(h)
			}
			key := hash
			if tc.key != "" {
				key = tc.key
			}
			put := h.put(key, bytes.Repeat([]byte("outputs"), 1000))
			h.wantNxAnswer(put, http.MethodPut)
			if put.status == http.StatusOK {
				t.Fatalf("PUT = %d", put.status)
			}
			get := h.get(key)
			h.wantNxAnswer(get, http.MethodGet)
			if get.status != http.StatusNotFound {
				t.Fatalf("GET = %d", get.status)
			}
			if h.disk.archives != nil && h.leftovers() != 0 {
				t.Fatal("tmp keeps the refused upload")
			}
		})
	}
}

// A read that waits for a disk that does not come is a miss once the wait is over: Nx before 24.1.1 has no timeout of
// its own.
func TestAReadThatWaitsTooLongForTheDiskIsAMiss(t *testing.T) {
	h := newHarness(t, false, nil)
	h.disk.never = true
	h.srv.wait = 50 * time.Millisecond
	started := time.Now()
	if got := h.get(hash); got.status != http.StatusNotFound {
		t.Fatalf("GET = %d", got.status)
	}
	if got := h.put(hash, []byte("outputs")); got.status != http.StatusForbidden {
		t.Fatalf("PUT = %d", got.status)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the two calls took %s", took)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=0")
}

// Nx states the length of every upload; anything else that comes is taken as it comes.
func TestAnUploadWithoutALengthIsStored(t *testing.T) {
	h := newHarness(t, false, nil)
	data := bytes.Repeat([]byte("sent in chunks\n"), 10<<10)
	if got := h.do(http.MethodPut, cachePath+"/"+hash, io.NopCloser(bytes.NewReader(data)), nil); got.status != http.StatusOK {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	if got := h.get(hash); got.body != string(data) {
		t.Fatalf("GET = %d bytes", len(got.body))
	}
}

func TestAnUploadCutShortIsNotStored(t *testing.T) {
	h := newHarness(t, false, nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "PUT %s/%s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000\r\n\r\nonly part of it", cachePath, hash); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for h.leftovers() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if h.leftovers() != 0 {
		t.Fatal("tmp keeps the upload that was cut short")
	}
	if got := h.get(hash); got.status != http.StatusNotFound {
		t.Fatalf("GET = %d %q", got.status, got.body)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=0")
}

func TestOnlyRequestsNamingTheLoopbackAreServed(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(hash, []byte("outputs")); got.status != http.StatusOK {
		t.Fatalf("PUT = %d", got.status)
	}
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(h.url, "http://"))
	for _, host := range []string{"rebound.example:" + port, "127.0.0.1.nip.io:" + port, "localhost.example"} {
		named := map[string]string{"Host": host}
		if got := h.do(http.MethodPut, cachePath+"/1", strings.NewReader("planted"), named); got.status != http.StatusForbidden {
			t.Fatalf("PUT naming %q = %d %s", host, got.status, got.body)
		}
		if got := h.do(http.MethodGet, cachePath+"/"+hash, nil, named); got.status != http.StatusForbidden {
			t.Fatalf("GET naming %q = %d %s", host, got.status, got.body)
		}
	}
	// Every Nx from 20.8 to 24.1.1 names 127.0.0.1 and the port.
	for _, host := range []string{"127.0.0.1:" + port, "LocalHost:" + port, "127.0.0.1"} {
		if got := h.do(http.MethodGet, cachePath+"/"+hash, nil, map[string]string{"Host": host}); got.status != http.StatusOK || got.body != "outputs" {
			t.Fatalf("GET naming %q = %d %q", host, got.status, got.body)
		}
	}
	if _, err := os.Lstat(h.path("1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an upload that named another site was stored")
	}
}
