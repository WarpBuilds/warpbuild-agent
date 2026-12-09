package buildcache

import (
	"context"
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

	flushEvery = 5 * time.Second
	// cache finish kills a cache serve that has not stopped within serveStop (5s).
	stopGrace   = 2 * time.Second
	attachDrain = 2 * time.Second
)

type Options struct {
	RunDir   string
	MountDir string
	EnvFile  string
	Bazelrc  string
	Console  string
}

func HostOptions() Options {
	return Options{
		RunDir:   "/run/warpbuild-bazel-cache",
		MountDir: "/mnt/warpbuild-cache",
		EnvFile:  "/etc/warpbuild/bazel-cache.env",
		Bazelrc:  "/etc/bazel.bazelrc",
		Console:  "/dev/ttyS0",
	}
}

func (o Options) disk() Disk {
	return newBlockDisk(o.MountDir)
}

func Serve(ctx context.Context, opts Options, logger log.ILogger) error {
	return serve(ctx, opts, opts.disk(), logger)
}

func serve(ctx context.Context, opts Options, disk Disk, logger log.ILogger) error {
	if err := os.MkdirAll(opts.RunDir, 0o755); err != nil {
		return err
	}
	stats, err := loadCounters(filepath.Join(opts.RunDir, statsFile))
	if err != nil {
		return err
	}
	if w, err := writer(opts.EnvFile); err == nil {
		stats.update(func(s *Stats) { s.Writer = w })
	}
	g := newGate(ctx, disk, stats, filepath.Join(opts.MountDir, storeDir), opts.Console, logger)
	gs := reapi.New(g, stats).GRPC()

	portPath := filepath.Join(opts.RunDir, portFile)
	ln, err := listen(portPath)
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := writeAtomic(portPath, []byte(strconv.Itoa(port)+"\n"), 0o644); err != nil {
		ln.Close()
		return err
	}
	if opts.Bazelrc != "" {
		if err := addBlock(opts.Bazelrc, port); err != nil {
			logger.Warnf("add the cache to %s: %v", opts.Bazelrc, err)
		}
	}
	logger.Infof("serving the Bazel cache on 127.0.0.1:%d", port)

	served := make(chan error, 1)
	go func() { served <- gs.Serve(ln) }()
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case err := <-served:
			return err
		case <-tick.C:
			if err := stats.flush(); err != nil {
				logger.Warnf("write the stats: %v", err)
			}
		case <-ctx.Done():
			stop(gs)
			g.wait(attachDrain)
			logger.Infof("stopped serving the Bazel cache")
			return stats.flush()
		}
	}
}

// Reusing the port of an earlier cache serve keeps the bazelrc right after a restart.
func listen(portPath string) (net.Listener, error) {
	if b, err := os.ReadFile(portPath); err == nil {
		if port, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && port > 0 {
			if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
				return ln, nil
			}
		}
	}

	return net.Listen("tcp", "127.0.0.1:0")
}

func stop(gs *grpc.Server) {
	done := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopGrace):
		gs.Stop()
		<-done
	}
}
