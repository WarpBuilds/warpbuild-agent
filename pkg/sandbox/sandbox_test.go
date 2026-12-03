//go:build darwin || linux

package sandbox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	fsrpc "github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/filesystem"
	"github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/filesystem/filesystemconnect"
	procrpc "github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/process"
	"github.com/warpbuilds/warpbuild-agent/pkg/sandboxspec/process/processconnect"
)

const testToken = "sbxt_test"

func testServer(t *testing.T, opts Options) *httptest.Server {
	t.Helper()
	opts.applyDefaults()
	opts.GuestUser = ""
	defaultToken := opts.ControlToken == ""
	if defaultToken {
		opts.ControlToken = testToken
	}
	srv, err := newServer(opts)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	if defaultToken {
		ts.Client().Transport = &tokenRoundTripper{token: testToken, next: ts.Client().Transport}
	}

	return ts
}

type tokenRoundTripper struct {
	token string
	next  http.RoundTripper
}

func (t *tokenRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.token != "" {
		r.Header.Set("X-Access-Token", t.token)
	}

	return t.next.RoundTrip(r)
}

func procClient(t *testing.T, ts *httptest.Server, token string) processconnect.ProcessClient {
	t.Helper()
	c := ts.Client()
	c.Transport = &tokenRoundTripper{token: token, next: c.Transport}

	return processconnect.NewProcessClient(c, ts.URL)
}

func collectStart(t *testing.T, stream *connect.ServerStreamForClient[procrpc.StartResponse]) ([]string, string, *procrpc.ProcessEvent_EndEvent) {
	t.Helper()
	var kinds []string
	var stdout strings.Builder
	var end *procrpc.ProcessEvent_EndEvent

	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		switch e := ev.GetEvent().(type) {
		case *procrpc.ProcessEvent_Start:
			_ = e
			kinds = append(kinds, "start")
		case *procrpc.ProcessEvent_Data:
			kinds = append(kinds, "data")
			stdout.Write(e.Data.GetStdout())
		case *procrpc.ProcessEvent_Keepalive:
			kinds = append(kinds, "keepalive")
		case *procrpc.ProcessEvent_End:
			kinds = append(kinds, "end")
			end = e.End
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	return kinds, stdout.String(), end
}

func TestStartStreamsOutputAndOrdersEvents(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "echo hello"}},
	}))
	if err != nil {
		t.Fatal(err)
	}

	kinds, stdout, end := collectStart(t, stream)

	if len(kinds) < 2 || kinds[0] != "start" || kinds[len(kinds)-1] != "end" {
		t.Errorf("expected start first and end last, got %v", kinds)
	}
	for _, k := range kinds[1 : len(kinds)-1] {
		if k == "start" || k == "end" {
			t.Errorf("start/end must appear exactly once, got %v", kinds)
		}
	}
	if strings.TrimSpace(stdout) != "hello" {
		t.Errorf("stdout = %q, want hello", stdout)
	}
	if end == nil || end.GetExitCode() != 0 || !end.GetExited() {
		t.Errorf("end = %+v, want exit 0 exited", end)
	}
}

func TestStartDoesNotDropEarlyPTYOutput(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")
	src := filepath.Join(t.TempDir(), "hi.txt")
	if err := os.WriteFile(src, []byte("hi\n"+strings.Repeat(".", 8192)), 0o644); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
					Process: &procrpc.ProcessConfig{Cmd: "/bin/cat", Args: []string{src}},
					Pty:     &procrpc.PTY{Size: &procrpc.PTY_Size{Cols: 80, Rows: 24}},
				}))
				if err != nil {
					t.Error(err)

					return
				}
				var out strings.Builder
				for stream.Receive() {
					out.Write(stream.Msg().GetEvent().GetData().GetPty())
				}
				if err := stream.Err(); err != nil || !strings.HasPrefix(out.String(), "hi") {
					t.Errorf("run %d: pty output = %.16q (err %v), want it to start with hi", i, out.String(), err)

					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestEndEventStatusMatchesGoProcessStateFormat(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "exit 3"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, _, end := collectStart(t, stream)

	if end == nil {
		t.Fatal("no end event")
	}
	if end.GetStatus() != "exit status 3" {
		t.Errorf("status = %q, want %q", end.GetStatus(), "exit status 3")
	}
	if end.GetExitCode() != 3 {
		t.Errorf("exit code = %d, want 3", end.GetExitCode())
	}
	if !end.GetExited() {
		t.Error("exited = false, want true")
	}
}

func TestStartRejectsMissingWorkingDirectory(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	missing := "/definitely/not/here"
	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "true"}, Cwd: &missing},
	}))
	if err == nil {
		stream.Receive()
		err = stream.Err()
	}
	if err == nil {
		t.Fatal("expected an error for a non-existent cwd")
	}
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

