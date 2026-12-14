package tcache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
)

// startRestore runs the server against a fake backend-cache that knows one key, "hit", and a fake
// storage that serves file with Range support.
func startRestore(t *testing.T, file []byte, limitMBPerSec ...int) string {
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		var req proxy.GetCacheRequest
		json.NewDecoder(r.Body).Decode(&req)
		if req.CacheKey != "hit" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"sub_code":"NFE_001","message":"cache miss"}`)
			return
		}
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			Provider:   proxy.ProviderR2,
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit-matched"},
		})
	})
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			t.Errorf("storage was asked for the whole file in one request")
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)
	backendURL = backend.URL

	opts := Options{CacheBackendHost: backend.URL, AuthToken: "token"}
	if len(limitMBPerSec) > 0 {
		opts.DownloadLimitMBPerSec = limitMBPerSec[0]
	}
	srv := httptest.NewServer(newHandler(opts))
	t.Cleanup(srv.Close)
	return srv.URL
}

func get(t *testing.T, url string, header ...string) (*http.Response, []byte) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func TestRestore(t *testing.T) {
	// Big enough for many pieces, with a last piece that is not full.
	file := randomBytes(10*pieceSize + 12345)
	base := startRestore(t, file)

	status, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"miss","restore_keys":["miss"],"version":"v1"}`)
	if status != 200 || res["ok"] != false || res["signed_download_url"] != "" {
		t.Fatalf("miss: status %d, %v", status, res)
	}

	status, res = twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"hit","restore_keys":null,"version":"v1"}`)
	if status != 200 || res["ok"] != true || res["matched_key"] != "hit-matched" {
		t.Fatalf("hit: status %d, %v", status, res)
	}
	url := res["signed_download_url"].(string)
	if !strings.HasPrefix(url, base+"/download/") {
		t.Fatalf("unexpected download url %s", url)
	}

	// The whole file: one reply with Content-Length.
	resp, body := get(t, url)
	if resp.StatusCode != 200 || resp.ContentLength != int64(len(file)) || !bytes.Equal(body, file) {
		t.Fatalf("full download: status %d, Content-Length %d, %d bytes", resp.StatusCode, resp.ContentLength, len(body))
	}

	// A resume, with either header.
	from := 3*pieceSize + 7
	resp, body = get(t, url, "Range", fmt.Sprintf("bytes=%d-", from))
	if resp.StatusCode != 206 || !bytes.Equal(body, file[from:]) ||
		resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", from, len(file)-1, len(file)) {
		t.Fatalf("resume: status %d, Content-Range %q, %d bytes", resp.StatusCode, resp.Header.Get("Content-Range"), len(body))
	}
	resp, body = get(t, url, "x-ms-range", "bytes=10-19")
	if resp.StatusCode != 206 || !bytes.Equal(body, file[10:20]) {
		t.Fatalf("x-ms-range: status %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestRestoreEmptyFile(t *testing.T) {
	base := startRestore(t, nil)
	_, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	resp, body := get(t, res["signed_download_url"].(string))
	if resp.StatusCode != 200 || len(body) != 0 {
		t.Fatalf("empty file: status %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestReady(t *testing.T) {
	base := startRestore(t, nil)
	resp, err := http.Post(base+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ready with backend up: %v, %v", resp, err)
	}

	// A backend that does not know this runner means not ready, though it answers.
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"IIP","message":"Cache meta invalid"}`)
	}))
	defer unknown.Close()
	srvUnknown := httptest.NewServer(newHandler(Options{CacheBackendHost: unknown.URL, AuthToken: "token"}))
	defer srvUnknown.Close()
	resp, err = http.Post(srvUnknown.URL+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ready with a backend that does not know the runner: %v, %v", resp, err)
	}

	// A backend that cannot be reached means not ready.
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: "http://127.0.0.1:1", AuthToken: "token"}))
	defer srv.Close()
	resp, err = http.Post(srv.URL+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ready with backend down: %v, %v", resp, err)
	}
}

// Every call to backend-cache says it comes from this cache server, and the ready check's lookup
// says it is one, so dashboards can count it apart from cache misses.
func TestBackendCallsSayTheyComeFromTheCacheServer(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen[string(body)] = r.Header.Get(clientHeader)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"code":%q,"message":"Cache miss"}`, cacheMissCode)
	}))
	defer backend.Close()
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token"}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ready: %v, %v", resp, err)
	}
	twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"deps","version":"v1"}`)

	mu.Lock()
	defer mu.Unlock()
	for body, header := range seen {
		want := "1"
		if strings.Contains(body, "warpbuild-ready-check") {
			want = "ready-check"
		}
		if header != want {
			t.Errorf("call %s: %s = %q, want %q", body, clientHeader, header, want)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("backend saw %d calls, want 2: %v", len(seen), seen)
	}
}

func TestLocalCaller(t *testing.T) {
	addrs := func(list ...string) (out []netip.Addr) {
		for _, a := range list {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	// Every address of the VM. 10.90.16.146 and 2001:db8::5 are on the network card that other
	// VMs share, so their networks are not in inside.
	own := addrs("127.0.0.1", "10.90.16.146", "2001:db8::5", "172.17.0.1", "172.18.0.1")
	inside := []netip.Prefix{
		netip.MustParsePrefix("172.17.0.1/16"), // Docker's default network
		netip.MustParsePrefix("172.18.0.1/16"), // the network of a container job
	}
	for caller, want := range map[string]bool{
		"127.0.0.1":           true, // the job hook
		"::1":                 true,
		"10.90.16.146":        true, // a step on the VM calling the VM's address
		"::ffff:10.90.16.146": true,
		"172.17.0.2":          true,  // BuildKit's container
		"172.18.0.3":          true,  // a step of a container job
		"10.90.16.147":        false, // a neighbour VM
		"2001:db8::99":        false, // a neighbour on the VM's second address
		"fe80::1%eth0":        false,
		"8.8.8.8":             false,
	} {
		if got := localCaller(netip.MustParseAddr(caller), own, inside); got != want {
			t.Errorf("localCaller(%s) = %v, want %v", caller, got, want)
		}
	}
	if localCaller(netip.Addr{}, own, inside) {
		t.Error("an unparsed caller address must be refused")
	}
}

func TestGuardRefusesOtherAddresses(t *testing.T) {
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for addr, want := range map[string]int{"127.0.0.1:5000": 200, "203.0.113.9:5000": 403, "": 403} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("caller %q: status %d, want %d", addr, rec.Code, want)
		}
	}
}

