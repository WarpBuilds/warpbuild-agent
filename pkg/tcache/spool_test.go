package tcache

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// startSpooledSave starts a save on a server that writes saves to dir before storage has them.
func startSpooledSave(t *testing.T, dir string) (*fakeBackend, string, string) {
	t.Helper()
	free, keepFree := spoolFreeMin, keepFreeMin
	spoolFreeMin, keepFreeMin = 0, 0
	t.Cleanup(func() { spoolFreeMin, keepFreeMin = free, keepFree })

	backend := newFakeBackend(t)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token", SpoolDir: dir, EarlySaves: true}))
	t.Cleanup(srv.Close)
	status, res := twirp(t, srv.URL, "CreateCacheEntry", `{"key":"k1","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create: status %d, %v", status, res)
	}
	return backend, srv.URL, res["signed_upload_url"].(string)
}

// sendBlocks sends blocks the way actions/cache does, and its block list.
func sendBlocks(t *testing.T, uploadURL string, blocks [][]byte) {
	t.Helper()
	for i, b := range blocks {
		id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s%012d", "4c7a2e8e-11f6-4a0c-9d3c-5b5e3a1f0b77", i))
		put(t, uploadURL+"&comp=block&blockid="+id, b)
	}
	put(t, uploadURL+"&comp=blocklist", []byte("<BlockList></BlockList>"))
}

// waitSaves asks the server to wait for its saves, as the agent does at the end of the job.
func waitSavesAt(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.Post(base+WaitSavesPath, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wait-saves: status %d: %s", resp.StatusCode, body)
	}
	return string(body)
}

// spooledFiles is how many blocks are on disk in dir.
func spooledFiles(t *testing.T, dir string) int {
	blocks, err := filepath.Glob(filepath.Join(dir, "block-*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(blocks)
}

// A save is answered once it is on disk, reaches storage in the background, and a restore of the
// same key in the job is served from the copy on disk, whole and in ranges.
func TestSpooledSaveAndLocalRestore(t *testing.T) {
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	blocks := [][]byte{randomBytes(partSize), randomBytes(20 << 20)}
	file := bytes.Join(blocks, nil)
	sendBlocks(t, uploadURL, blocks)

	status, res := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, len(file)))
	if status != 200 || res["ok"] != true {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=0") {
		t.Fatalf("wait-saves: %s", got)
	}
	if !bytes.Equal(backend.file(t), file) {
		t.Fatalf("stored file differs from what was uploaded")
	}
	wantEqualParts(t, backend, 5)

	// The fake backend has no /get: a restore that reached it would be a miss.
	_, res = twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"k1","version":"v1"}`)
	if res["ok"] != true || res["matched_key"] != "k1" {
		t.Fatalf("restore: %v", res)
	}
	url := res["signed_download_url"].(string)
	if _, body := get(t, url); !bytes.Equal(body, file) {
		t.Fatalf("restore: got %d bytes, want %d", len(body), len(file))
	}
	from := partSize - 5
	if _, body := get(t, url, "x-ms-range", fmt.Sprintf("bytes=%d-", from)); !bytes.Equal(body, file[from:]) {
		t.Fatalf("restore from byte %d: got %d bytes", from, len(body))
	}
	// Another version of the key is not this file.
	if _, res = twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"k1","version":"v2"}`); res["ok"] != false {
		t.Fatalf("restore of another version: %v", res)
	}
}

// With no room for the note of an early answer, the save is answered when storage has it.
func TestSpooledSaveWithNoNoteWaitsForStorage(t *testing.T) {
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	sendBlocks(t, uploadURL, [][]byte{randomBytes(20 << 20)})
	// No new file can be made in the folder; the blocks in it can still be read.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	status, res := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20))
	if status != 200 || res["ok"] != true {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if !backend.saved {
		t.Fatalf("the save was answered before storage had it, with no note left")
	}
}

// A save whose commit fails after it was answered is not kept, and its blocks leave the disk.
func TestSpooledSaveFailsInBackground(t *testing.T) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	backend.mu.Lock()
	backend.failCommit = true
	backend.mu.Unlock()
	blocks := [][]byte{randomBytes(20 << 20)}
	sendBlocks(t, uploadURL, blocks)

	status, _ := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20))
	if status != 200 {
		t.Fatalf("finalize: status %d", status)
	}
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=1") {
		t.Fatalf("wait-saves: %s", got)
	}
	if backend.saved {
		t.Fatalf("a save whose commit failed was kept")
	}
	if _, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"k1","version":"v1"}`); res["ok"] != false {
		t.Fatalf("a save that failed was restored: %v", res)
	}
	if n := spooledFiles(t, dir); n != 0 {
		t.Fatalf("%d blocks left on disk", n)
	}

	// After that failure, the job's later saves are answered only when storage has them.
	backend.mu.Lock()
	backend.failCommit = false
	backend.mu.Unlock()
	status, res := twirp(t, base, "CreateCacheEntry", `{"key":"k2","version":"v1"}`)
	if status != 200 || res["ok"] != true {
		t.Fatalf("create: status %d, %v", status, res)
	}
	sendBlocks(t, res["signed_upload_url"].(string), blocks)
	if n := spooledFiles(t, dir); n != 0 {
		t.Fatalf("a save after the failure was written to disk: %d blocks", n)
	}
	if status, res = twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k2","version":"v1","size_bytes":"%d"}`, 20<<20)); status != 200 || res["ok"] != true {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if !backend.saved {
		t.Fatalf("the save after the failure was not in storage when it was answered")
	}
}