func TestEnvironmentIsBuiltFromScratch(t *testing.T) {
	t.Setenv("WARP_LEAKY_SECRET", "should-not-appear")
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "echo \"${WARP_LEAKY_SECRET:-absent}|${FROM_REQUEST:-unset}|${HOME:+home-set}\""},
			Envs: map[string]string{"FROM_REQUEST": "present"},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, stdout, _ := collectStart(t, stream)

	got := strings.TrimSpace(stdout)
	if got != "absent|present|home-set" {
		t.Errorf("env = %q, want %q", got, "absent|present|home-set")
	}
}

func TestDetachedChildIsReapedWithItsProcessGroup(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	marker := filepath.Join(t.TempDir(), "survivor")
	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "(sleep 3; touch " + marker + ") >/dev/null 2>&1 </dev/null & echo spawned"},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, _, end := collectStart(t, stream)
	if end == nil {
		t.Fatal("no end event")
	}

	time.Sleep(4 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Error("detached child survived its process group being reaped")
	}
}

func TestBackgroundChildHoldingStdoutKeepsStreamOpen(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "(sleep 1; echo late) & echo early"},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, stdout, end := collectStart(t, stream)
	if end == nil {
		t.Fatal("no end event")
	}
	if !strings.Contains(stdout, "late") {
		t.Errorf("stdout = %q, want it to include the background child's output", stdout)
	}
}