func TestRestoreDownloadLimit(t *testing.T) {
	// 60 MB at 20 MB/s must take about 3 s, shared by all the pieces fetched at once.
	file := randomBytes(60_000_000)
	base := startRestore(t, file, 20)
	_, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)

	began := time.Now()
	_, body := get(t, res["signed_download_url"].(string))
	took := time.Since(began)
	if !bytes.Equal(body, file) {
		t.Fatalf("got %d bytes, want %d", len(body), len(file))
	}
	if took < 2500*time.Millisecond || took > 10*time.Second {
		t.Errorf("60 MB at 20 MB/s took %v, want about 3 s", took)
	}
}

func TestForward(t *testing.T) {
	// One server stands in for GitHub. The backup address and the one the job hook gives differ
	// in their path only, as both must be on GitHub's own host.
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.Path)
	}))
	defer github.Close()
	call := "/twirp/github.actions.results.api.v1.ArtifactService/CreateArtifact"

	// No address at all: the call cannot be forwarded.
	none := httptest.NewServer(newHandler(Options{}))
	defer none.Close()
	if resp, _ := get(t, none.URL+call); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("no address: status %d", resp.StatusCode)
	}

	// Before the job hook has called, as after a restart in the middle of a job: the backup.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // a miss is all the ready check needs
		fmt.Fprint(w, `{"sub_code":"NFE_001","message":"cache miss"}`)
	}))
	defer backend.Close()
	handler := newHandler(Options{CacheBackendHost: backend.URL, GitHubResultsURL: github.URL + "/backup/"})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	if _, body := get(t, srv.URL+call); string(body) != "/backup"+call {
		t.Fatalf("before ready: %q", body)
	}

	// The address decides where the job's GitHub token goes. An address that is not GitHub's is
	// refused, and so is a caller that is not on the VM itself, such as a container.
	for _, address := range []string{"https://attacker.example/", "http://169.254.169.254/", "https://***-receiver.actions.githubusercontent.com/"} {
		if resp, _ := http.Post(srv.URL+"/_warpbuild/ready", "text/plain", strings.NewReader(address)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("ready with %s: status %d", address, resp.StatusCode)
		}
	}
	fromContainer := httptest.NewRequest(http.MethodPost, "/_warpbuild/ready", strings.NewReader(github.URL+"/real/"))
	fromContainer.RemoteAddr = "172.17.0.2:40000"
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, fromContainer)
	if refused.Code != http.StatusForbidden {
		t.Fatalf("ready from a container: status %d", refused.Code)
	}
	if _, body := get(t, srv.URL+call); string(body) != "/backup"+call {
		t.Fatalf("after refused ready calls: %q", body)
	}

	// After the job hook has called: the address it gave.
	http.Post(srv.URL+"/_warpbuild/ready", "text/plain", strings.NewReader(github.URL+"/real/"))
	if _, body := get(t, srv.URL+call); string(body) != "/real"+call {
		t.Fatalf("after ready: %q", body)
	}

	// A cache call that is not JSON, as from sccache, goes to GitHub's cache too.
	for _, method := range []string{"CreateCacheEntry", "FinalizeCacheEntryUpload", "GetCacheEntryDownloadURL"} {
		resp, err := http.Post(srv.URL+twirpPrefix+method, "application/protobuf", strings.NewReader("\n\x01k"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "/real"+twirpPrefix+method {
			t.Fatalf("%s as protobuf: %q", method, body)
		}
	}
}

func TestRestoreStalledPiece(t *testing.T) {
	// Storage hangs on one request: headers, then nothing. The piece must be fetched again, and
	// the client must never wait 5 s for data, which is when the cache step gives up.
	file := randomBytes(6 * pieceSize)
	var requests atomic.Int32
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 3 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(file)))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	began := time.Now()
	_, body := get(t, res["signed_download_url"].(string))
	if !bytes.Equal(body, file) {
		t.Fatalf("got %d bytes, want %d", len(body), len(file))
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the download took %v with one stalled piece, want well under the 20 s the stall lasts", took)
	}
	// Six pieces and one retry. A slow machine can add retries of healthy pieces.
	if n := requests.Load(); n < 7 {
		t.Errorf("storage got %d requests, want at least 7: six pieces and one retry", n)
	}
}

// Storage is slow on one piece for every try, longer than the 5 s after which the cache step gives
// up on a download with no data. The client must still get data all the way, and the whole file.
func TestRestoreSlowPieceKeepsTheClientWaiting(t *testing.T) {
	// The second piece and a later one: the first piece is sent before the others are asked for.
	for _, slowPiece := range []int{1, 2} {
		t.Run(fmt.Sprintf("piece %d", slowPiece+1), func(t *testing.T) { restoreSlowPiece(t, slowPiece) })
	}
}

func restoreSlowPiece(t *testing.T, slowPiece int) {
	file := randomBytes(4 * pieceSize)
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	began := time.Now()
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), fmt.Sprintf("bytes=%d-", slowPiece*pieceSize)) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Until(began.Add(7 * time.Second))):
			}
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	resp, err := http.Get(res["signed_download_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body []byte
	var longest time.Duration
	buf := make([]byte, 32<<10)
	for last := time.Now(); ; last = time.Now() {
		n, err := resp.Body.Read(buf)
		longest = max(longest, time.Since(last))
		body = append(body, buf[:n]...)
		if err != nil {
			break
		}
	}
	if !bytes.Equal(body, file) {
		t.Fatalf("got %d bytes, want %d", len(body), len(file))
	}
	if longest > 4*time.Second {
		t.Errorf("the client waited %v for data, and gives up after 5 s", longest)
	}
}

func TestRestoreHeadAndPastTheEnd(t *testing.T) {
	file := randomBytes(3 * pieceSize)
	base := startRestore(t, file)
	_, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	url := res["signed_download_url"].(string)

	// A HEAD gets the size and no body.
	resp, err := http.Head(url)
	if err != nil || resp.StatusCode != 200 || resp.ContentLength != int64(len(file)) {
		t.Fatalf("HEAD: %v, %v", resp, err)
	}
	// A resume at the end of the file.
	if resp, _ := get(t, url, "Range", fmt.Sprintf("bytes=%d-", len(file))); resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("resume past the end: status %d", resp.StatusCode)
	}
}

