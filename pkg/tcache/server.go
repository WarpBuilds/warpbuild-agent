// Package tcache is the transparent cache server. It runs on the runner VM and the job's
// ACTIONS_RESULTS_URL points at it.
package tcache

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
	"golang.org/x/time/rate"
)

// ForwardOnlyEnv is set by the agent for a server it starts in forward-only mode.
const ForwardOnlyEnv = "WARPBUILD_TRANSPARENT_CACHE_FORWARD_ONLY"

// EarlySavesEnv is set by the agent when the job's last hook waits for saves still going to
// storage. Only then are saves answered before storage has them. See spool.go.
const EarlySavesEnv = "WARPBUILD_TRANSPARENT_CACHE_EARLY_SAVES"

type Options struct {
	Port int
	// CacheBackendHost and AuthToken are used to call backend-cache.
	CacheBackendHost string
	AuthToken        string
	// GitHubResultsURL is the backup for GitHub's results address, used for calls that arrive
	// before the job hook has set the real one, such as after a restart in the middle of a job.
	GitHubResultsURL string
	// ForwardOnly makes the server pass every call on to GitHub, cache calls too, and answer the
	// ready check with "not ready". The agent uses it when the server keeps stopping, so a job
	// that is already running goes on with GitHub's cache.
	ForwardOnly bool
	// DownloadLimitMBPerSec caps how fast the whole VM downloads from storage, in megabytes
	// (1,000,000 bytes) per second. 0 means no cap.
	DownloadLimitMBPerSec int
	// GitHubURLFile keeps GitHub's results address that the job hook gave, so a server started
	// again in the middle of the job forwards to the same address. The agent sets it in
	// GitHubURLFileEnv and removes the file when a job starts.
	GitHubURLFile string
	// DropsFile is where Docker cache saves that were given up are noted. See drops.
	DropsFile string
	// SpoolDir is where saves wait on disk for storage. With none, every save is answered only
	// when storage has it. Start sets it when EarlySaves is on.
	SpoolDir string
	// EarlySaves is on when the job's last hook waits for the saves. See EarlySavesEnv.
	EarlySaves bool
	// Listener is the port's socket, already open, when the agent hands it over. See ListenerEnv.
	// With none, the server opens the port itself.
	Listener net.Listener
}

// WaitSavesPath is where the agent asks the server, at the end of the job, to wait for the saves
// that are still going to storage.
const WaitSavesPath = "/_warpbuild/wait-saves"

// ListenerEnv is set by the agent when it hands the server the port's socket, already open, as
// the first file after the standard three. The agent keeps the socket for as long as it runs. So
// while a server is down the port stays open, and a call waits there for the next server, where
// it used to be refused: the artifact steps of a job do not try a refused call again.
const ListenerEnv = "WARPBUILD_TRANSPARENT_CACHE_LISTENER"

// GitHubURLFileEnv is set by the agent for the server: the file for Options.GitHubURLFile.
const GitHubURLFileEnv = "WARPBUILD_TRANSPARENT_CACHE_GITHUB_URL_FILE"

type server struct {
	opts   Options
	client *http.Client

	entries  sync.Map // upload id -> *entry
	entryIDs sync.Map // key + version -> upload id
	saved    atomic.Int64
	drops    *drops

	downloads sync.Map // download id -> signed storage URL
	// lookupFailed is when lookups began to fail at backend-cache, 0 while they work. See lookupPatience.
	lookupFailed atomic.Int64
	// backendDown is until when calls to backend-cache are not made, in nanoseconds. See backendDownFor.
	backendDown atomic.Int64
	// Saves answered before they are in storage: see spool.go.
	copies    sync.Map      // key + version -> *localCopy
	kept      atomic.Int64  // bytes in copies
	pending   atomic.Int64  // saves still going to storage
	notSaved  atomic.Int64  // saves that failed after they were answered
	noSpool   atomic.Bool   // set after such a failure: later saves are answered when storage has them
	slots     chan struct{} // pieces being fetched from storage, see placesFor
	budget    chan struct{} // places of the downloads' windows past their own one, see download
	spare     chan struct{} // tries that run next to a slow one, see fetchPiece
	running   atomic.Int32  // downloads that run, see share
	pieces    chan []byte   // memory of pieces that waits to be used again, see takePiece
	unused    atomic.Int32  // pieces that waited and no download took, see freeMemory
	idleTimer *time.Timer   // gives memory back that downloads do not use, see freeMemory
	idleFree  time.Duration // the idleFree this server started with
	buffers   chan struct{} // see uploadBuffers
	idle      chan []byte   // buffers that wait to be used again, see takeBuffer
	limit     *rate.Limiter // bytes per second from storage, nil for no cap

	// githubURL is GitHub's real results address for this job. The job hook sets it once.
	githubURL atomic.Pointer[url.URL]
	backupURL *url.URL // see Options.GitHubResultsURL, nil if not set
}

