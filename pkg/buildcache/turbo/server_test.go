package turbo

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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/loopback"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/store"
)

const (
	taskKey = "0a1b2c3d4e5f6789"
	tag     = "c2lnbmVkIGJ5IHRoZSByZXBvc2l0b3J5J3Mga2V5"
)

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
	// Turborepo names its team on every call.
	h.url = ts.URL

	return h
}

type answer struct {
	header http.Header
	body   string
	err    error
	status int
}

func (h *harness) do(method, path string, body io.Reader, headers map[string]string) answer {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.url+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer warpbuild")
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

	return answer{status: res.StatusCode, header: res.Header, body: string(b), err: err}
}

func (h *harness) put(key string, data []byte, headers map[string]string) answer {
	h.t.Helper()

	return h.do(http.MethodPut, artifacts+"/"+key+"?slug=warpbuild", bytes.NewReader(data), headers)
}

func (h *harness) get(key string) answer {
	h.t.Helper()

	return h.do(http.MethodGet, artifacts+"/"+key+"?slug=warpbuild", nil, nil)
}

func (h *harness) head(key string) answer {
	h.t.Helper()

	return h.do(http.MethodHead, artifacts+"/"+key+"?slug=warpbuild", nil, nil)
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

// leftovers are the uploads that were given up, which tmp must not keep.
func (h *harness) leftovers() int {
	entries, err := os.ReadDir(filepath.Join(h.root, "tmp"))
	if err != nil {
		h.t.Fatal(err)
	}

	return len(entries)
}

func TestAnArchiveComesBackWithWhatItWasUploadedWith(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.get(taskKey); got.status != http.StatusNotFound || !strings.Contains(got.body, `"code":"not_found"`) {
		t.Fatalf("GET before the upload = %d %s", got.status, got.body)
	}
	if got := h.head(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("HEAD before the upload = %d", got.status)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=0")

	data := bytes.Repeat([]byte("a task's outputs, zstd-compressed\n"), 30<<10)
	sent := map[string]string{headerDuration: "4321", headerTag: tag, headerSHA: "9f2c1d", headerDirtyHash: "77aa", "x-artifact-client-ci": "GITHUB_ACTIONS"}
	if got := h.put(taskKey, data, sent); got.status != http.StatusAccepted || got.body != `{"urls":[]}` {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	h.wantStats(fmt.Sprintf("hits=0 misses=1 read=0 wrote=%d", len(data)))

	for _, read := range []func(string) answer{h.get, h.head} {
		got := read(taskKey)
		if got.status != http.StatusOK || got.err != nil || got.header.Get("Content-Length") != fmt.Sprint(len(data)) {
			t.Fatalf("status %d, Content-Length %s, %v", got.status, got.header.Get("Content-Length"), got.err)
		}
		for _, name := range []string{headerDuration, headerTag, headerSHA, headerDirtyHash} {
			if got.header.Get(name) != sent[name] {
				t.Fatalf("%s came back as %q, want %q", name, got.header.Get(name), sent[name])
			}
		}
		if got.header.Get("x-artifact-client-ci") != "" {
			t.Fatal("a header that says nothing of the archive was kept")
		}
		if got.body != "" && got.body != string(data) {
			t.Fatalf("the body is %d bytes, not the %d uploaded", len(got.body), len(data))
		}
	}
	// A dry run's HEAD is no use of the archive.
	h.wantStats(fmt.Sprintf("hits=1 misses=1 read=%d wrote=%d", len(data), len(data)))

	if got := h.put(taskKey, []byte("a forced rerun"), nil); got.status != http.StatusAccepted {
		t.Fatalf("a second PUT = %d %s", got.status, got.body)
	}
	if got := h.get(taskKey); got.body != "a forced rerun" || got.header.Get(headerTag) != "" || got.header.Get(headerDuration) != "" {
		t.Fatalf("GET after a second upload = %q, tag %q", got.body, got.header.Get(headerTag))
	}
	if got := h.put(taskKey, nil, map[string]string{headerDuration: "0"}); got.status != http.StatusAccepted {
		t.Fatalf("PUT of an empty archive = %d %s", got.status, got.body)
	}
	if got := h.get(taskKey); got.status != http.StatusOK || got.body != "" || got.header.Get(headerDuration) != "0" {
		t.Fatalf("GET of an empty archive = %d %q", got.status, got.body)
	}
	if n := h.leftovers(); n != 0 {
		t.Fatalf("tmp/ keeps %d files", n)
	}
}

func TestCallsThatAreNotAboutAnArchiveLeaveTheDiskAlone(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		h := newHarness(t, readOnly, nil)
		want := `{"status":"enabled"}`
		if readOnly {
			want = `{"status":"enabled","readOnly":true}`
		}
		if got := h.do(http.MethodGet, artifacts+"/status?slug=warpbuild", nil, nil); got.status != http.StatusOK || got.body != want || got.header.Get("Content-Type") != "application/json" {
			t.Fatalf("status = %d %s, want %s", got.status, got.body, want)
		}
		events := `[{"sessionId":"0b9c9f5e-9d0c-4c0e-8f43-4b9d5d0a8a11","source":"REMOTE","event":"MISS","hash":"` + taskKey + `"}]`
		if got := h.do(http.MethodPost, artifacts+"/events?slug=warpbuild", strings.NewReader(events), nil); got.status != http.StatusOK || got.body != "{}" {
			t.Fatalf("events = %d %s", got.status, got.body)
		}
		// Turborepo falls back to HEAD when the batch lookup is not there.
		if got := h.do(http.MethodPost, artifacts+"?slug=warpbuild", strings.NewReader(`{"hashes":["`+taskKey+`"]}`), nil); got.status != http.StatusNotFound {
			t.Fatalf("the batch lookup = %d %s", got.status, got.body)
		}
		for _, path := range []string{artifacts + "/" + taskKey, artifacts + "/events"} {
			got := h.do(http.MethodOptions, path+"?slug=warpbuild", nil, map[string]string{"Access-Control-Request-Method": "PUT"})
			allowed := strings.ToLower(got.header.Get("Access-Control-Allow-Headers"))
			if got.status != http.StatusNoContent || got.header.Get("Location") != "" || !strings.Contains(allowed, "authorization") || !strings.Contains(allowed, headerTag) {
				t.Fatalf("preflight of %s = %d, allows %q, Location %q", path, got.status, allowed, got.header.Get("Location"))
			}
		}
		if got := h.do(http.MethodDelete, artifacts+"/"+taskKey, nil, nil); got.status != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE = %d", got.status)
		}
		if n := h.disk.asked.Load(); n != 0 {
			t.Fatalf("the disk was asked for %d times", n)
		}
		h.wantStats("hits=0 misses=0 read=0 wrote=0")
	}
}

func TestWhatIsNotAnUploadOfTurboreposIsRefused(t *testing.T) {
	h := newHarness(t, false, nil)
	data := []byte("outputs")
	for name, tc := range map[string]struct {
		headers map[string]string
		key     string
	}{
		"a key with a dot":                {key: "a.b"},
		"a key that is too long":          {key: strings.Repeat("f", 129)},
		"a duration that is no number":    {key: taskKey, headers: map[string]string{headerDuration: "soon"}},
		"a duration below zero":           {key: taskKey, headers: map[string]string{headerDuration: "-1"}},
		"a duration that does not fit":    {key: taskKey, headers: map[string]string{headerDuration: "18446744073709551616"}},
		"a tag longer than any signature": {key: taskKey, headers: map[string]string{headerTag: strings.Repeat("A", 601)}},
		"a tag with a space":              {key: taskKey, headers: map[string]string{headerTag: "two words"}},
		"a commit longer than any":        {key: taskKey, headers: map[string]string{headerSHA: strings.Repeat("a", 201)}},
		"an empty dirty hash":             {key: taskKey, headers: map[string]string{headerDirtyHash: ""}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := h.put(tc.key, data, tc.headers); got.status != http.StatusBadRequest || !strings.Contains(got.body, `"code":"bad_request"`) {
				t.Fatalf("PUT = %d %s", got.status, got.body)
			}
		})
	}
	// No read is answered with anything but the archive or "not in the cache".
	for _, read := range []func(string) answer{h.get, h.head} {
		if got := read("a.b"); got.status != http.StatusNotFound {
			t.Fatalf("a read of a key with a dot = %d", got.status)
		}
	}
	if n := h.disk.asked.Load(); n != 0 {
		t.Fatalf("the disk was asked for %d times for what is no upload and no key", n)
	}
	if got := h.get(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("GET after the refused uploads = %d", got.status)
	}
	if n := h.leftovers(); n != 0 {
		t.Fatalf("tmp/ keeps %d files", n)
	}
	h.wantStats("hits=0 misses=2 read=0 wrote=0")
}