func TestRestoreStuckClientDoesNotBlockOthers(t *testing.T) {
	// More pieces than there are slots, so a download that held its slots would hold them all.
	smallVM(t)
	file := randomBytes((8 + 4) * pieceSize)
	base := startRestore(t, file)
	_, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	url := res["signed_download_url"].(string)

	// A client that asks for the file and never reads it.
	stuck, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Body.Close()
	time.Sleep(500 * time.Millisecond)

	done := make(chan []byte, 1)
	go func() {
		_, body := get(t, url)
		done <- body
	}()
	select {
	case body := <-done:
		if !bytes.Equal(body, file) {
			t.Fatalf("got %d bytes, want %d", len(body), len(file))
		}
	// Without the fix this never finishes, so the wait can be long enough for a slow machine.
	case <-time.After(time.Minute):
		t.Fatal("a second download did not finish while another client was stuck")
	}
}

func TestRestoreRefreshesAnOldLink(t *testing.T) {
	old := linkRefreshAfter
	linkRefreshAfter = 300 * time.Millisecond
	defer func() { linkRefreshAfter = old }()

	file := randomBytes(2 * pieceSize)
	var lookups atomic.Int32
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		// Each lookup gives a new link, and only the newest one works.
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: fmt.Sprintf("%s/storage/%d", backendURL, lookups.Add(1))},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	mux.HandleFunc("GET /storage/{n}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("n") != fmt.Sprint(lookups.Load()) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	lookups.Add(1) // the first link has expired by the time the client uses the address
	time.Sleep(400 * time.Millisecond)
	if resp, body := get(t, res["signed_download_url"].(string)); resp.StatusCode != 200 || !bytes.Equal(body, file) {
		t.Fatalf("download with an old link: status %d, %d bytes", resp.StatusCode, len(body))
	}
}

// In forward-only mode the job hook is told "not ready", and every call, cache calls too, goes to GitHub.
func TestForwardOnly(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "github "+r.URL.Path)
	}))
	defer github.Close()
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: "http://127.0.0.1:1", GitHubResultsURL: github.URL + "/", ForwardOnly: true}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ready in forward-only mode: %v, %v", resp, err)
	}
	for _, path := range []string{
		"/twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL",
		"/twirp/github.actions.results.api.v1.ArtifactService/CreateArtifact",
	} {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "github "+path {
			t.Errorf("%s: got %q, want it forwarded to GitHub", path, body)
		}
	}
}

// Another job can save the same key while this one downloads it, which replaces the file in
// storage. The download must then stop short: the start of one file and the rest of another must
// never reach the client as a complete file.
func TestRestoreStopsWhenTheFileIsReplaced(t *testing.T) {
	first, second := randomBytes(40<<20), randomBytes(40<<20)
	var requests atomic.Int64

	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			Provider:   proxy.ProviderR2,
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		// The file is replaced right after its first piece is read.
		file, etag := first, `"first"`
		if requests.Add(1) > 1 {
			file, etag = second, `"second"`
		}
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token"}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	resp, err := http.Get(res["signed_download_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil && len(body) == len(first) {
		t.Fatalf("the client got a complete file made of two files")
	}
	if !bytes.HasPrefix(first, body) {
		t.Fatalf("the client got bytes of the second file")
	}
}

func TestHealth(t *testing.T) {
	for _, forwardOnly := range []bool{false, true} {
		srv := httptest.NewServer(newHandler(Options{ForwardOnly: forwardOnly}))
		resp, body := get(t, srv.URL+"/_warpbuild/health")
		srv.Close()
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Errorf("forward only %v: status %d, body %q", forwardOnly, resp.StatusCode, body)
		}
	}
}

// The agent keeps the port's socket and hands it to every server it starts. A call made while no
// server runs is not refused: it waits on the socket, and the next server answers it.
func TestCallWaitsOnTheAgentsSocketForTheNextServer(t *testing.T) {
	t.Cleanup(func() { debug.SetMemoryLimit(math.MaxInt64) })
	agent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socket, err := agent.(*net.TCPListener).File()
	agent.Close()
	if err != nil {
		t.Skipf("no file for a socket on this system: %v", err)
	}
	defer socket.Close()
	start := func() (stop func()) {
		l, err := net.FileListener(socket)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() { stopped <- Start(ctx, Options{Listener: l}) }()
		return func() {
			cancel()
			if err := <-stopped; err != nil {
				t.Errorf("the server stopped with: %v", err)
			}
		}
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	call := func() string {
		resp, err := client.Get("http://" + agent.Addr().String() + "/_warpbuild/health")
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return strings.TrimSpace(string(body))
	}

	stop := start()
	if got := call(); got != "ok" {
		t.Fatalf("with a server running: %q", got)
	}
	stop()

	answer := make(chan string, 1)
	go func() { answer <- call() }()
	select {
	case got := <-answer:
		t.Fatalf("a call with no server running did not wait: %q", got)
	case <-time.After(300 * time.Millisecond):
	}
	stop = start()
	defer stop()
	if got := <-answer; got != "ok" {
		t.Fatalf("the call that waited got %q from the next server", got)
	}
}

// A server started again in the middle of a job forwards to the address the job hook gave the
// last one, not to the backup.
func TestGitHubAddressSurvivesARestart(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, r.URL.Path)
	}))
	defer github.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"sub_code":"NFE_001","message":"cache miss"}`)
	}))
	defer backend.Close()
	call := "/twirp/github.actions.results.api.v1.ArtifactService/CreateArtifact"
	opts := Options{CacheBackendHost: backend.URL, GitHubResultsURL: github.URL + "/backup/", GitHubURLFile: filepath.Join(t.TempDir(), "github-url")}

	first := httptest.NewServer(newHandler(opts))
	if resp, err := http.Post(first.URL+"/_warpbuild/ready", "text/plain", strings.NewReader(github.URL+"/real/")); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ready: %v %v", resp, err)
	}
	first.Close()

	again := httptest.NewServer(newHandler(opts))
	defer again.Close()
	if _, body := get(t, again.URL+call); string(body) != "/real"+call {
		t.Fatalf("after a restart: %q", body)
	}

	// A file that does not hold GitHub's address is not used.
	if err := os.WriteFile(opts.GitHubURLFile, []byte("https://attacker.example/"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := httptest.NewServer(newHandler(opts))
	defer other.Close()
	if _, body := get(t, other.URL+call); string(body) != "/backup"+call {
		t.Fatalf("with an address that is not GitHub's: %q", body)
	}
}

// Storage refuses one piece several times in a row, more than a piece used to be tried. The piece
// is tried again after a short wait each time, and the client gets the whole file.
func TestRestorePieceRefusedSeveralTimes(t *testing.T) {
	file := randomBytes(4 * pieceSize)
	var refused atomic.Int32
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), fmt.Sprintf("bytes=%d-", 2*pieceSize)) && refused.Load() < failTries {
			refused.Add(1)
			http.Error(w, "slow down", http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	_, body := get(t, res["signed_download_url"].(string))
	if !bytes.Equal(body, file) {
		t.Fatalf("got %d bytes, want %d", len(body), len(file))
	}
	if n := refused.Load(); n != failTries {
		t.Errorf("storage refused the piece %d times, want %d", n, failTries)
	}
}

// Storage cuts one piece short and does not say how much it sends. The piece is fetched again,
// and the client gets the whole file with no hole in it.
func TestRestorePieceCutShort(t *testing.T) {
	file := randomBytes(4 * pieceSize)
	var asked atomic.Int32
	mux := http.NewServeMux()
	var backendURL string
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: backendURL + "/storage/file"},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "hit"},
		})
	})
	mux.HandleFunc("GET /storage/file", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), fmt.Sprintf("bytes=%d-", 2*pieceSize)) && asked.Add(1) == 1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", 2*pieceSize, 3*pieceSize-1, len(file)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(file[2*pieceSize : 2*pieceSize+pieceSize/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	})
	backend := httptest.NewServer(mux)
	defer backend.Close()
	backendURL = backend.URL
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"hit","version":"v1"}`)
	_, body := get(t, res["signed_download_url"].(string))
	if !bytes.Equal(body, file) {
		t.Fatalf("got %d bytes, want the %d of the file", len(body), len(file))
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("storage was asked for the cut piece %d times, want 2", n)
	}
}