// ListenHost is the address the server listens on: every address on Linux, so steps inside
// containers can reach it, and loopback on Mac, where jobs never run in containers.
func ListenHost() string {
	if runtime.GOOS == "darwin" {
		return "127.0.0.1"
	}
	return ""
}

// VMAddress is the address jobs use to reach the server: the VM's own IP where the server listens
// on every address, so steps inside containers can reach it.
func VMAddress() string {
	if host := ListenHost(); host != "" {
		return host
	}
	// No packet is sent: this only asks the kernel which local address the default route uses.
	conn, err := net.Dial("udp", "1.1.1.1:80")
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// guard answers only callers on this VM. The server has no login of its own and holds the
// runner's cache token, so a neighbour VM must not be able to use it.
func guard(next http.Handler) http.Handler {
	vm, _ := netip.ParseAddr(VMAddress())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read on every call: Docker adds its networks while the job runs.
		var own []netip.Addr
		var inside []netip.Prefix
		ifaces, _ := net.Interfaces()
		for _, iface := range ifaces {
			var prefixes []netip.Prefix
			outside := false
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if p, err := netip.ParsePrefix(a.String()); err == nil {
					p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits())
					own, prefixes = append(own, p.Addr()), append(prefixes, p)
					outside = outside || p.Addr() == vm.Unmap()
				}
			}
			// With no known VM address, the VM's network cannot be told apart from Docker's.
			if !outside && vm.IsValid() && !vm.IsLoopback() {
				inside = append(inside, prefixes...)
			}
		}
		caller, _ := netip.ParseAddrPort(r.RemoteAddr)
		if !localCaller(caller.Addr(), own, inside) {
			log.Logger().Warnf("transparent cache: refused caller %s", r.RemoteAddr)
			http.Error(w, "callers must be on this VM", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localCaller reports whether caller is on this VM: loopback, one of the VM's own addresses, or
// a network that lives on the VM, such as Docker's. own is every address of the VM. inside is
// the networks of the interfaces that live on the VM. The interface with the VM's own IP is not
// one of them, with any of its addresses: its networks hold other VMs.
func localCaller(caller netip.Addr, own []netip.Addr, inside []netip.Prefix) bool {
	caller = caller.Unmap()
	if caller.IsLoopback() || slices.Contains(own, caller) {
		return true
	}
	// A link-local caller carries a zone and a prefix never does, so it is refused.
	return slices.ContainsFunc(inside, func(p netip.Prefix) bool { return p.Contains(caller) })
}

func newHandler(opts Options) http.Handler {
	_, handler := newServer(opts)
	return handler
}

func newServer(opts Options) (*server, http.Handler) {
	// Pieces of a file go to storage over many connections at once. Keep them open and resume
	// TLS sessions, because new handshakes burn CPU. HTTP/2 is off: it would put every piece on
	// one connection.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	places := placesFor(vmMemory())
	transport.MaxIdleConnsPerHost = places
	transport.TLSClientConfig = &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(0)}
	// The answer must start within this time once the request is sent. Without it, a call that
	// hangs would hang the job's step with it.
	transport.ResponseHeaderTimeout = time.Minute
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}

	s := &server{opts: opts, client: &http.Client{Transport: transport}, slots: make(chan struct{}, places), buffers: make(chan struct{}, uploadBuffers), idle: make(chan []byte, uploadBuffers), budget: make(chan struct{}, places), spare: make(chan struct{}, spareTries(places)), pieces: make(chan []byte, places+spareTries(places)), drops: newDrops(opts.DropsFile)}
	s.idleFree = idleFree
	s.idleTimer = time.AfterFunc(idleFree, s.freeMemory)
	s.idleTimer.Stop()

	s.notSaved.Store(lostSaves(opts.SpoolDir))

	if u, err := url.Parse(opts.GitHubResultsURL); err == nil && u.Host != "" {
		s.backupURL = u
	}
	if opts.DownloadLimitMBPerSec > 0 {
		s.limit = rate.NewLimiter(rate.Limit(opts.DownloadLimitMBPerSec)*1e6, limitChunk)
	}
	// A server started again in the middle of a job takes up GitHub's address where the last one left it.
	if data, err := os.ReadFile(opts.GitHubURLFile); opts.GitHubURLFile != "" && err == nil {
		if u, err := url.Parse(strings.TrimSpace(string(data))); err == nil && s.githubAddress(u) {
			s.githubURL.Store(u)
			log.Logger().Infof("transparent cache: forwarding to GitHub's address from before the restart: %s", u)
		}
	}

	mux := http.NewServeMux()
	// The agent asks this to see that the server still answers.
	mux.HandleFunc("GET /_warpbuild/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	if opts.ForwardOnly {
		// No save went through this server, so there is none to wait for. The saves that a
		// server before it answered early and did not store are reported as failed.
		mux.HandleFunc("POST "+WaitSavesPath, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "pending=0 failed=%d\n", s.notSaved.Load())
		})
		mux.HandleFunc("POST /_warpbuild/ready", func(w http.ResponseWriter, r *http.Request) {
			if caller, err := netip.ParseAddrPort(r.RemoteAddr); err == nil && caller.Addr().Unmap().IsLoopback() {
				s.newJob()
			}
			http.Error(w, "the cache server only forwards to GitHub", http.StatusServiceUnavailable)
		})
		mux.HandleFunc("/", s.forward)
		return s, mux
	}
	// The cache calls are served for clients that send JSON: actions/cache and BuildKit. A client
	// that sends protobuf, as sccache does, is passed on to GitHub's cache like any other call.
	jsonOnly := func(handle http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				s.forward(w, r)
				return
			}
			// These calls are a few hundred bytes. Nothing on the VM may make the server read more.
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			handle(w, r)
		}
	}
	mux.HandleFunc("POST /_warpbuild/ready", s.ready)
	mux.HandleFunc("POST "+WaitSavesPath, s.waitSaves)
	mux.HandleFunc("POST "+twirpPrefix+"CreateCacheEntry", jsonOnly(s.createEntry))
	mux.HandleFunc("POST "+twirpPrefix+"FinalizeCacheEntryUpload", jsonOnly(s.finalizeEntry))
	mux.HandleFunc("PUT /devstoreaccount1/upload/{id}", s.upload)
	mux.HandleFunc("POST "+twirpPrefix+"GetCacheEntryDownloadURL", jsonOnly(s.getDownloadURL))
	mux.HandleFunc("GET /download/{id}", s.download)
	mux.HandleFunc("/", s.forward)
	return s, mux
}

