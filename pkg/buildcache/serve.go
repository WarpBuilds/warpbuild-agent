package buildcache

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/reapi"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/turbo"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

const (
	ToolBazel = "bazel"
	ToolTurbo = "turbo"

	statsFile     = "stats.json"
	portFile      = "port"
	turboPortFile = "turbo-port"

	loopback   = "127.0.0.1"
	writeEnv   = "WARPBUILD_BAZEL_CACHE_WRITE"
	blockBegin = "# BEGIN warpbuild bazel cache"
	blockNote  = "# Needs Bazel 6.3 or later. To turn this off, remove bazel.cache=true from runs-on."
	blockEnd   = "# END warpbuild bazel cache"
	statsLine  = "warpbuild-bazel-cache-stats "
	// Recorded when an attach starts, so a job stopped mid-attach still reports one.
	unfinished = "the cache disk is not attached: the attach did not finish"

	// Every attached disk shows the same serial; sandboxd pins the cache disk to PCI slot 6.
	cacheDiskPath = "/dev/disk/by-path/pci-0000:00:06.0"
	cacheLabel    = "wb-cache"
	mountinfoPath = "/proc/self/mountinfo"

	deviceWait    = 45 * time.Second
	formatTimeout = 2 * time.Minute
	pollEvery     = 100 * time.Millisecond
	flushEvery    = 5 * time.Second
)

// sandboxd kills a guest that takes over 45s to power off, and a killed VM saves no disk at all.
const (
	stopGrace    = 2 * time.Second
	attachDrain  = 2 * time.Second
	serveStop    = 5 * time.Second
	afterTrim    = 5 * time.Second
	trimGrace    = time.Second
	finishBudget = 25 * time.Second
)

type Options struct {
	RunDir   string
	MountDir string
	Bazelrc  string
	Console  string
	Writer   bool
	// Tools are the build tools whose caches cache serve serves. With none it serves Bazel's, as it did before it
	// knew another.
	Tools []string
}

func (o Options) tools() ([]string, error) {
	if len(o.Tools) == 0 {
		return []string{ToolBazel}, nil
	}
	for i, tool := range o.Tools {
		if (tool != ToolBazel && tool != ToolTurbo) || slices.Contains(o.Tools[:i], tool) {
			return nil, fmt.Errorf("cannot serve the caches of %q: the tools are %s and %s, each named once", o.Tools, ToolBazel, ToolTurbo)
		}
	}

	return o.Tools, nil
}

func HostOptions() Options {
	return Options{
		RunDir:   "/run/warpbuild-bazel-cache",
		MountDir: "/mnt/warpbuild-cache",
		Bazelrc:  "/etc/bazel.bazelrc",
		Console:  "/dev/ttyS0",
		Writer:   os.Getenv(writeEnv) == "true",
	}
}

func (o Options) disk(logger log.ILogger) cacheDisk {
	return newBlockDisk(o.MountDir, logger.Warnf)
}

func Serve(ctx context.Context, opts Options, logger log.ILogger) error {
	s, err := start(ctx, opts, opts.disk(logger), opts.report, logger)
	if err != nil {
		return err
	}

	return s.run(ctx)
}

// front is one tool's cache protocol, on a loopback port of its own.
type front struct {
	name  string
	ln    net.Listener
	serve func(net.Listener) error
	// stop ends serve within stopGrace.
	stop func()
}

type server struct {
	fronts []front
	served chan error
	gate   *gate
	stats  *counters
	log    log.ILogger
}

