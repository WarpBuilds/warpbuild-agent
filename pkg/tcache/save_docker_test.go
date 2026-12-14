package tcache

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const buildKitAgent = "buildkit/v0.35"

// dockerServer is a cache server with a drops file, for the tests of Docker saves.
func dockerServer(t *testing.T, backend *fakeBackend, dropsFile string) string {
	t.Helper()
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token", DropsFile: dropsFile}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func twirpAs(t *testing.T, userAgent, base, method, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+twirpPrefix+method, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// dockerSave saves size bytes the way BuildKit does: create, 1 MiB blocks one after another, the
// block list and a finalize. Every call must succeed, as BuildKit fails the build otherwise.
func dockerSave(t *testing.T, base, key string, size int) {
	t.Helper()
	status, res := twirpAs(t, buildKitAgent, base, "CreateCacheEntry", `{"key":"`+key+`","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create %s: status %d, %v", key, status, res)
	}
	uploadURL := res["signed_upload_url"].(string)
	for i := 0; i*(1<<20) < size; i++ {
		id := make([]byte, 64)
		binary.BigEndian.PutUint32(id[16:], uint32(i))
		url := uploadURL + "&comp=block&blockid=" + base64.URLEncoding.EncodeToString(id)
		put(t, strings.NewReplacer("-", "%2B", "_", "%2F").Replace(url), randomBytes(min(1<<20, size-i*(1<<20))))
	}
	put(t, uploadURL+"&comp=blocklist", nil)
	finalizeDocker(t, base, key, size)
}

func finalizeDocker(t *testing.T, base, key string, size int) {
	t.Helper()
	status, res := twirpAs(t, buildKitAgent, base, "FinalizeCacheEntryUpload", `{"key":"`+key+`","version":"v1","size_bytes":`+strconv.Itoa(size)+`}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("finalize %s: status %d, %v", key, status, res)
	}
}

func wantDrops(t *testing.T, path string, reasons ...string) {
	t.Helper()
	data, _ := os.ReadFile(path)
	if got, want := strings.TrimSpace(string(data)), strings.Join(reasons, "\n"); got != want {
		t.Fatalf("drops file:\n%s\nwant:\n%s", got, want)
	}
}

// A Docker save that storage refuses is answered as done, so the build goes on. Nothing is
// committed, the reason is noted, and the build's cache index is not saved either: it would list
// the layer that is missing.
func TestDockerSaveGivenUpWhenStorageRefuses(t *testing.T) {
	backend := newFakeBackend(t)
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	// The parts of a Docker save go to storage in the background, so the fake is changed under its lock.
	setFailPuts := func(n int) {
		backend.mu.Lock()
		backend.failPuts = n
		backend.mu.Unlock()
	}
	setFailPuts(1000)
	dockerSave(t, base, "buildkit-blob-1-sha256:aaa", 70<<20)
	if backend.saved {
		t.Fatal("a refused layer was committed")
	}
	setFailPuts(0)
	dockerSave(t, base, "index-scope-1-scope", 1000)
	if backend.saved || backend.reserves != 1 {
		t.Fatalf("the index was saved after a layer was given up: saved %v, %d reserves", backend.saved, backend.reserves)
	}
	wantDrops(t, drops, dropRefused, dropEarlier)
}

// With no layer given up, a Docker build saves its layers and its index as before.
func TestDockerSaveKeepsTheIndexWhenNothingWasGivenUp(t *testing.T) {
	backend := newFakeBackend(t)
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	dockerSave(t, base, "buildkit-blob-1-sha256:aaa", 3<<20)
	backend.saved = false // the fake holds one key
	dockerSave(t, base, "index-scope-1-scope", 1000)
	if backend.reserves != 2 || !backend.saved {
		t.Fatalf("want the layer and the index saved: %d reserves, saved %v", backend.reserves, backend.saved)
	}
	wantDrops(t, drops)
}

// A cache server started again in the middle of a Docker save does not know the upload. Its
// blocks and finalize are answered as done, the save is noted, and the index of the job is not
// saved, also by the new server.
func TestDockerSaveAfterARestart(t *testing.T) {
	backend := newFakeBackend(t)
	drops := filepath.Join(t.TempDir(), "drops")
	before := dockerServer(t, backend, drops)
	_, res := twirpAs(t, buildKitAgent, before, "CreateCacheEntry", `{"key":"buildkit-blob-1-sha256:aaa","version":"v1"}`)
	uploadURL := res["signed_upload_url"].(string)

	after := dockerServer(t, backend, drops)
	uploadURL = after + uploadURL[len(before):]
	id := make([]byte, 64)
	put(t, uploadURL+"&comp=block&blockid="+strings.NewReplacer("-", "%2B", "_", "%2F").Replace(base64.URLEncoding.EncodeToString(id)), randomBytes(1<<20))
	put(t, uploadURL+"&comp=blocklist", nil)
	finalizeDocker(t, after, "buildkit-blob-1-sha256:aaa", 1<<20)

	// A third server, started after the save was noted, still keeps the job's index back.
	third := dockerServer(t, backend, drops)
	dockerSave(t, third, "index-scope-1-scope", 1000)
	if backend.saved {
		t.Fatal("something was committed")
	}
	wantDrops(t, drops, dropRestarted, dropEarlier)
}

// A Docker save is tried at backend-cache saveTries times, then given up and answered as done.
func TestDockerSaveWhenTheCacheServiceFails(t *testing.T) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })

	backend := newFakeBackend(t)
	backend.reserveFails = http.StatusServiceUnavailable
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	dockerSave(t, base, "buildkit-blob-1-sha256:aaa", 2<<20)
	if backend.reserves != saveTries {
		t.Fatalf("want %d tries at backend-cache, got %d", saveTries, backend.reserves)
	}
	wantDrops(t, drops, dropNoAnswer)
}