func TestOnlyCallsThatNameTheLoopbackAreServed(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(taskKey, []byte("outputs"), nil); got.status != http.StatusAccepted {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	_, port, err := net.SplitHostPort(strings.TrimPrefix(h.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"rebound.example:" + port, "127.0.0.1.nip.io:" + port, "localhost.example"} {
		named := map[string]string{"Host": host}
		if got := h.do(http.MethodPut, artifacts+"/"+taskKey, strings.NewReader("planted"), named); got.status != http.StatusForbidden || !strings.Contains(got.body, `"code":"forbidden"`) {
			t.Fatalf("PUT naming %q = %d %s", host, got.status, got.body)
		}
		for _, path := range []string{artifacts + "/" + taskKey, artifacts + "/status"} {
			if got := h.do(http.MethodGet, path, nil, named); got.status != http.StatusForbidden {
				t.Fatalf("GET %s naming %q = %d %s", path, host, got.status, got.body)
			}
		}
	}
	for _, host := range []string{loopback.Address + ":" + port, "LocalHost:" + port, loopback.Address} {
		if got := h.do(http.MethodGet, artifacts+"/"+taskKey, nil, map[string]string{"Host": host}); got.status != http.StatusOK || got.body != "outputs" {
			t.Fatalf("GET naming %q = %d %q", host, got.status, got.body)
		}
	}
	h.wantStats("hits=3 misses=0 read=21 wrote=7")
}

// A Turborepo before 2.2 states no Content-Length: it sends an upload in chunks.
func TestAnUploadInChunksIsStored(t *testing.T) {
	h := newHarness(t, false, nil)
	data := bytes.Repeat([]byte("sent in chunks\n"), 100<<10)
	got := h.do(http.MethodPut, artifacts+"/"+taskKey+"?slug=warpbuild", io.NopCloser(bytes.NewReader(data)), map[string]string{headerDuration: "104", headerTag: tag})
	if got.status != http.StatusAccepted || got.body != `{"urls":[]}` {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	if got := h.get(taskKey); got.status != http.StatusOK || got.body != string(data) || got.header.Get(headerTag) != tag || got.header.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("GET = %d, %d bytes, tag %q", got.status, len(got.body), got.header.Get(headerTag))
	}
	h.wantStats(fmt.Sprintf("hits=1 misses=0 read=%d wrote=%d", len(data), len(data)))
}

func onDisk(t *testing.T, root string) int64 {
	t.Helper()
	var size int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		// An upload's file can go between the listing and the look at it.
		if err != nil || d == nil {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return size
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))

	return n, err
}

// The 413 comes once the whole upload was taken in: Turborepo counts a connection cut mid-upload as the cache being
// down.
func TestAnUploadThatDoesNotFitIsAnsweredOnceItHasArrived(t *testing.T) {
	// More than a connection's buffers hold.
	data := make([]byte, 32<<20)
	for name, tc := range map[string]struct {
		// free is the room for uploads, beyond what the store keeps back.
		free int64
		// sized says the upload states its size, as Turborepo does from 2.2 on: it is refused before any of it is written.
		sized bool
	}{
		"its size stated": {sized: true, free: int64(len(data)) / 2},
		"sent in chunks":  {free: 0},
		"sent in chunks, with room for a part of it": {free: int64(len(data)) / 2},
	} {
		t.Run(name, func(t *testing.T) {
			// A disk whose free bytes go down as the store writes to it. The store keeps 256 MiB of them back.
			var h *harness
			h = newHarness(t, false, func() (int64, error) { return 256<<20 + tc.free - onDisk(t, h.root), nil })
			body := &countingReader{r: bytes.NewReader(data)}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, h.url+artifacts+"/"+taskKey, body)
			if err != nil {
				t.Fatal(err)
			}
			if tc.sized {
				req.ContentLength = int64(len(data))
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("PUT = %v after %d of %d bytes", err, body.n.Load(), len(data))
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(b), `"code":"too_large"`) || body.n.Load() != int64(len(data)) {
				t.Fatalf("PUT = %d %s after %d of %d bytes", res.StatusCode, b, body.n.Load(), len(data))
			}
			if got := h.get(taskKey); got.status != http.StatusNotFound {
				t.Fatalf("GET of what did not fit = %d", got.status)
			}
			if n := h.leftovers(); n != 0 {
				t.Fatalf("tmp/ keeps %d files", n)
			}
			h.wantStats("hits=0 misses=1 read=0 wrote=0")
		})
	}
}