func TestListReportsRunningProcesses(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "sleep 2"}},
		Tag:     strPtr("sleeper"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	if !stream.Receive() {
		t.Fatalf("no start event: %v", stream.Err())
	}

	resp, err := c.List(context.Background(), connect.NewRequest(&procrpc.ListRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range resp.Msg.GetProcesses() {
		if p.GetTag() == "sleeper" {
			found = true
		}
	}
	if !found {
		t.Errorf("running process not listed, got %+v", resp.Msg.GetProcesses())
	}
}

func TestConnectReplaysRetainedExit(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "exit 7"}},
		Tag:     strPtr("shortlived"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, _, end := collectStart(t, stream)
	if end == nil {
		t.Fatal("no end event")
	}

	cs, err := c.Connect(context.Background(), connect.NewRequest(&procrpc.ConnectRequest{
		Process: &procrpc.ProcessSelector{Selector: &procrpc.ProcessSelector_Tag{Tag: "shortlived"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var sawStart, sawEnd bool
	for cs.Receive() {
		switch e := cs.Msg().GetEvent().GetEvent().(type) {
		case *procrpc.ProcessEvent_Start:
			sawStart = true
		case *procrpc.ProcessEvent_End:
			sawEnd = true
			if e.End.GetExitCode() != 7 {
				t.Errorf("replayed exit code = %d, want 7", e.End.GetExitCode())
			}
		}
	}
	if !sawStart || !sawEnd {
		t.Errorf("reattach did not replay start+end (start=%v end=%v)", sawStart, sawEnd)
	}
}

func receiveStdout(stream interface {
	Receive() bool
	Err() error
}, msg func() *procrpc.ProcessEvent, slowEvents int) (int, *procrpc.ProcessEvent_EndEvent, error) {
	got, n := 0, 0
	var end *procrpc.ProcessEvent_EndEvent
	for stream.Receive() {
		ev := msg()
		if d := ev.GetData(); d != nil {
			got += len(d.GetStdout())
			if n++; n <= slowEvents {
				time.Sleep(5 * time.Millisecond)
			}
		}
		if e := ev.GetEnd(); e != nil {
			end = e
		}
	}

	return got, end, stream.Err()
}

func TestSlowReaderGetsEveryByteAndTheExitCode(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")
	const size = 32 << 20

	stream, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "head -c 33554432 /dev/urandom; exit 7"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	got, end, err := receiveStdout(stream, func() *procrpc.ProcessEvent { return stream.Msg().GetEvent() }, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got != size {
		t.Errorf("a slow reader got %d bytes, want %d", got, size)
	}
	if end == nil || end.GetExitCode() != 7 {
		t.Errorf("end = %+v, want exit code 7", end)
	}
}

func TestStalledReaderBlocksTheProcessUntilItLeaves(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")
	marker := filepath.Join(t.TempDir(), "done")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := c.Start(ctx, connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "head -c 33554432 /dev/urandom; touch " + marker}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4 && stream.Receive(); i++ {
	}

	time.Sleep(time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the process finished while its only reader had stopped reading; output was dropped")
	}

	cancel()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the process stayed blocked after its reader left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestProcessWithoutReadersDoesNotBlock(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")
	marker := filepath.Join(t.TempDir(), "done")

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := c.Start(ctx, connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "sleep 0.5; head -c 33554432 /dev/zero; touch " + marker}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() || stream.Msg().GetEvent().GetStart() == nil {
		t.Fatalf("want a start event first, err %v", stream.Err())
	}
	cancel()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a process with no reader attached blocked on its output")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTwoReadersBothGetEveryByte(t *testing.T) {
	ts := testServer(t, Options{})
	c := procClient(t, ts, "")
	const size = 16 << 20

	start, err := c.Start(context.Background(), connect.NewRequest(&procrpc.StartRequest{
		Process: &procrpc.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-c", "sleep 1; head -c 16777216 /dev/urandom; exit 3"}},
		Tag:     strPtr("tworeaders"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !start.Receive() || start.Msg().GetEvent().GetStart() == nil {
		t.Fatalf("want a start event first, err %v", start.Err())
	}
	attached, err := c.Connect(context.Background(), connect.NewRequest(&procrpc.ConnectRequest{
		Process: &procrpc.ProcessSelector{Selector: &procrpc.ProcessSelector_Tag{Tag: "tworeaders"}},
	}))
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		got  int
		end  *procrpc.ProcessEvent_EndEvent
		err  error
		name string
	}
	results := make(chan result, 2)
	go func() {
		got, end, err := receiveStdout(start, func() *procrpc.ProcessEvent { return start.Msg().GetEvent() }, 0)
		results <- result{got, end, err, "start"}
	}()
	go func() {
		got, end, err := receiveStdout(attached, func() *procrpc.ProcessEvent { return attached.Msg().GetEvent() }, 100)
		results <- result{got, end, err, "connect"}
	}()
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil || r.got != size || r.end == nil || r.end.GetExitCode() != 3 {
			t.Errorf("%s reader: got %d bytes, end %+v, err %v; want %d bytes and exit 3", r.name, r.got, r.end, r.err, size)
		}
	}
}

func TestPumpSendsTheRetainedEndWhenTheStreamClosesWithoutIt(t *testing.T) {
	events := make(chan *procrpc.ProcessEvent)
	close(events)
	var sent []*procrpc.ProcessEvent

	err := (&processService{}).pump(context.Background(), http.Header{}, events,
		func(ev *procrpc.ProcessEvent) error {
			sent = append(sent, ev)

			return nil
		},
		func() *procrpc.ProcessEvent_EndEvent { return &procrpc.ProcessEvent_EndEvent{ExitCode: 9} })
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].GetEnd().GetExitCode() != 9 {
		t.Fatalf("want the retained end (exit 9) sent once, got %v", sent)
	}
}

func TestHealthRequiresTokenAndReturns204(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	resp, err := ts.Client().Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without token: status = %d, want 401", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/health", nil)
	req.Header.Set("X-Access-Token", "sbxt_secret")
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("with token: status = %d, want 204", resp.StatusCode)
	}
}

func TestTokenIsRequiredEverywhereElse(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	for _, path := range []string{"/envs", "/metrics", "/files?path=/tmp/x"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without token: status = %d, want 401", path, resp.StatusCode)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/envs", nil)
	req.Header.Set("X-Access-Token", "sbxt_secret")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("with token: status = %d, want 200", resp.StatusCode)
	}
}

func TestRPCRequiresToken(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	unauth := procClient(t, ts, "")
	_, err := unauth.List(context.Background(), connect.NewRequest(&procrpc.ListRequest{}))
	if err == nil {
		t.Fatal("expected unauthenticated List to fail")
	}

	auth := procClient(t, ts, "sbxt_secret")
	if _, err := auth.List(context.Background(), connect.NewRequest(&procrpc.ListRequest{})); err != nil {
		t.Fatalf("authenticated List failed: %v", err)
	}
}

func TestEmptyTokenRejectsEverything(t *testing.T) {
	srv, err := newServer(Options{})
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)

	for _, path := range []string{healthPath, "/envs", "/metrics"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("X-Access-Token", "")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with no configured token: status = %d, want 401", path, resp.StatusCode)
		}
	}
}

func TestQueryTokenIsIgnored(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	resp, err := ts.Client().Get(ts.URL + "/envs?access_token=sbxt_secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("query token: status = %d, want 401", resp.StatusCode)
	}
}

func TestUnauthorizedResponseClosesConnection(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	for _, path := range []string{healthPath, "/envs"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", path, resp.StatusCode)
		}
		if !resp.Close {
			t.Errorf("%s: 401 response did not carry Connection: close", path)
		}
	}
}

func TestUnauthorizedRequestWithAStalledBodyIsDropped(t *testing.T) {
	ts := testServer(t, Options{ControlToken: "sbxt_secret"})

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST /envs HTTP/1.1\r\nHost: sandbox\r\nContent-Length: 1000\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the connection stayed open after a 401 to a request whose body never arrived: %v", err)
	}
	if !strings.HasPrefix(string(reply), "HTTP/1.1 401") {
		t.Fatalf("reply = %q, want a 401", reply)
	}
}

func TestServerWideOptionsNeedsTheToken(t *testing.T) {
	opts := Options{ControlToken: "sbxt_secret"}
	opts.applyDefaults()
	opts.GuestUser = ""
	srv, err := newServer(opts)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = newHTTPServer(srv.handler())
	ts.Start()
	t.Cleanup(ts.Close)

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "OPTIONS * HTTP/1.1\r\nHost: sandbox\r\nContent-Length: 10\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("OPTIONS * without a token held the connection open (net/http answers it before tokenAuth unless DisableGeneralOptionsHandler is set): %v", err)
	}
	if !strings.HasPrefix(string(reply), "HTTP/1.1 401") {
		t.Fatalf("reply = %q, want a 401", reply)
	}
}

func TestHealthResponseClosesConnection(t *testing.T) {
	ts := testServer(t, Options{})

	resp, err := ts.Client().Get(ts.URL + healthPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if !resp.Close {
		t.Error("health response did not carry Connection: close")
	}
}

func selfSignedPEM(t *testing.T) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "sbx.sandbox.invalid"},
		DNSNames:     []string{"sbx.sandbox.invalid"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func TestServeRefusesToStartWithoutCertificate(t *testing.T) {
	err := Serve(context.Background(), Options{ListenAddr: "127.0.0.1:0", ControlToken: testToken})
	if err == nil {
		t.Fatal("Serve started without a TLS certificate")
	}
}

func TestServesOnlyTLS13AndHTTP11(t *testing.T) {
	certPEM, keyPEM := selfSignedPEM(t)
	opts := Options{ControlToken: testToken, TLSCert: certPEM, TLSKey: keyPEM}
	cfg, err := tlsConfig(opts)
	if err != nil {
		t.Fatalf("tlsConfig: %v", err)
	}
	srv, err := newServer(opts)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := newHTTPServer(srv.handler())
	go func() { _ = hs.Serve(tls.NewListener(ln, cfg)) }()
	t.Cleanup(func() { _ = hs.Close() })
	addr := ln.Addr().String()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	client := &tls.Config{RootCAs: pool, ServerName: "sbx.sandbox.invalid"}

	tls12 := client.Clone()
	tls12.MaxVersion = tls.VersionTLS12
	if conn, err := tls.Dial("tcp", addr, tls12); err == nil {
		conn.Close()
		t.Error("TLS 1.2 handshake succeeded")
	}

	h2 := client.Clone()
	h2.NextProtos = []string{"h2", "http/1.1"}
	conn, err := tls.Dial("tcp", addr, h2)
	if err != nil {
		t.Fatalf("TLS 1.3 handshake: %v", err)
	}
	state := conn.ConnectionState()
	conn.Close()
	if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "http/1.1" {
		t.Errorf("negotiated version %x protocol %q, want TLS 1.3 and http/1.1", state.Version, state.NegotiatedProtocol)
	}

	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+healthPath, nil)
	req.Header.Set("X-Access-Token", testToken)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			t.Error("plaintext request was served")
		}
	}
}