// A save whose part storage already refused is refused at the finalize, while the client can say so.
func TestSpooledSaveRefusedPart(t *testing.T) {
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	backend.mu.Lock()
	backend.failPuts = 1 << 20
	backend.mu.Unlock()
	sendBlocks(t, uploadURL, [][]byte{randomBytes(20 << 20)})
	// The part is tried partTries times. Wait for the last try, however slow the machine, and for
	// the failure to be noted.
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		backend.mu.Lock()
		tried := 1<<20 - backend.failPuts
		backend.mu.Unlock()
		if tried >= partTries {
			break
		}
	}
	time.Sleep(200 * time.Millisecond)
	status, res := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20))
	if status != http.StatusInternalServerError {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if n := spooledFiles(t, dir); n != 0 {
		t.Fatalf("%d blocks left on disk", n)
	}
}

// A file cut short is refused at the finalize, as before, and never answered as saved.
func TestSpooledSaveCutShort(t *testing.T) {
	_, base, uploadURL := startSpooledSave(t, t.TempDir())
	sendBlocks(t, uploadURL, [][]byte{randomBytes(20 << 20)})
	status, res := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 30<<20))
	if status != http.StatusPreconditionFailed {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	waitSavesAt(t, base)
}

// With no room to keep a copy, the save still goes to storage and its blocks leave the disk.
func TestSpooledSaveNotKeptWhenFull(t *testing.T) {
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	keep := keepMax
	keepMax = 0
	t.Cleanup(func() { keepMax = keep })
	blocks := [][]byte{randomBytes(20 << 20)}
	sendBlocks(t, uploadURL, blocks)
	twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20))
	waitSavesAt(t, base)
	if !bytes.Equal(backend.file(t), blocks[0]) {
		t.Fatalf("stored file differs")
	}
	if n := spooledFiles(t, dir); n != 0 {
		t.Fatalf("%d blocks left on disk", n)
	}
}