func TestWithoutItsDiskTheCacheOnlyMisses(t *testing.T) {
	failed := func(h *harness) {
		_ = h.disk.archives.Fail(&os.PathError{Op: "read", Path: "/mnt/warpbuild-cache", Err: syscall.EIO})
	}
	for name, breakDisk := range map[string]func(h *harness){
		"a disk that was not attached": func(h *harness) { h.disk.err = errors.New("the cache disk is not attached: no new disk appeared") },
		"a disk that does not appear":  func(h *harness) { h.disk.never, h.srv.wait = true, 50*time.Millisecond },
		"a disk that failed":           failed,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, false, nil)
			if got := h.put(taskKey, []byte("outputs"), nil); got.status != http.StatusAccepted {
				t.Fatalf("PUT = %d", got.status)
			}
			breakDisk(h)

			if got := h.get(taskKey); got.status != http.StatusNotFound || !strings.Contains(got.body, `"code":"not_found"`) {
				t.Fatalf("GET = %d %s", got.status, got.body)
			}
			if got := h.head(taskKey); got.status != http.StatusNotFound {
				t.Fatalf("HEAD = %d", got.status)
			}
			started := time.Now()
			got := h.put("ffffffffffffffff", bytes.Repeat([]byte("x"), 1<<20), nil)
			if got.status != http.StatusPreconditionFailed || !strings.Contains(got.body, `"code":"cache_unavailable"`) {
				t.Fatalf("PUT = %d %s", got.status, got.body)
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Fatalf("the PUT waited %s for the disk", took)
			}
			if got := h.do(http.MethodGet, artifacts+"/status", nil, nil); got.body != `{"status":"enabled"}` {
				t.Fatalf("status = %s", got.body)
			}
			h.wantStats("hits=0 misses=1 read=0 wrote=7")
		})
	}
}

