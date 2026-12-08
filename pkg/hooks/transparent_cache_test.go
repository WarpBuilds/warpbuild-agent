package hooks

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"
)

func TestWatchHealth(t *testing.T) {
	every, timeout := healthEvery, healthTimeout
	healthEvery, healthTimeout = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { healthEvery, healthTimeout = every, timeout })

	run := func(handler http.HandlerFunc, wait time.Duration) (killed bool) {
		srv := httptest.NewServer(handler)
		defer srv.Close()
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go watchHealth(srv.URL, cmd.Process, done)
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		select {
		case <-exited:
			killed = true
		case <-time.After(wait):
		}
		close(done)
		_ = cmd.Process.Kill()
		<-exited
		return killed
	}

	// A server that answers is left alone.
	if run(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }, 500*time.Millisecond) {
		t.Error("a server that answers was stopped")
	}
	// A server that is stuck is stopped.
	if !run(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, 2*time.Second) {
		t.Error("a stuck server was not stopped")
	}
	// A server that answers with an error is stopped too.
	if !run(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, 2*time.Second) {
		t.Error("a server that fails the check was not stopped")
	}
}