func TestHTTPServerIdleTimeoutIs60s(t *testing.T) {
	if got := newHTTPServer(http.NotFoundHandler()).IdleTimeout; got != 60*time.Second {
		t.Errorf("IdleTimeout = %v, want 60s", got)
	}
}

func TestUploadRejectsUnsupportedContentType(t *testing.T) {
	ts := testServer(t, Options{})
	target := filepath.Join(t.TempDir(), "f.txt")

	cases := map[string]int{
		"application/octet-stream": http.StatusOK,
		"text/plain":               http.StatusBadRequest,
		"":                         http.StatusBadRequest,
	}

	for ct, want := range cases {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/files?path="+target, strings.NewReader("body"))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		} else {
			req.Header.Del("Content-Type")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("content-type %q: status = %d, want %d", ct, resp.StatusCode, want)
		}
	}
}

func TestUploadThenDownloadRoundTrips(t *testing.T) {
	ts := testServer(t, Options{})
	target := filepath.Join(t.TempDir(), "nested", "f.txt")

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/files?path="+target, strings.NewReader("payload"))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", resp.StatusCode)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("uploaded file missing: %v", err)
	}
	if string(got) != "payload" {
		t.Errorf("content = %q", got)
	}

	dl, err := ts.Client().Get(ts.URL + "/files?path=" + target)
	if err != nil {
		t.Fatal(err)
	}
	defer dl.Body.Close()
	body, _ := io.ReadAll(dl.Body)
	if string(body) != "payload" {
		t.Errorf("download = %q, want payload", body)
	}
}