func damage(t *testing.T, path string, at int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("X"), at); err != nil {
		t.Fatal(err)
	}
}

// The archive's end is held back until the rest matched, so a client never has a whole archive that is not the one
// stored: its download fails, and Turborepo runs the task.
func TestADamagedArchiveIsAFailedDownloadAndThenAMiss(t *testing.T) {
	h := newHarness(t, false, nil)
	data := bytes.Repeat([]byte("0123456789abcdef"), 40<<10)
	if got := h.put(taskKey, data, map[string]string{headerDuration: "9"}); got.status != http.StatusAccepted {
		t.Fatalf("PUT = %d", got.status)
	}
	info, err := os.Stat(h.path(taskKey))
	if err != nil {
		t.Fatal(err)
	}
	damage(t, h.path(taskKey), info.Size()-int64(len(data))/2)

	got := h.get(taskKey)
	if got.status != http.StatusOK || !errors.Is(got.err, io.ErrUnexpectedEOF) || len(got.body) >= len(data) {
		t.Fatalf("GET = %d, %d of %d bytes, %v", got.status, len(got.body), len(data), got.err)
	}
	if got := h.get(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("the next GET = %d", got.status)
	}
	h.wantStats(fmt.Sprintf("hits=0 misses=2 read=0 wrote=%d", len(data)))
	if h.disk.archives.Failed() {
		t.Fatal("one damaged archive turned the cache off")
	}
}

// Nothing of an archive that fits in what is held back has gone out when its check fails, so the answer can still be
// "not in the cache".
func TestASmallDamagedArchiveIsAPlainMiss(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(taskKey, []byte("a small task's log"), map[string]string{headerDuration: "9", headerTag: tag}); got.status != http.StatusAccepted {
		t.Fatalf("PUT = %d", got.status)
	}
	info, err := os.Stat(h.path(taskKey))
	if err != nil {
		t.Fatal(err)
	}
	damage(t, h.path(taskKey), info.Size()-1)

	got := h.get(taskKey)
	if got.status != http.StatusNotFound || got.err != nil || !strings.Contains(got.body, `"code":"not_found"`) || got.header.Get(headerTag) != "" || got.header.Get(headerDuration) != "" {
		t.Fatalf("GET = %d %q, %v, headers %v", got.status, got.body, got.err, got.header)
	}
	if _, err := os.Lstat(h.path(taskKey)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the archive is still there: %v", err)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=18")
}

// talk sends a request as written and returns the answer's first line. The client only stops sending: it still
// listens, so an answer that says the upload was stored would reach it.
func talk(t *testing.T, h *harness, request string) string {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(conn)
	line, _, _ := strings.Cut(string(answer), "\r\n")

	return line
}