// A Docker save over the limit is answered as done and noted with its own reason.
func TestDockerSaveOverTheLimit(t *testing.T) {
	backend := newFakeBackend(t)
	backend.urls = 1 // room for one part, so a 130 MiB layer is over the limit
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	dockerSave(t, base, "buildkit-blob-1-sha256:aaa", 130<<20)
	if backend.saved {
		t.Fatal("a layer over the limit was committed")
	}
	wantDrops(t, drops, dropTooLarge)
}

// actions/cache is told its save failed: it only warns, and the job log says why.
func TestActionsCacheSaveStillReportsAFailure(t *testing.T) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })

	backend := newFakeBackend(t)
	backend.reserveFails = http.StatusServiceUnavailable
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	// ok:false, not an error status: the client would ask again 5 times.
	status, res := twirpAs(t, "actions/cache-4.0.3", base, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != http.StatusOK || res["ok"] != false || res["message"] != textNotSaved {
		t.Fatalf("create: status %d, %v", status, res)
	}
	wantDrops(t, drops)
}

// A key that another runner is saving now is refused at once for actions/cache. A Docker save of
// it is given up, as the layer may never reach storage.
func TestSaveOfAKeyAnotherRunnerIsSaving(t *testing.T) {
	backend := newFakeBackend(t)
	backend.reserveFails = http.StatusConflict
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	status, res := twirpAs(t, "actions/cache-4.0.3", base, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != http.StatusConflict || res["code"] != "already_exists" {
		t.Fatalf("create: status %d, %v", status, res)
	}
	if backend.reserves != 1 {
		t.Fatalf("want 1 try at backend-cache, got %d", backend.reserves)
	}
	wantDrops(t, drops)

	dockerSave(t, base, "buildkit-blob-1-sha256:aaa", 2<<20)
	wantDrops(t, drops, dropNoAnswer)
}

// The note survives in the file for the job's last hook, one reason per line.
func TestDropsFileHasOneReasonPerLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drops")
	d := newDrops(path)
	d.note("a", dropRefused, nil)
	d.note("b", dropRestarted, nil)
	data, _ := os.ReadFile(path)
	if !bytes.Equal(data, []byte(dropRefused+"\n"+dropRestarted+"\n")) {
		t.Fatalf("drops file: %q", data)
	}
	if !newDrops(path).any.Load() {
		t.Fatal("a server started again does not see the earlier note")
	}
}

// The finalize of an earlier Docker save of a key can come while a newer save of the key runs. It
// is answered as done and noted, and the newer save is still stored.
func TestDockerSaveAStaleFinalizeLeavesTheNewerUpload(t *testing.T) {
	backend := newFakeBackend(t)
	drops := filepath.Join(t.TempDir(), "drops")
	base := dockerServer(t, backend, drops)

	key := "buildkit-blob-1-sha256:aaa"
	_, res := twirpAs(t, buildKitAgent, base, "CreateCacheEntry", `{"key":"`+key+`","version":"v1"}`)
	uploadURL := res["signed_upload_url"].(string)
	finalizeDocker(t, base, key, 1<<20) // the stale one, before any block
	put(t, uploadURL, randomBytes(1<<20))
	finalizeDocker(t, base, key, 1<<20)
	if !backend.saved {
		t.Fatal("the newer save was not stored")
	}
	wantDrops(t, drops, dropIncomplete)
}

// Every byte of a Docker save is in storage once the block list arrives, so the finalize, which
// BuildKit does not try again, only commits and is short.
func TestDockerSaveStoresTheLastPartBeforeTheFinalize(t *testing.T) {
	backend := newFakeBackend(t)
	base := dockerServer(t, backend, filepath.Join(t.TempDir(), "drops"))

	_, res := twirpAs(t, buildKitAgent, base, "CreateCacheEntry", `{"key":"buildkit-blob-1-sha256:aaa","version":"v1"}`)
	uploadURL := res["signed_upload_url"].(string)
	for i := 0; i < 70; i++ {
		id := make([]byte, 64)
		binary.BigEndian.PutUint32(id[16:], uint32(i))
		put(t, strings.NewReplacer("-", "%2B", "_", "%2F").Replace(uploadURL+"&comp=block&blockid="+base64.URLEncoding.EncodeToString(id)), randomBytes(1<<20))
	}
	put(t, uploadURL+"&comp=blocklist", nil)
	backend.mu.Lock()
	stored := 0
	for _, p := range backend.parts {
		stored += len(p)
	}
	backend.mu.Unlock()
	if stored != 70<<20 {
		t.Fatalf("after the block list storage holds %d bytes, want %d", stored, 70<<20)
	}
	finalizeDocker(t, base, "buildkit-blob-1-sha256:aaa", 70<<20)
	if !backend.saved {
		t.Fatal("not committed")
	}
}