// memoryLimit is what the cache server tries to stay under. It is not a hard stop: past it the
// server gives memory back sooner, so it leaves the VM's memory to the job. It has to be above
// what the server holds when it works as it should, or it would give memory back all the time.
//
// Downloads hold pieces of pieceSize, and no more than these: one for each of the places, from
// the budget that all downloads share, one more for each download, its own, and one for each try
// that runs next to a slow one. The limit has room for 8 downloads at once. On top come 512 MiB
// for uploads and all the rest: the parts that wait for storage hold 256 MiB at most, see
// uploadBuffers.
//
// That is 1216 MiB on a VM with 32 places and 784 MiB on one with 8.
func memoryLimit(places int) int64 {
	return int64(places+spareTries(places)+8)*pieceSize + 512<<20
}

// spareTries is how many tries may run next to a slow one at once on a VM with this many places.
func spareTries(places int) int {
	return max(1, places/8)
}

// idleFree is how long memory that no download uses waits before it goes back to the VM. Long
// enough that downloads that follow each other use the memory again.
var idleFree = 5 * time.Second

// freeMemory gives the memory that downloads do not use back to the VM. Go would keep it for
// minutes, and the pieces that wait to be used again stay until then. When no download runs,
// every piece that waits goes. While downloads run it comes again every idleFree, and the pieces
// that no download took since the last time go: a burst of downloads leaves many behind, and one
// slow download that is still open must not keep them.
func (s *server) freeMemory() {
	n := len(s.pieces)
	if s.running.Load() > 0 {
		n = min(n, int(s.unused.Load()))
		s.idleTimer.Reset(s.idleFree)
	}
	for range n {
		select {
		case <-s.pieces:
		default:
		}
	}
	s.unused.Store(int32(len(s.pieces)))
	// Upload buffers go too while no part waits for storage. A part that starts takes one first.
	for len(s.buffers) == 0 && len(s.idle) > 0 {
		select {
		case <-s.idle:
			n++
		default:
		}
	}
	if n > 0 || s.running.Load() == 0 {
		debug.FreeOSMemory()
	}
}