// Blocks on disk that wait for storage hold no memory: their parts are read into the same buffers
// as every other part, one after another.
func TestSpooledBlocksUseTheBuffers(t *testing.T) {
	backend, base, uploadURL := startSpooledSave(t, t.TempDir())
	backend.discard = true
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range 6 {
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
	put(t, uploadURL+"&comp=blocklist", nil)
	twirp(t, base, "FinalizeCacheEntryUpload", `{"key":"k1","version":"v1"}`)
	waitSavesAt(t, base)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > uploadBuffers*smallPart+partSize {
		t.Fatalf("6 blocks allocated %d MiB, want no more than the buffers: %d MiB", got>>20, uploadBuffers*smallPart>>20)
	}
}

// Blocks that are not a whole number of small parts are answered early too, and go to storage from
// disk as one part each.
func TestSpooledSaveOtherBlockSize(t *testing.T) {
	backend, base, uploadURL := startSpooledSave(t, t.TempDir())
	blocks := [][]byte{randomBytes(40 << 20), randomBytes(10 << 20)}
	sendBlocks(t, uploadURL, blocks)
	if status, res := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 50<<20)); status != 200 {
		t.Fatalf("finalize: status %d, %v", status, res)
	}
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=0") {
		t.Fatalf("wait-saves: %s", got)
	}
	if got := backend.partSizes(); !bytes.Equal(backend.file(t), bytes.Join(blocks, nil)) || len(got) != 2 {
		t.Fatalf("stored file differs, or its parts are not one per block: %v", got)
	}
}

// A Docker save in one PUT, as BuildKit sends a small layer and the index, is never written to
// disk and answered early: it is in storage when its finalize is answered. One that storage
// refuses is answered as done and noted, and the index is then not saved.
func TestSpooledSaveLeavesDockerAlone(t *testing.T) {
	free := spoolFreeMin
	spoolFreeMin = 0
	t.Cleanup(func() { spoolFreeMin = free })
	dir, drops := t.TempDir(), filepath.Join(t.TempDir(), "drops")
	backend := newFakeBackend(t)
	srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token", SpoolDir: dir, EarlySaves: true, DropsFile: drops}))
	t.Cleanup(srv.Close)
	save := func(key string) {
		t.Helper()
		status, res := twirpAs(t, buildKitAgent, srv.URL, "CreateCacheEntry", `{"key":"`+key+`","version":"v1"}`)
		if status != 200 || res["ok"] != true {
			t.Fatalf("create %s: status %d, %v", key, status, res)
		}
		put(t, res["signed_upload_url"].(string), randomBytes(1000))
		if n := spooledFiles(t, dir); n != 0 {
			t.Fatalf("%s was written to disk: %d files", key, n)
		}
		finalizeDocker(t, srv.URL, key, 1000)
	}

	save("layer-1")
	if !backend.saved {
		t.Fatalf("the layer was not in storage when its finalize was answered")
	}

	backend.mu.Lock()
	backend.saved, backend.failPuts = false, 1<<20
	backend.mu.Unlock()
	save("layer-2")
	backend.mu.Lock()
	backend.failPuts = 0
	backend.mu.Unlock()
	save("index-1")
	wantDrops(t, drops, dropRefused, dropEarlier)
	if backend.saved {
		t.Fatalf("the index was saved though a layer was given up")
	}
}

// A second finalize, while the save answered early is still going to storage, is answered at once
// like the first, and the save is committed once.
func TestSpooledSaveSecondFinalize(t *testing.T) {
	backend, base, uploadURL := startSpooledSave(t, t.TempDir())
	backend.hold = make(chan struct{})
	sendBlocks(t, uploadURL, [][]byte{randomBytes(20 << 20)})
	finalize := func() int {
		status, _ := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20))
		return status
	}
	if status := finalize(); status != 200 {
		t.Fatalf("finalize: status %d", status)
	}
	second := make(chan int, 1)
	go func() { second <- finalize() }()
	select {
	case status := <-second:
		if status != 200 {
			t.Errorf("second finalize: status %d", status)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("the second finalize waited for storage")
		defer func() { <-second }()
	}
	close(backend.hold)
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=0") {
		t.Fatalf("wait-saves: %s", got)
	}
	if backend.commits != 1 {
		t.Fatalf("the save was committed %d times", backend.commits)
	}
}

