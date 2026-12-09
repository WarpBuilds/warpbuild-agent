package cmd

import (
	"context"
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
	RunE:  runCache(buildcache.Serve),
}

var cacheFinishCmd = &cobra.Command{
	Use:   "finish",
	Short: "Stop the cache: trim it if this job saves it, print the stats on the console and unmount the disk",
	RunE:  runCache(buildcache.Finish),
}

func runCache(run func(context.Context, buildcache.Options, log.ILogger) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		cmd.SilenceUsage = true
		lm, err := log.Init(&log.InitOptions{StdoutFile: flags.stdoutFile, StderrFile: flags.stderrFile, LogLevel: flags.logLevel})
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()

		return run(ctx, buildcache.HostOptions(), lm.Logger())
	}
}

func init() {
	cacheCmd.AddCommand(cacheServeCmd, cacheFinishCmd)
	rootCmd.AddCommand(cacheCmd)
}