// lookup asks the server for a download address as userAgent. It returns the status, the
// Retry-After header and the body.
func lookup(t *testing.T, srvURL, userAgent string) (int, string, map[string]any) {
	req, _ := http.NewRequest(http.MethodPost, srvURL+twirpPrefix+"GetCacheEntryDownloadURL", strings.NewReader(`{"key":"k","version":"v1"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, resp.Header.Get("Retry-After"), out
}

// lookupBackend is a backend-cache whose n-th /get is answered by answer(n). It counts the calls.
func lookupBackend(t *testing.T, answer func(n int32, w http.ResponseWriter)) (string, *atomic.Int32) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) { answer(calls.Add(1), w) })
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL}))
	t.Cleanup(srv.Close)
	return srv.URL, &calls
}

func lookupMiss(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprint(w, `{"sub_code":"NFE_001","message":"cache miss"}`)
}

func lookupHit(w http.ResponseWriter) {
	json.NewEncoder(w).Encode(proxy.GetCacheResponse{
		S3:         &proxy.S3GetCacheResponse{PreSignedURL: "http://storage.invalid/file"},
		CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: "k"},
	})
}

// A key that is not there is a miss at once, for every client: backend-cache is asked one time.
func TestLookupMissIsNotTriedAgain(t *testing.T) {
	for _, client := range []string{"actions/cache", "buildkit/v0.26"} {
		srv, calls := lookupBackend(t, func(_ int32, w http.ResponseWriter) { lookupMiss(w) })
		status, _, res := lookup(t, srv, client)
		if status != http.StatusOK || res["ok"] != false || calls.Load() != 1 {
			t.Errorf("%s: status %d, answer %v after %d calls, want a miss after 1", client, status, res, calls.Load())
		}
	}
}

// backend-cache fails a lookup once. It is asked again, and the client gets its hit.
func TestLookupTriedAgainAfterAFailure(t *testing.T) {
	srv, calls := lookupBackend(t, func(n int32, w http.ResponseWriter) {
		if n == 1 {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		lookupHit(w)
	})
	status, _, res := lookup(t, srv, "actions/cache")
	if status != http.StatusOK || res["ok"] != true || calls.Load() != 2 {
		t.Errorf("status %d, answer %v after %d calls, want a hit after 2", status, res, calls.Load())
	}
}

// backend-cache keeps failing. BuildKit, which ends the build on a miss of a layer, is told to
// ask again. When the failures go on past lookupPatience it gets a miss, as before. When
// backend-cache is back, the patience starts anew.
func TestLookupFailureTellsBuildKitToAskAgain(t *testing.T) {
	patience := lookupPatience
	t.Cleanup(func() { lookupPatience = patience })
	var up atomic.Bool
	srv, calls := lookupBackend(t, func(_ int32, w http.ResponseWriter) {
		if up.Load() {
			lookupHit(w)
			return
		}
		http.Error(w, "down", http.StatusBadGateway)
	})
	status, again, _ := lookup(t, srv, "buildkit/v0.26")
	if status != http.StatusTooManyRequests || again != lookupAgain || calls.Load() != saveTries {
		t.Errorf("status %d, Retry-After %q after %d calls, want 429 and %q after %d", status, again, calls.Load(), lookupAgain, saveTries)
	}
	lookupPatience = 0
	if status, _, res := lookup(t, srv, "buildkit/v0.26"); status != http.StatusOK || res["ok"] != false {
		t.Errorf("past the patience: status %d, answer %v, want a miss", status, res)
	}
	lookupPatience = patience
	up.Store(true)
	if status, _, res := lookup(t, srv, "buildkit/v0.26"); status != http.StatusOK || res["ok"] != true {
		t.Errorf("backend-cache is back: status %d, answer %v, want a hit", status, res)
	}
	up.Store(false)
	if status, _, _ := lookup(t, srv, "buildkit/v0.26"); status != http.StatusTooManyRequests {
		t.Errorf("a new failure: status %d, want 429", status)
	}
}

// backend-cache keeps failing. actions/cache gets a miss and the job goes on.
func TestLookupFailureIsAMissForActionsCache(t *testing.T) {
	srv, calls := lookupBackend(t, func(_ int32, w http.ResponseWriter) { http.Error(w, "down", http.StatusInternalServerError) })
	status, _, res := lookup(t, srv, "actions/cache")
	if status != http.StatusOK || res["ok"] != false || calls.Load() != saveTries {
		t.Errorf("status %d, answer %v after %d calls, want a miss after %d", status, res, calls.Load(), saveTries)
	}
}

// smallVM makes the servers of a test run as on a VM of 2 GB, which has 8 places. The test's
// files can then be small.
func smallVM(t *testing.T) {
	vmOf(t, 2<<30)
}

func TestPlacesFollowTheVMsMemory(t *testing.T) {
	for memory, want := range map[uint64]int{
		0:        16, // not known
		1 << 30:  8,
		4 << 30:  10,
		7 << 30:  17,
		16 << 30: 32,
		64 << 30: 32,
	} {
		if got := placesFor(memory); got != want {
			t.Errorf("%d MiB of memory: %d places, want %d", memory>>20, got, want)
		}
	}
	// The limit must have room for what downloads hold: the places, a piece for each of 8
	// downloads, and the tries next to slow pieces.
	for places, tries := range map[int]int{8: 1, 10: 1, 17: 2, 32: 4} {
		if limit, held := memoryLimit(places), int64(places+8+tries)*pieceSize; limit < held+256<<20 {
			t.Errorf("%d places: a limit of %d MiB, and 8 downloads alone hold %d MiB", places, limit>>20, held>>20)
		}
	}
}

// pieceStorage is a fake backend-cache and storage for downloads that are watched: every key is
// a file of zeros, and the requests for its pieces after the first are counted while they run.
type pieceStorage struct {
	*httptest.Server
	mu      sync.Mutex
	running map[string]int // key -> requests in flight
	most    int            // the most requests that were in flight at once, over all keys
	asked   int            // requests so far
	firsts  int            // requests for a first piece so far
	// firstsRunning is the requests for a first piece in flight, mostFirsts the most there were.
	firstsRunning, mostFirsts int
	// waitFirst is called without mu before a first piece is answered.
	waitFirst func()
	// broken is a key whose pieces after the first storage refuses.
	broken string
	// arrived is called with mu held when a request has come in, done when it has been answered.
	// wait is called without mu before a request is answered.
	arrived, done func(key string, last bool)
	wait          func(key string)
	// perSecond is how many bytes a second storage sends on each request, 0 for no limit.
	perSecond int
}

// ReadAt makes zeros, see save_test.go, also a file of zeros that holds no memory.
func (zeros) ReadAt(p []byte, _ int64) (int, error) {
	clear(p)
	return len(p), nil
}

// pacedWriter sends an answer at perSecond bytes a second.
type pacedWriter struct {
	http.ResponseWriter
	perSecond, sent int
	began           time.Time
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	for done := 0; done < len(p); {
		n, err := w.ResponseWriter.Write(p[done:min(done+32<<10, len(p))])
		done, w.sent = done+n, w.sent+n
		if err != nil {
			return done, err
		}
		w.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(time.Until(w.began.Add(time.Duration(w.sent) * time.Second / time.Duration(w.perSecond))))
	}
	return len(p), nil
}

func newPieceStorage(t *testing.T, sizes map[string]int) *pieceStorage {
	p := &pieceStorage{running: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/cache/get", func(w http.ResponseWriter, r *http.Request) {
		var req proxy.GetCacheRequest
		json.NewDecoder(r.Body).Decode(&req)
		json.NewEncoder(w).Encode(proxy.GetCacheResponse{
			S3:         &proxy.S3GetCacheResponse{PreSignedURL: p.URL + "/storage/" + req.CacheKey},
			CacheEntry: &proxy.CacheEntry{CacheUserGivenKey: req.CacheKey},
		})
	})
	mux.HandleFunc("GET /storage/{key}", func(w http.ResponseWriter, r *http.Request) {
		key, size := r.PathValue("key"), sizes[r.PathValue("key")]
		if p.perSecond > 0 {
			w = &pacedWriter{ResponseWriter: w, perSecond: p.perSecond, began: time.Now()}
		}
		if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			last := strings.HasSuffix(r.Header.Get("Range"), fmt.Sprintf("-%d", size-1))
			p.mu.Lock()
			p.running[key]++
			p.asked++
			total := 0
			for _, n := range p.running {
				total += n
			}
			p.most = max(p.most, total)
			if p.arrived != nil {
				p.arrived(key, last)
			}
			p.mu.Unlock()
			if p.wait != nil {
				p.wait(key)
			}
			defer func() {
				p.mu.Lock()
				p.running[key]--
				if p.done != nil {
					p.done(key, last)
				}
				p.mu.Unlock()
			}()
			if key == p.broken {
				http.Error(w, "broken", http.StatusInternalServerError)
				return
			}
		} else {
			p.mu.Lock()
			p.firsts++
			p.firstsRunning++
			p.mostFirsts = max(p.mostFirsts, p.firstsRunning)
			p.mu.Unlock()
			if p.waitFirst != nil {
				p.waitFirst()
			}
			defer func() {
				p.mu.Lock()
				p.firstsRunning--
				p.mu.Unlock()
			}()
		}
		http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(zeros{}, 0, int64(size)))
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// fetch downloads key and returns how many bytes came.
func (p *pieceStorage) fetch(t *testing.T, base, key string) int64 {
	n, _ := p.fetchTimed(t, base, key)
	return n
}

// fetchTimed downloads key and returns how many bytes came, and the longest time the client got
// no bytes.
func (p *pieceStorage) fetchTimed(t *testing.T, base, key string) (int64, time.Duration) {
	_, res := twirp(t, base, "GetCacheEntryDownloadURL", fmt.Sprintf(`{"key":%q,"version":"v1"}`, key))
	resp, err := http.Get(res["signed_download_url"].(string))
	if err != nil {
		t.Error(err)
		return 0, 0
	}
	defer resp.Body.Close()
	var got int64
	var longest time.Duration
	buf := make([]byte, 256<<10)
	for last := time.Now(); ; last = time.Now() {
		n, err := resp.Body.Read(buf)
		longest = max(longest, time.Since(last))
		got += int64(n)
		if err != nil {
			return got, longest
		}
	}
}

// eventually waits until ok says yes, and fails the test when it does not in 10 seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 s for %s", what)
		}
	}
}

// heap is the memory the test's process holds in use, in bytes.
func heap() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// vmOf makes the servers of a test run as on a VM with this much memory.
func vmOf(t *testing.T, memory uint64) {
	old := vmMemory
	vmMemory = func() uint64 { return memory }
	t.Cleanup(func() { vmMemory = old })
}

// A link that carries less than the pieces a download may ask for at once: the VM's download
// limit here, a busy host or slow storage in real life. The download asks for no more than the
// link carries, no piece is fetched twice, and the client gets bytes all the way.
func TestRestoreSlowLink(t *testing.T) {
	for _, c := range []struct{ limitMB, mostAtOnce int }{{15, 12}, {150, 32}} {
		t.Run(fmt.Sprintf("%d MB a second", c.limitMB), func(t *testing.T) {
			vmOf(t, 16<<30)
			const count = 36
			storage := newPieceStorage(t, map[string]int{"big": count * pieceSize})
			srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL, DownloadLimitMBPerSec: c.limitMB}))
			defer srv.Close()

			began := time.Now()
			n, longest := storage.fetchTimed(t, srv.URL, "big")
			took := time.Since(began)
			if n != count*pieceSize {
				t.Fatalf("got %d bytes, want %d", n, count*pieceSize)
			}
			storage.mu.Lock()
			defer storage.mu.Unlock()
			t.Logf("took %v, %d requests after the first piece, %d at once, longest wait of the client %v", took.Round(time.Millisecond), storage.asked, storage.most, longest.Round(time.Millisecond))
			if ideal := time.Duration(count*pieceSize/c.limitMB) * time.Microsecond; took > ideal*13/10 {
				t.Errorf("the download took %v, and the link carries it in %v", took, ideal)
			}
			if storage.most > c.mostAtOnce {
				t.Errorf("%d pieces were asked for at once, want at most %d", storage.most, c.mostAtOnce)
			}
			if storage.asked > count-1+2 {
				t.Errorf("storage got %d requests for %d pieces", storage.asked, count-1)
			}
			if longest > 5*time.Second {
				t.Errorf("the client waited %v for data, and gives up after 5 s", longest)
			}
		})
	}
}

// Storage sends data that was never read slowly on each connection, and more connections bring
// more. The download asks for many pieces at once soon, and no piece is fetched twice for taking
// long.
func TestRestoreSlowStreamsGetManyAtOnce(t *testing.T) {
	vmOf(t, 16<<30)
	const count = 16
	storage := newPieceStorage(t, map[string]int{"unread": count * pieceSize})
	// A piece takes 4 seconds.
	storage.perSecond = pieceSize / 4
	began := time.Now()
	var many time.Duration
	storage.arrived = func(key string, _ bool) {
		if storage.running[key] == 12 && many == 0 {
			many = time.Since(began)
		}
	}
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	n := storage.fetch(t, srv.URL, "unread")
	took := time.Since(began)
	if n != count*pieceSize {
		t.Fatalf("got %d bytes, want %d", n, count*pieceSize)
	}
	storage.mu.Lock()
	defer storage.mu.Unlock()
	t.Logf("took %v, 12 pieces at once after %v, %d requests after the first piece, %d at once", took.Round(time.Millisecond), many.Round(time.Millisecond), storage.asked, storage.most)
	// The first piece takes 4 seconds, and the 15 after it 4 seconds more when they come together.
	if many == 0 || many > 6*time.Second {
		t.Errorf("12 pieces were asked for at once after %v, want soon after the first piece's 4 s", many)
	}
	if took > 12*time.Second {
		t.Errorf("the download took %v, want about 8 s: one piece at a time takes 64 s", took)
	}
	if storage.asked != count-1 {
		t.Errorf("storage got %d requests for %d pieces", storage.asked, count-1)
	}
}

// Every request brings 1 MiB a second, however many there are: too slow for the speed to ask for
// more than 2 pieces at once. The download still finds that more pieces bring more, and asks for
// many at once.
func TestRestoreVerySlowStreamsGetManyAtOnce(t *testing.T) {
	vmOf(t, 16<<30)
	const count = 12
	storage := newPieceStorage(t, map[string]int{"unread": count * pieceSize})
	storage.perSecond = 1 << 20
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	began := time.Now()
	n := storage.fetch(t, srv.URL, "unread")
	took := time.Since(began)
	if n != count*pieceSize {
		t.Fatalf("got %d bytes, want %d", n, count*pieceSize)
	}
	storage.mu.Lock()
	defer storage.mu.Unlock()
	t.Logf("took %v, %d requests after the first piece, %d at once", took.Round(time.Millisecond), storage.asked, storage.most)
	if storage.most < 8 {
		t.Errorf("%d pieces were asked for at once, want 8 or more", storage.most)
	}
	if took > 60*time.Second {
		t.Errorf("the download took %v, want about 41 s: two pieces at a time take 104 s", took)
	}
	if storage.asked != count-1 {
		t.Errorf("storage got %d requests for %d pieces", storage.asked, count-1)
	}
}

// A download that runs alone asks for its whole share from its start, and never for more: its
// own piece and half of the VM's 8 places.
func TestRestoreOpensItsWindowFromTheStart(t *testing.T) {
	smallVM(t)
	// 12 pieces of 16 MiB.
	size := 12 * 16 << 20
	storage := newPieceStorage(t, map[string]int{"alone": size})
	// Storage answers no piece until 5 are asked for at once, or 2 seconds have passed.
	full := make(chan struct{})
	storage.arrived = func(key string, _ bool) {
		if storage.running[key] == 5 {
			select {
			case <-full:
			default:
				close(full)
			}
		}
	}
	var gaveUp atomic.Bool
	storage.wait = func(string) {
		select {
		case <-full:
		case <-time.After(2 * time.Second):
			gaveUp.Store(true)
		}
	}
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	if n := storage.fetch(t, srv.URL, "alone"); n != int64(size) {
		t.Fatalf("got %d bytes, want %d", n, size)
	}
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if gaveUp.Load() {
		t.Errorf("the download did not ask for 5 pieces at once from its start")
	}
	if storage.most > 5 {
		t.Errorf("%d pieces were asked for at once, and the download's share is 5", storage.most)
	}
	if storage.asked != 11 {
		t.Errorf("storage was asked for %d pieces after the first, want 11 of 16 MiB", storage.asked)
	}
}

// The VM's download limit can hold every piece under the speed that counts as slow. No piece is
// fetched twice for that.
func TestRestoreNoSecondTryUnderTheDownloadLimit(t *testing.T) {
	// 6 downloads share 1 MB a second for 6 seconds: about 170 kB a second each.
	sizes := map[string]int{}
	for i := range 6 {
		sizes[fmt.Sprint(i)] = 1_000_000
	}
	storage := newPieceStorage(t, sizes)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL, DownloadLimitMBPerSec: 1}))
	defer srv.Close()

	var wg sync.WaitGroup
	for key, size := range sizes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n := storage.fetch(t, srv.URL, key); n != int64(size) {
				t.Errorf("got %d bytes, want %d", n, size)
			}
		}()
	}
	wg.Wait()
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if storage.firsts != len(sizes) {
		t.Errorf("storage got %d requests for %d files of one piece", storage.firsts, len(sizes))
	}
}

// A download with few pieces left takes no more places than it has pieces to ask for.
func TestRestoreTakesNoPlacesItCannotUse(t *testing.T) {
	smallVM(t)
	// 5 pieces: the first, and 4 that are asked for at once. One of those places is the download's own.
	size := 5 * pieceSize
	storage := newPieceStorage(t, map[string]int{"short": size})
	asked, checked := make(chan struct{}), make(chan struct{})
	storage.arrived = func(key string, _ bool) {
		if storage.running[key] == 4 {
			close(asked)
		}
	}
	storage.wait = func(string) { <-checked }
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	done := make(chan int64, 1)
	go func() { done <- storage.fetch(t, srv.URL, "short") }()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Error("the download did not ask for its 4 pieces at once")
	}
	if n := len(s.budget); n != 3 {
		t.Errorf("a download with 4 pieces left holds %d places of the budget, want 3", n)
	}
	close(checked)
	if n := <-done; n != int64(size) {
		t.Fatalf("got %d bytes, want %d", n, size)
	}
}

// A download that started alone holds half of the places and its own. When two more start, the
// first gives places back until each has a third, and no more than the VM's places are ever in
// flight.
func TestRestoreDownloadsShareThePlaces(t *testing.T) {
	smallVM(t)
	sizes := map[string]int{"first": 16 * pieceSize, "second": 12 * pieceSize, "third": 12 * pieceSize}
	storage := newPieceStorage(t, sizes)
	// The first download's pieces wait until the others are there.
	alone, all := make(chan struct{}), make(chan struct{})
	// The downloads share from when the pieces that the first asked for alone are done, until
	// another download ends. mostFirst is the most pieces of the first in flight in that time,
	// of the sharedAsks it asked for.
	var sharing bool
	var firstDone, mostFirst, sharedAsks int
	storage.arrived = func(key string, _ bool) {
		if key == "first" && storage.running[key] == 5 && firstDone == 0 {
			close(alone)
		}
		if key == "first" && sharing {
			sharedAsks++
			mostFirst = max(mostFirst, storage.running[key])
		}
	}
	storage.done = func(key string, last bool) {
		if key == "first" {
			firstDone++
			sharing = sharing || firstDone == 5
		} else if last {
			sharing = false
		}
	}
	storage.wait = func(string) {
		<-all
		time.Sleep(50 * time.Millisecond)
	}
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	var wg sync.WaitGroup
	got := map[string]*int64{"first": new(int64), "second": new(int64), "third": new(int64)}
	start := func(key string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*got[key] = storage.fetch(t, srv.URL, key)
		}()
	}
	start("first")
	select {
	case <-alone:
	case <-time.After(10 * time.Second):
		close(all)
		t.Fatal("a download that runs alone did not ask for 5 pieces at once")
	}
	start("second")
	start("third")
	eventually(t, "the three downloads to run", func() bool { return s.running.Load() == 3 })
	close(all)
	wg.Wait()

	for key, n := range got {
		if *n != int64(sizes[key]) {
			t.Errorf("%s download: got %d bytes, want %d", key, *n, sizes[key])
		}
	}
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if sharedAsks == 0 {
		t.Errorf("the first download asked for no piece while the three ran")
	}
	if mostFirst > 3 {
		t.Errorf("the first download had %d pieces in flight next to two others, want at most 3", mostFirst)
	}
	if storage.most > 8 {
		t.Errorf("%d pieces were in flight at once, and the VM has 8 places", storage.most)
	}
}

// A small file takes the memory of its bytes, not of a whole piece, and so does a HEAD. A full
// piece takes the memory of one piece.
func TestRestoreSmallDownloadsTakeLittleMemory(t *testing.T) {
	sizes := map[string]int{"big": 3 * pieceSize}
	for i := range 64 {
		sizes[fmt.Sprint(i)] = 1000
	}
	storage := newPieceStorage(t, sizes)
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"big","version":"v1"}`)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var wg sync.WaitGroup
	for key, size := range sizes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if size != 1000 {
				if resp, err := http.Head(res["signed_download_url"].(string)); err != nil || resp.ContentLength != int64(size) {
					t.Errorf("HEAD: %v, %v", resp, err)
				}
			} else if n := storage.fetch(t, srv.URL, key); n != int64(size) {
				t.Errorf("got %d bytes, want %d", n, size)
			}
		}()
	}
	wg.Wait()
	runtime.ReadMemStats(&after)
	if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 32 {
		t.Errorf("64 downloads of 1000 bytes and a HEAD took %d MiB of new memory", used)
	}

	link := &storageLink{url: storage.URL + "/storage/big", issued: time.Now()}
	data, _, _, err := s.fetchPieceOnce(t.Context(), link, 0, pieceSize-1, new(atomic.Int64), new(progress))
	if err != nil || len(data) != pieceSize || cap(data) != pieceSize {
		t.Errorf("a full piece: %d bytes in memory for %d, want %d: %v", len(data), cap(data), pieceSize, err)
	}
}