func Start(ctx context.Context, opts Options) error {
	debug.SetMemoryLimit(memoryLimit(placesFor(vmMemory())))
	// A forward-only server writes no saves to disk. It reads the notes of early answers there.
	if opts.SpoolDir == "" && opts.EarlySaves {
		opts.SpoolDir = spoolDirFor(SpoolDir())
	}
	srv := &http.Server{Addr: net.JoinHostPort(ListenHost(), strconv.Itoa(opts.Port)), Handler: guard(newHandler(opts)), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()

	l := opts.Listener
	if l == nil {
		var err error
		if l, err = net.Listen("tcp", srv.Addr); err != nil {
			return err
		}
	}
	log.Logger().Infof("transparent cache server listening on %s", srv.Addr)
	if err := srv.Serve(l); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// ready is called by the job hook with GitHub's results address as the body. It answers 200 only
// when backend-cache can be reached with this runner's token, so the hook can fall back to GitHub.
func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	// Every other call of the job is forwarded to the address given here, with the job's GitHub
	// token. So only the job hook may give it: it runs on the VM itself and calls over loopback. A
	// container on the VM is refused, and the address must be GitHub's own.
	if caller, err := netip.ParseAddrPort(r.RemoteAddr); err != nil || !caller.Addr().Unmap().IsLoopback() {
		http.Error(w, "only the job hook on this VM may call this", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u, err := url.Parse(strings.TrimSpace(string(body)))
	if err != nil || !s.githubAddress(u) {
		http.Error(w, "body must be GitHub's results URL", http.StatusBadRequest)
		return
	}
	s.newJob()
	// A lookup for a key that does not exist: a miss means backend-cache is up and knows this runner.
	var res proxy.GetCacheResponse
	trace := &readyTrace{start: time.Now()}
	err = s.callBackend(context.WithValue(trace.context(r.Context()), readyCheckKey{}, true), "/get", proxy.GetCacheRequest{CacheKey: "warpbuild-ready-check", CacheVersion: "0"}, &res)
	log.Logger().Infof("transparent cache: ready check %s", trace)
	var backendErr *backendError
	// Only a cache miss counts. Any other answer, such as a runner that backend-cache does not
	// know, would make every cache step of the job fail quietly.
	miss := errors.As(err, &backendErr) && backendErr.status == http.StatusNotFound && strings.Contains(backendErr.body, cacheMissCode)
	if err != nil && !miss {
		log.Logger().Errorf("transparent cache: not ready: %v", err)
		http.Error(w, "backend-cache is not reachable", http.StatusServiceUnavailable)
		return
	}

	// The first caller wins: the hook runs before any step of the job.
	if s.githubURL.CompareAndSwap(nil, u) && s.opts.GitHubURLFile != "" {
		if err := os.WriteFile(s.opts.GitHubURLFile, []byte(u.String()), 0o600); err != nil {
			log.Logger().Warnf("transparent cache: GitHub's address not kept for a restart: %v", err)
		}
	}
	fmt.Fprintln(w, "ok")
}

// readyTrace notes how long after the start of the ready check's call to backend-cache each step
// ended, so a slow check shows where its time went. Zero means the step did not happen.
type readyTrace struct {
	mu                           sync.Mutex
	start                        time.Time
	dns, connect, tls, firstByte time.Duration
	reused                       bool
}

func (t *readyTrace) context(ctx context.Context) context.Context {
	// The steps can end on other goroutines, also after the call has given up.
	since := func(d *time.Duration) {
		t.mu.Lock()
		defer t.mu.Unlock()
		*d = time.Since(t.start)
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSDone:              func(httptrace.DNSDoneInfo) { since(&t.dns) },
		ConnectDone:          func(string, string, error) { since(&t.connect) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { since(&t.tls) },
		GotConn:              func(info httptrace.GotConnInfo) { t.mu.Lock(); t.reused = info.Reused; t.mu.Unlock() },
		GotFirstResponseByte: func() { since(&t.firstByte) },
	})
}

func (t *readyTrace) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	at := func(d time.Duration) string {
		if d == 0 {
			return "-"
		}
		return d.Round(time.Millisecond).String()
	}
	return fmt.Sprintf("took %s: dns done at %s, connected at %s, tls done at %s, first byte at %s, reused connection %t",
		at(time.Since(t.start)), at(t.dns), at(t.connect), at(t.tls), at(t.firstByte), t.reused)
}

// githubHostSuffix ends the host name of GitHub's results service, for every account.
const githubHostSuffix = ".actions.githubusercontent.com"

// githubAddress says if u is GitHub's results address: a host of GitHub's results service, or the
// address the backend sent as the backup.
func (s *server) githubAddress(u *url.URL) bool {
	if s.backupURL != nil && u.Scheme == s.backupURL.Scheme && u.Host == s.backupURL.Host {
		return true
	}
	// A secret of the job that is a piece of the address is masked in the runner's log, as "***".
	return u.Scheme == "https" && strings.HasSuffix(u.Hostname(), githubHostSuffix) && !strings.Contains(u.Host, "*")
}

// forward sends every call that is not a cache call to GitHub unchanged, with the caller's headers.
func (s *server) forward(w http.ResponseWriter, r *http.Request) {
	target := s.githubURL.Load()
	if target == nil {
		target = s.backupURL
	}
	if target == nil {
		http.Error(w, "GitHub's results URL is not set", http.StatusBadGateway)
		return
	}
	log.Logger().Infof("forwarding to GitHub: %s %s", r.Method, r.URL.Path)
	(&httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(target) }}).ServeHTTP(w, r)
}