func TestListDirDepth(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "b", "deep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	ts := testServer(t, Options{})
	c := filesystemconnect.NewFilesystemClient(ts.Client(), ts.URL)

	resp, err := c.ListDir(context.Background(), connect.NewRequest(&fsrpc.ListDirRequest{Path: dir}))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range resp.Msg.GetEntries() {
		names[e.GetName()] = true
	}
	if !names["top.txt"] || !names["a"] {
		t.Errorf("depth 1 should list top.txt and a, got %v", names)
	}
	if names["deep.txt"] {
		t.Error("depth 1 must not descend to deep.txt")
	}

	deep, err := c.ListDir(context.Background(), connect.NewRequest(&fsrpc.ListDirRequest{Path: dir, Depth: 3}))
	if err != nil {
		t.Fatal(err)
	}
	deepNames := map[string]bool{}
	for _, e := range deep.Msg.GetEntries() {
		deepNames[e.GetName()] = true
	}
	if !deepNames["deep.txt"] {
		t.Errorf("depth 3 should reach deep.txt, got %v", deepNames)
	}
}

func TestStatReportsTypeAndSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "real.txt")
	link := filepath.Join(dir, "link.txt")
	if err := os.WriteFile(file, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}

	ts := testServer(t, Options{})
	c := filesystemconnect.NewFilesystemClient(ts.Client(), ts.URL)

	st, err := c.Stat(context.Background(), connect.NewRequest(&fsrpc.StatRequest{Path: file}))
	if err != nil {
		t.Fatal(err)
	}
	if st.Msg.GetEntry().GetType() != fsrpc.FileType_FILE_TYPE_FILE {
		t.Errorf("file type = %v", st.Msg.GetEntry().GetType())
	}
	if st.Msg.GetEntry().GetSize() != 4 {
		t.Errorf("size = %d, want 4", st.Msg.GetEntry().GetSize())
	}

	ls, err := c.Stat(context.Background(), connect.NewRequest(&fsrpc.StatRequest{Path: link}))
	if err != nil {
		t.Fatal(err)
	}
	if ls.Msg.GetEntry().GetType() != fsrpc.FileType_FILE_TYPE_SYMLINK {
		t.Errorf("symlink type = %v", ls.Msg.GetEntry().GetType())
	}
	if ls.Msg.GetEntry().GetSymlinkTarget() != file {
		t.Errorf("symlink target = %q, want %q", ls.Msg.GetEntry().GetSymlinkTarget(), file)
	}
}

func TestWatchDirSendsStartFrameThenEvents(t *testing.T) {
	dir := t.TempDir()
	ts := testServer(t, Options{})
	c := filesystemconnect.NewFilesystemClient(ts.Client(), ts.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := c.WatchDir(ctx, connect.NewRequest(&fsrpc.WatchDirRequest{Path: dir}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	if !stream.Receive() {
		t.Fatalf("no first frame: %v", stream.Err())
	}
	if _, ok := stream.Msg().GetEvent().(*fsrpc.WatchDirResponse_Start); !ok {
		t.Fatalf("first frame = %T, want StartEvent", stream.Msg().GetEvent())
	}

	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	for stream.Receive() {
		if e, ok := stream.Msg().GetEvent().(*fsrpc.WatchDirResponse_Filesystem); ok {
			if e.Filesystem.GetName() != "new.txt" {
				t.Errorf("event name = %q, want new.txt (relative to the watched dir)", e.Filesystem.GetName())
			}

			return
		}
	}
	t.Fatalf("no filesystem event received: %v", stream.Err())
}

func TestPausePrepareIsIdempotentWithoutAVolume(t *testing.T) {
	ts := testServer(t, Options{DataVolume: filepath.Join(t.TempDir(), "not-mounted")})

	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/pause-prepare", nil)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d: status = %d, body=%s", i, resp.StatusCode, body)
		}
		if !strings.Contains(string(body), `"unmounted":false`) {
			t.Errorf("call %d: body = %s, want unmounted false", i, body)
		}
	}
}

func strPtr(s string) *string { return &s }