func TestAnUploadThatStopsBeforeItsEndIsNotStored(t *testing.T) {
	h := newHarness(t, false, nil)
	head := "PUT " + artifacts + "/" + taskKey + " HTTP/1.1\r\nHost: 127.0.0.1\r\n"
	for name, request := range map[string]string{
		"fewer bytes than it stated":  head + "Content-Length: 1000\r\n\r\n" + strings.Repeat("x", 10),
		"chunks without the last one": head + "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",
		"a chunk that is not one":     head + "Transfer-Encoding: chunked\r\n\r\nzz\r\nhello\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			if line := talk(t, h, request); line != "HTTP/1.1 400 Bad Request" {
				t.Fatalf("answered %q", line)
			}
			if got := h.head(taskKey); got.status != http.StatusNotFound {
				t.Fatalf("HEAD afterwards = %d", got.status)
			}
			if n := h.leftovers(); n != 0 {
				t.Fatalf("tmp/ keeps %d files", n)
			}
		})
	}
	h.wantStats("hits=0 misses=0 read=0 wrote=0")
}

// A refused upload is answered only once all of it has arrived, which a slow client can make last. What it had
// written, and the room set aside for it, are given back at the refusal: other uploads and Bazel's need them.
func TestARefusedUploadGivesItsRoomBackAtOnce(t *testing.T) {
	var full atomic.Bool
	h := newHarness(t, false, func() (int64, error) {
		if full.Load() {
			return 0, nil
		}

		return 1 << 40, nil
	})
	body, send := io.Pipe()
	// A failed check must not leave the server waiting for the rest of the body.
	t.Cleanup(func() { send.Close() })
	answered := make(chan int, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPut, h.url+artifacts+"/"+taskKey, body)
		if err != nil {
			answered <- -1
			return
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- -1
			return
		}
		res.Body.Close()
		answered <- res.StatusCode
	}()
	wait := func(what string, leftovers int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); h.leftovers() != leftovers; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: tmp/ holds %d files, want %d", what, h.leftovers(), leftovers)
			}
		}
	}
	chunk := make([]byte, 300<<10)
	if _, err := send.Write(chunk); err != nil {
		t.Fatal(err)
	}
	wait("the upload under way", 1)
	full.Store(true)
	if _, err := send.Write(chunk); err != nil {
		t.Fatal(err)
	}
	wait("the upload refused, its body still arriving", 0)
	select {
	case code := <-answered:
		t.Fatalf("answered %d before the body ended", code)
	case <-time.After(200 * time.Millisecond):
	}
	send.Close()
	if code := <-answered; code != http.StatusRequestEntityTooLarge {
		t.Fatalf("answered %d", code)
	}
}