func start(ctx context.Context, opts Options, disk cacheDisk, report func(Stats) error, logger log.ILogger) (*server, error) {
	tools, err := opts.tools()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.RunDir, 0o755); err != nil {
		return nil, err
	}
	stats, err := loadCounters(filepath.Join(opts.RunDir, statsFile))
	if err != nil {
		return nil, err
	}
	stats.update(func(s *Stats) { s.Writer = opts.Writer })
	g := newGate(ctx, disk, stats, opts.MountDir, report, logger)

	// A block that an earlier serve left would point Bazel at a port nothing listens on.
	if !slices.Contains(tools, ToolBazel) {
		if err := removeBlock(opts.Bazelrc); err != nil {
			return nil, fmt.Errorf("remove the cache from %s: %w", opts.Bazelrc, err)
		}
	}
	s := &server{served: make(chan error, len(tools)), gate: g, stats: stats, log: logger}
	for _, tool := range tools {
		open := bazelFront
		if tool == ToolTurbo {
			open = turboFront
		}
		f, err := open(opts, g, stats)
		if err != nil {
			for _, opened := range s.fronts {
				err = errors.Join(err, opened.ln.Close())
			}
			return nil, err
		}
		s.fronts = append(s.fronts, f)
	}
	for _, f := range s.fronts {
		go func() { s.served <- f.serve(f.ln) }()
	}
	if err := notifyReady(); err != nil {
		s.stop()
		return nil, fmt.Errorf("tell systemd the cache is ready: %w", err)
	}
	for _, f := range s.fronts {
		logger.Infof("serving the %s cache on %s", f.name, f.ln.Addr())
	}

	return s, nil
}

// Reusing the port of an earlier cache serve keeps what the job was told right after a restart.
func listenOn(runDir, file string) (net.Listener, int, error) {
	path := filepath.Join(runDir, file)
	ln, err := listen(path)
	if err != nil {
		return nil, 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := writeAtomic(path, []byte(strconv.Itoa(port)+"\n")); err != nil {
		return nil, 0, errors.Join(err, ln.Close())
	}

	return ln, port, nil
}

func bazelFront(opts Options, g *gate, stats *counters) (front, error) {
	ln, port, err := listenOn(opts.RunDir, portFile)
	if err != nil {
		return front{}, err
	}
	if err := addBlock(opts.Bazelrc, port); err != nil {
		return front{}, errors.Join(fmt.Errorf("add the cache to %s: %w", opts.Bazelrc, err), ln.Close())
	}
	srv := reapi.New(g, stats).GRPC()

	return front{name: "Bazel", ln: ln, serve: srv.Serve, stop: func() {
		force := time.AfterFunc(stopGrace, srv.Stop)
		srv.GracefulStop()
		force.Stop()
	}}, nil
}

// Only the job's own processes reach the port, so Turborepo's token and team are not looked at. The job's hook puts
// the port in TURBO_API.
func turboFront(opts Options, g *gate, stats *counters) (front, error) {
	ln, _, err := listenOn(opts.RunDir, turboPortFile)
	if err != nil {
		return front{}, err
	}
	srv := turbo.New(g, stats.turbo(), !opts.Writer).HTTP()
	serve := func(ln net.Listener) error {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}

		return nil
	}

	return front{name: "Turborepo", ln: ln, serve: serve, stop: func() {
		ctx, cancel := context.WithTimeout(context.Background(), stopGrace)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
	}}, nil
}

// stop also waits for every front: a stop that got ahead of Serve leaves the listener to it, and a restart needs the
// port.
func (s *server) stop() {
	var stopping sync.WaitGroup
	for _, f := range s.fronts {
		stopping.Go(f.stop)
	}
	stopping.Wait()
	for range s.fronts {
		<-s.served
	}
}

func (s *server) run(ctx context.Context) error {
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case err := <-s.served:
			return err
		case <-tick.C:
			s.gate.flush()
		case <-ctx.Done():
			s.stop()
			s.gate.wait(attachDrain)
			s.log.Infof("stopped serving the cache")
			return s.stats.flush()
		}
	}
}

func listen(portPath string) (net.Listener, error) {
	if b, err := os.ReadFile(portPath); err == nil {
		if port, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && port > 0 {
			if ln, err := net.Listen("tcp", net.JoinHostPort(loopback, strconv.Itoa(port))); err == nil {
				return ln, nil
			}
		}
	}

	return net.Listen("tcp", net.JoinHostPort(loopback, "0"))
}

// The unit is Type=notify, so the setup script's systemctl start returns once this is sent.
func notifyReady() error {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return nil
	}
	conn, err := net.Dial("unixgram", addr)
	if err != nil {
		return err
	}
	_, err = conn.Write([]byte("READY=1"))

	return errors.Join(err, conn.Close())
}
