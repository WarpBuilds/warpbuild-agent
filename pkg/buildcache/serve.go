package buildcache

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/reapi"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

const (
	statsFile = "stats.json"
	portFile  = "port"
	storeDir  = "bazel"

	loopback   = "127.0.0.1"
	writeEnv   = "WARPBUILD_BAZEL_CACHE_WRITE"
	blockBegin = "# BEGIN warpbuild bazel cache"
	blockEnd   = "# END warpbuild bazel cache"
	statsLine  = "warpbuild-bazel-cache-stats "
	// Recorded when an attach starts, so a job stopped mid-attach still reports one.
	unfinished = "the cache disk is not attached: the attach did not finish"

	// Every attached disk shows the same serial; sandboxd pins the cache disk to PCI slot 6.
	cacheDiskPath = "/dev/disk/by-path/pci-0000:00:06.0"
	cacheLabel    = "wb-cache"
	mountinfoPath = "/proc/self/mountinfo"
	// An earlier job had root in its VM, and its disk is mounted here: no links are followed, no device or setuid file
	// works, and the superblock does not get to choose a kernel panic on an error.
	mountOptions = "noatime,nodev,nosuid,noexec,nosymfollow,discard,noinit_itable,errors=remount-ro"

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

func (o Options) disk() cacheDisk {
	return newBlockDisk(o.MountDir)
}

func Serve(ctx context.Context, opts Options, logger log.ILogger) error {
	s, err := start(ctx, opts, opts.disk(), opts.report, logger)
	if err != nil {
		return err
	}

	return s.run(ctx)
}

type server struct {
	ln     net.Listener
	grpc   *grpc.Server
	served chan error
	gate   *gate
	stats  *counters
	log    log.ILogger
}

func start(ctx context.Context, opts Options, disk cacheDisk, report func(Stats) error, logger log.ILogger) (*server, error) {
	if err := os.MkdirAll(opts.RunDir, 0o755); err != nil {
		return nil, err
	}
	stats, err := loadCounters(filepath.Join(opts.RunDir, statsFile))
	if err != nil {
		return nil, err
	}
	stats.update(func(s *Stats) { s.Writer = opts.Writer })
	g := newGate(ctx, disk, stats, filepath.Join(opts.MountDir, storeDir), report, logger)

	portPath := filepath.Join(opts.RunDir, portFile)
	ln, err := listen(portPath)
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := writeAtomic(portPath, []byte(strconv.Itoa(port)+"\n")); err != nil {
		return nil, errors.Join(err, ln.Close())
	}
	if err := addBlock(opts.Bazelrc, port); err != nil {
		return nil, errors.Join(fmt.Errorf("add the cache to %s: %w", opts.Bazelrc, err), ln.Close())
	}
	s := &server{ln: ln, grpc: reapi.New(g, stats).GRPC(), served: make(chan error, 1), gate: g, stats: stats, log: logger}
	go func() { s.served <- s.grpc.Serve(s.ln) }()
	if err := notifyReady(); err != nil {
		s.grpc.Stop()
		return nil, fmt.Errorf("tell systemd the cache is ready: %w", err)
	}
	logger.Infof("serving the Bazel cache on %s", s.ln.Addr())

	return s, nil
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
			force := time.AfterFunc(stopGrace, s.grpc.Stop)
			s.grpc.GracefulStop()
			force.Stop()
			s.gate.wait(attachDrain)
			s.log.Infof("stopped serving the Bazel cache")
			return s.stats.flush()
		}
	}
}

// Reusing the port of an earlier cache serve keeps the bazelrc right after a restart.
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