// A disk that filled up before it had the archives' folders serves Bazel's store and has no archives.
func TestADiskWithNoRoomForTheArchivesFolders(t *testing.T) {
	h := newHarness(t, false, nil)
	h.disk.archives, h.disk.err = nil, store.ErrNoSpace
	if got := h.get(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("GET = %d %s", got.status, got.body)
	}
	if got := h.head(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("HEAD = %d", got.status)
	}
	if got := h.put(taskKey, []byte("outputs"), nil); got.status != http.StatusRequestEntityTooLarge || !strings.Contains(got.body, `"code":"too_large"`) {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	h.wantStats("hits=0 misses=1 read=0 wrote=0")
}

// turbo runs up to ten transfers at once, and fetches ahead of its tasks.
func TestCallsSideBySide(t *testing.T) {
	h := newHarness(t, false, nil)
	keys := []string{"00000000000000aa", "00000000000000bb", "00000000000000cc", "00000000000000dd"}
	// Every upload of a key is that key's name, over and over: whatever a download gets must be a whole one.
	payload := func(key string, n int) []byte { return bytes.Repeat([]byte(key), n) }
	var torn, failed atomic.Int64
	var calls sync.WaitGroup
	for worker := range 24 {
		calls.Go(func() {
			for round := range 20 {
				key := keys[worker%len(keys)]
				switch (worker/len(keys) + round) % 4 {
				case 0:
					h.put(key, payload(key, 1+worker*500), map[string]string{headerDuration: "1"})
				case 1:
					h.do(http.MethodPut, artifacts+"/"+key, io.NopCloser(bytes.NewReader(payload(key, 9000))), nil)
				case 2:
					h.head(key)
				default:
					got := h.get(key)
					switch {
					case got.status == http.StatusNotFound:
					case got.status != http.StatusOK || got.err != nil:
						failed.Add(1)
					case len(got.body)%len(key) != 0 || strings.ReplaceAll(got.body, key, "") != "":
						torn.Add(1)
					}
				}
			}
		})
	}
	calls.Wait()
	if torn.Load() != 0 || failed.Load() != 0 || h.disk.archives.Failed() || h.leftovers() != 0 {
		t.Fatalf("%d downloads were not a whole upload, %d failed; the disk failed: %t; tmp/ keeps %d files", torn.Load(), failed.Load(), h.disk.archives.Failed(), h.leftovers())
	}
	for _, key := range keys {
		if got := h.get(key); got.status != http.StatusOK || strings.ReplaceAll(got.body, key, "") != "" {
			t.Fatalf("GET %s afterwards = %d, %d bytes", key, got.status, len(got.body))
		}
	}
}

// An earlier job had root in its VM and wrote the disk: what it left as an archive's details never reaches a response.
func TestDetailsNoUploadCouldHaveLeftAreNotSent(t *testing.T) {
	for name, details := range map[string]map[string]string{
		"a tag that sets a header of its own": {headerTag: "x\r\nSet-Cookie: a=b"},
		"a tag longer than any signature":     {headerTag: strings.Repeat("A", 601)},
		"a duration Turborepo cannot read":    {headerDuration: "soon"},
		"one header twice":                    {headerSHA: "aa", "X-Artifact-Sha": "bb"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, false, nil)
			w, err := h.disk.archives.NewWriter(taskKey, 7, details)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte("outputs")); err != nil {
				t.Fatal(err)
			}
			if err := w.Commit(); err != nil {
				t.Fatal(err)
			}
			for _, read := range []func(string) answer{h.head, h.get} {
				got := read(taskKey)
				if got.status != http.StatusNotFound || got.header.Get("Set-Cookie") != "" || got.header.Get(headerTag) != "" {
					t.Fatalf("status %d, headers %v", got.status, got.header)
				}
			}
			if _, err := os.Lstat(h.path(taskKey)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the archive is still there: %v", err)
			}
		})
	}
	h := newHarness(t, false, nil)
	w, err := h.disk.archives.NewWriter(taskKey, 0, map[string]string{"set-cookie": "a=b", headerTag: tag})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := h.get(taskKey); got.status != http.StatusOK || got.header.Get("Set-Cookie") != "" || got.header.Get(headerTag) != tag {
		t.Fatalf("GET = %d, headers %v", got.status, got.header)
	}
}

func TestAnUploadTheClientGivesUpLeavesNothing(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(taskKey, []byte("kept"), nil); got.status != http.StatusAccepted {
		t.Fatalf("PUT = %d", got.status)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	request := "PUT " + artifacts + "/" + taskKey + " HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000000\r\n\r\n" + strings.Repeat("x", 1000)
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); h.leftovers() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the upload never started")
		}
	}
	conn.Close()
	for deadline := time.Now().Add(10 * time.Second); h.leftovers() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("tmp/ keeps %d files of an upload that was given up", h.leftovers())
		}
	}
	if got := h.get(taskKey); got.body != "kept" {
		t.Fatalf("GET = %d %q", got.status, got.body)
	}
	h.wantStats("hits=1 misses=0 read=4 wrote=4")
}

// As with Bazel's calls: what the store cannot explain is taken for the disk failing, and the cache is off for the
// rest of the job. A full disk is not that.
func TestAStoreErrorThatIsNoOnesFaultTurnsTheCacheOff(t *testing.T) {
	h := newHarness(t, false, nil)
	if got := h.put(taskKey, []byte("kept"), nil); got.status != http.StatusAccepted {
		t.Fatalf("PUT = %d", got.status)
	}
	other := "ffffffffffffffff"
	if filepath.Dir(h.path(other)) == filepath.Dir(h.path(taskKey)) {
		t.Fatal("the two keys share a folder")
	}
	if err := os.WriteFile(filepath.Dir(h.path(other)), []byte("in the folder's place"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := h.put(other, []byte("outputs"), nil); got.status != http.StatusPreconditionFailed {
		t.Fatalf("PUT = %d %s", got.status, got.body)
	}
	if !h.disk.archives.Failed() {
		t.Fatal("the cache is still on")
	}
	if got := h.get(taskKey); got.status != http.StatusNotFound {
		t.Fatalf("GET once the cache is off = %d", got.status)
	}
	if n := h.leftovers(); n != 0 {
		t.Fatalf("tmp/ keeps %d files", n)
	}
}