// Many downloads at once hold no more pieces than the VM's places and one for each download.
func TestRestoreManyDownloadsStayInTheirMemory(t *testing.T) {
	smallVM(t)
	sizes := map[string]int{}
	for i := range 8 {
		sizes[fmt.Sprint(i)] = 6 * pieceSize
	}
	storage := newPieceStorage(t, sizes)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	// What is in use after a collection is what the downloads hold.
	runtime.GC()
	runtime.GC()
	base, most, done := heap(), int64(0), make(chan struct{})
	var watch sync.WaitGroup
	watch.Add(1)
	go func() {
		defer watch.Done()
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
				runtime.GC()
				most = max(most, heap()-base)
			}
		}
	}()
	var wg sync.WaitGroup
	for key, size := range sizes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n := storage.fetch(t, srv.URL, key); n != int64(size) {
				t.Errorf("got %d bytes, want %d", n, size)
			}
		}()
	}
	wg.Wait()
	close(done)
	watch.Wait()
	// 8 places, 8 downloads and one try next to a slow piece. The pieces that wait to be used
	// again are among them. One piece more is room for all the rest.
	t.Logf("held %d MiB", most>>20)
	if limit := int64(8+8+1+1) * pieceSize; most > limit {
		t.Errorf("8 downloads at once held %d MiB, want at most %d MiB", most>>20, limit>>20)
	}
}

