package cmd

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

var cacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Runs the job's Bazel remote cache",
}

var cacheServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Serve REAPI on 127.0.0.1; mount the repo's cache disk on the first data call",
	RunE: func(cmd *cobra.Command, args []string) error {
		logger, err := cacheLogger()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		return buildcache.Serve(ctx, buildcache.HostOptions(), logger)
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
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		return buildcache.Finish(ctx, buildcache.HostOptions(), logger)
	},
}

func cacheLogger() (log.ILogger, error) {
	lm, err := log.Init(&log.InitOptions{StdoutFile: flags.stdoutFile, StderrFile: flags.stderrFile, LogLevel: flags.logLevel})
	if err != nil {
		return nil, err
	}

	return lm.Logger(), nil
}

func init() {
	cacheCmd.AddCommand(cacheServeCmd, cacheFinishCmd)
	rootCmd.AddCommand(cacheCmd)
}
