package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/warpbuilds/warpbuild-agent/pkg/app"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

var cacheFlags buildcache.Options

var cacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Runs the job's Bazel remote cache",
}

var cacheServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Serve REAPI on 127.0.0.1; ask for the repo's cache disk at once and mount it on the first data call",
	RunE: func(cmd *cobra.Command, args []string) error {
		logger, err := cacheLogger()
		if err != nil {
			return err
		}
		opts := cacheFlags
		if opts.Backend, err = cacheBackend(); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		return buildcache.Serve(ctx, opts, logger)
	},
}

var cacheFinishCmd = &cobra.Command{
	Use:   "finish",
	Short: "Stop the cache: trim it if this job saves it, print the stats on the console and unmount the disk",
	RunE: func(cmd *cobra.Command, args []string) error {
		logger, err := cacheLogger()
		if err != nil {
			return err
		}
		opts := cacheFlags
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		return buildcache.Finish(ctx, opts, logger)
	},
}

func cacheLogger() (log.ILogger, error) {
	lm, err := log.Init(&log.InitOptions{StdoutFile: flags.stdoutFile, StderrFile: flags.stderrFile, LogLevel: flags.logLevel})
	if err != nil {
		return nil, err
	}

	return lm.Logger(), nil
}

func cacheBackend() (buildcache.Backend, error) {
	opts := &app.ApplicationOptions{SettingsFile: flags.settingsFile}
	opts.ApplyDefaults()
	b, err := os.ReadFile(opts.SettingsFile)
	if err != nil {
		return buildcache.Backend{}, err
	}
	var settings app.Settings
	if err := json.Unmarshal(b, &settings); err != nil {
		return buildcache.Backend{}, fmt.Errorf("parse %s: %w", opts.SettingsFile, err)
	}
	if settings.Agent == nil {
		return buildcache.Backend{}, errors.New(opts.SettingsFile + " has no agent settings")
	}

	return buildcache.Backend{
		HostURL:  settings.Agent.HostURL,
		RunnerID: settings.Agent.ID,
		Token:    settings.Agent.RunnerVerificationToken,
	}, nil
}

func init() {
	f := cacheCmd.PersistentFlags()
	f.StringVar(&cacheFlags.RunDir, "run-dir", "/run/warpbuild-bazel-cache", "where the port and stats files live")
	f.StringVar(&cacheFlags.MountDir, "mount-dir", "/mnt/warpbuild-cache", "where the cache disk is mounted")
	f.StringVar(&cacheFlags.EnvFile, "env-file", "/etc/warpbuild/bazel-cache.env", "the setup script's settings, with WRITE=true for jobs whose disk is saved")
	f.StringVar(&cacheFlags.Bazelrc, "bazelrc", "/etc/bazel.bazelrc", "the bazelrc whose cache block cache finish removes")
	f.StringVar(&cacheFlags.Console, "console", "/dev/ttyS0", "the serial console the stats are printed on, for sandboxd to read when the VM stops")
	f.BoolVar(&cacheFlags.PlainDir, "plain-dir", false, "serve --mount-dir as a plain directory: no disk to find, format or mount")
	cacheCmd.AddCommand(cacheServeCmd, cacheFinishCmd)
	rootCmd.AddCommand(cacheCmd)
}