// After the last download the memory of its pieces is given back, not kept for minutes.
func TestRestoreGivesMemoryBackWhenIdle(t *testing.T) {
	old := idleFree
	idleFree = 100 * time.Millisecond
	defer func() { idleFree = old }()
	size := 8 * pieceSize
	storage := newPieceStorage(t, map[string]int{"big": size})
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	runtime.GC()
	runtime.GC()
	base := heap()
	if n := storage.fetch(t, srv.URL, "big"); n != int64(size) {
		t.Fatalf("got %d bytes, want %d", n, size)
	}
	eventually(t, "the memory of the pieces to be given back", func() bool { return heap() < base+pieceSize })
}

// After a burst of downloads the pieces that wait to be used again are given back, also while a
// slow download is still open.
func TestRestoreGivesMemoryBackWhileADownloadIsOpen(t *testing.T) {
	smallVM(t)
	old := idleFree
	idleFree = 100 * time.Millisecond
	defer func() { idleFree = old }()
	sizes := map[string]int{"slow": 12 * pieceSize}
	for i := range 4 {
		sizes[fmt.Sprint(i)] = 6 * pieceSize
	}
	storage := newPieceStorage(t, sizes)
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// A client that stops reading: its download stays open.
	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"slow","version":"v1"}`)
	slow, err := http.Get(res["signed_download_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Body.Close()
	io.CopyN(io.Discard, slow.Body, 2*pieceSize)

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			storage.fetch(t, srv.URL, fmt.Sprint(i))
		}()
	}
	wg.Wait()
	eventually(t, "the pieces that wait to be given back", func() bool { return len(s.pieces) == 0 })
	if n := s.running.Load(); n != 1 {
		t.Errorf("%d downloads are open, want the slow one", n)
	}
}

// However a download ends, it leaves no place, slot or try taken.
func TestRestorePlacesComeBack(t *testing.T) {
	smallVM(t)
	sizes := map[string]int{"ranged": 6 * pieceSize, "empty": 0, "cancelled": 12 * pieceSize, "failed": 6 * pieceSize, "stalled": 12 * pieceSize}
	storage := newPieceStorage(t, sizes)
	storage.broken = "failed"
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	open := func(key string, header ...string) *http.Response {
		_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", fmt.Sprintf(`{"key":%q,"version":"v1"}`, key))
		req, _ := http.NewRequest(http.MethodGet, res["signed_download_url"].(string), nil)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	ranged := open("ranged", "Range", "bytes=100-")
	if n, _ := io.Copy(io.Discard, ranged.Body); n != int64(sizes["ranged"]-100) {
		t.Errorf("ranged: got %d bytes, want %d", n, sizes["ranged"]-100)
	}
	ranged.Body.Close()
	for _, key := range []string{"empty", "failed"} {
		if n := storage.fetch(t, srv.URL, key); key == "failed" && n >= int64(sizes[key]) {
			t.Errorf("failed: got the whole file from storage that refuses its pieces")
		}
	}
	// A client that goes away in the middle.
	cancelled := open("cancelled")
	io.CopyN(io.Discard, cancelled.Body, 1<<20)
	cancelled.Body.Close()
	// A client that stops reading, and goes away when the download's window is full.
	stalled := open("stalled")
	defer stalled.Body.Close()
	io.CopyN(io.Discard, stalled.Body, 2*pieceSize)
	eventually(t, "the stalled download to fill its window", func() bool { return len(s.budget) == 4 })
	stalled.Body.Close()

	eventually(t, "every place, slot and try to come back", func() bool {
		return s.running.Load() == 0 && len(s.budget) == 0 && len(s.slots) == 0 && len(s.spare) == 0
	})
}

// A client that stops reading keeps the pieces its download has. A second download still gets
// its share of the places.
func TestRestoreStalledClientLeavesOthersTheirShare(t *testing.T) {
	// 16 places: a download's share is 8, and its own piece.
	vmOf(t, 6400<<20)
	sizes := map[string]int{"stalled": 40 * pieceSize, "second": 12 * pieceSize}
	storage := newPieceStorage(t, sizes)
	// Storage answers no piece of the second download until 8 are asked for at once, or the
	// test has run for 15 seconds.
	full, tooLate := make(chan struct{}), time.Now().Add(15*time.Second)
	storage.arrived = func(key string, _ bool) {
		if key == "second" && storage.running[key] == 8 {
			close(full)
		}
	}
	var gaveUp atomic.Bool
	storage.wait = func(key string) {
		if key != "second" {
			return
		}
		select {
		case <-full:
		case <-time.After(time.Until(tooLate)):
			gaveUp.Store(true)
		}
	}
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	_, res := twirp(t, srv.URL, "GetCacheEntryDownloadURL", `{"key":"stalled","version":"v1"}`)
	stalled, err := http.Get(res["signed_download_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Body.Close()
	io.CopyN(io.Discard, stalled.Body, 2*pieceSize)
	eventually(t, "the stalled download to take its places", func() bool { return len(s.budget) >= 8 })

	if n := storage.fetch(t, srv.URL, "second"); n != int64(sizes["second"]) {
		t.Fatalf("got %d bytes, want %d", n, sizes["second"])
	}
	if gaveUp.Load() {
		t.Errorf("next to a download whose client stopped reading, a second one did not get 8 pieces at once")
	}
}

// When every piece is slow, only a few get a second try next to them: each one holds a piece of
// memory more, and storage that is slow for all is not faster on another connection.
func TestRestoreFewTriesNextToSlowPieces(t *testing.T) {
	smallVM(t)
	size := 6 * pieceSize
	storage := newPieceStorage(t, map[string]int{"slow": size})
	// Storage answers no piece until the download has looked at its tries once.
	answer := make(chan struct{})
	storage.wait = func(string) { <-answer }
	time.AfterFunc(slowAfter+1500*time.Millisecond, func() { close(answer) })
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: storage.URL}))
	defer srv.Close()

	if n := storage.fetch(t, srv.URL, "slow"); n != int64(size) {
		t.Fatalf("got %d bytes, want %d", n, size)
	}
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if storage.most != 6 {
		t.Errorf("%d requests were in flight at once, want 6: the download's 5 pieces and the VM's one try more", storage.most)
	}
}

// The first piece of a download takes a slot like every other piece, so many downloads that
// start at once ask storage for no more than the VM's places.
func TestRestoreFirstPiecesTakeSlots(t *testing.T) {
	smallVM(t)
	sizes := map[string]int{}
	for i := range 12 {
		sizes[fmt.Sprint(i)] = 1000
	}
	storage := newPieceStorage(t, sizes)
	answer := make(chan struct{})
	storage.waitFirst = func() { <-answer }
	s, handler := newServer(Options{CacheBackendHost: storage.URL})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	// Also when the test gives up, so the server can close.
	release := sync.OnceFunc(func() { close(answer) })
	defer release()

	var wg sync.WaitGroup
	for key := range sizes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			storage.fetch(t, srv.URL, key)
		}()
	}
	eventually(t, "the 12 downloads to run with every slot taken", func() bool { return s.running.Load() == 12 && len(s.slots) == 8 })
	release()
	wg.Wait()
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if storage.mostFirsts > 8 {
		t.Errorf("%d first pieces were asked for at once, and the VM has 8 places", storage.mostFirsts)
	}
}