// A server started again in the middle of a job, forward-only or not, reports the saves that the
// server before it answered early and did not store, so the job's last hook can say so.
func TestSpooledSaveLostInARestart(t *testing.T) {
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	backend.hold = make(chan struct{})
	release := sync.OnceFunc(func() { close(backend.hold) })
	t.Cleanup(release)
	sendBlocks(t, uploadURL, [][]byte{randomBytes(20 << 20)})
	if status, _ := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"k1","version":"v1","size_bytes":"%d"}`, 20<<20)); status != 200 {
		t.Fatalf("finalize: status %d", status)
	}

	// The first server is gone before storage has the save.
	for _, forwardOnly := range []bool{false, true} {
		srv := httptest.NewServer(newHandler(Options{CacheBackendHost: backend.URL, AuthToken: "token", SpoolDir: spoolDirFor(dir), EarlySaves: true, ForwardOnly: forwardOnly}))
		if got := waitSavesAt(t, srv.URL); !strings.Contains(got, "pending=0 failed=1") {
			t.Fatalf("wait-saves after a restart, forward-only %v: %s", forwardOnly, got)
		}
		srv.Close()
	}
	if n := spooledFiles(t, dir); n != 0 {
		t.Fatalf("%d blocks left on disk after a restart", n)
	}
	release()
	waitSavesAt(t, base)
}

// A runner that stays runs many jobs with one server. A new job does not get the copies on disk of
// the job before, nor its failed saves, and its saves are answered early again.
func TestSpooledSaveNewJob(t *testing.T) {
	wait := saveRetryWait
	saveRetryWait = time.Millisecond
	t.Cleanup(func() { saveRetryWait = wait })
	dir := t.TempDir()
	backend, base, uploadURL := startSpooledSave(t, dir)
	blocks := [][]byte{randomBytes(20 << 20)}
	save := func(key, uploadURL string) {
		t.Helper()
		sendBlocks(t, uploadURL, blocks)
		if n := spooledFiles(t, dir); n != 1 {
			t.Fatalf("save of %s: %d blocks on disk, want 1", key, n)
		}
		if status, _ := twirp(t, base, "FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"%s","version":"v1","size_bytes":"%d"}`, key, 20<<20)); status != 200 {
			t.Fatalf("finalize of %s: status %d", key, status)
		}
	}
	newJob := func() {
		t.Helper()
		resp, err := http.Post(base+"/_warpbuild/ready", "text/plain", strings.NewReader("https://results-receiver.actions.githubusercontent.com/"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	// The first job: a save that fails after it was answered.
	backend.mu.Lock()
	backend.failCommit = true
	backend.mu.Unlock()
	save("k1", uploadURL)
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=1") {
		t.Fatalf("wait-saves in the first job: %s", got)
	}
	backend.mu.Lock()
	backend.failCommit = false
	backend.mu.Unlock()

	// The second job: no failed save, and a save that is answered early and kept.
	newJob()
	if got := waitSavesAt(t, base); !strings.Contains(got, "failed=0") {
		t.Fatalf("wait-saves in the second job: %s", got)
	}
	_, res := twirp(t, base, "CreateCacheEntry", `{"key":"k2","version":"v1"}`)
	save("k2", res["signed_upload_url"].(string))
	waitSavesAt(t, base)
	if _, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"k2","version":"v1"}`); res["ok"] != true {
		t.Fatalf("restore in the job that saved: %v", res)
	}

	// The third job does not get the second job's copy. Nothing is left on disk.
	newJob()
	if _, res := twirp(t, base, "GetCacheEntryDownloadURL", `{"key":"k2","version":"v1"}`); res["ok"] != false {
		t.Fatalf("a new job was served the copy of the job before: %v", res)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("%d files left on disk in a new job", len(left))
	}
}
