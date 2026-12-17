package cmd

import (
	"os"

	"github.com/spf13/cobra"
	"github.com/warpbuilds/warpbuild-agent/pkg/app"
	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
	"github.com/warpbuilds/warpbuild-agent/pkg/telemetry"
)

type flagsStruct struct {
	stdoutFile              string
	stderrFile              string
	settingsFile            string
	launchTelemetry         bool
	launchProxyServer       bool
	launchTransparentCache  bool
	launchSandbox           bool
	logLevel                string
	telemetrySigNozEnable   bool
	telemetrySigNozEndpoint string
	telemetrySigNozAPIKey   string
	withSysInit             bool
	renderTelemetryTemplate string
	renderTelemetryVars     string
	renderTelemetryOut      string
}

var flags flagsStruct

// Version is set from goreleaser. "warpbuild-agentd --version" prints it: a VM's start-up script
// reads it to see if the agent on a snapshot image or a saved disk is older than the released one.
var Version = "dev"

var rootCmd = &cobra.Command{
	Use:     "agentd",
	Version: Version,
	Short:   "Manages runner lifecycle",
	Long: `Manages runner lifecycle and synchronizes runner state with the WarpBuild.
	This is run as a daemon on the runner host.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if flags.renderTelemetryTemplate != "" {
			return telemetry.RenderTemplateFile(flags.renderTelemetryTemplate, flags.renderTelemetryVars, flags.renderTelemetryOut)
		}

		err := app.NewApp(cmd.Context(), &app.ApplicationOptions{
			SettingsFile:            flags.settingsFile,
			StdoutFile:              flags.stdoutFile,
			StderrFile:              flags.stderrFile,
			LaunchTelemetry:         flags.launchTelemetry,
			LaunchProxyServer:       flags.launchProxyServer,
			LaunchTransparentCache:  flags.launchTransparentCache,
			LaunchSandbox:           flags.launchSandbox,
			LogLevel:                flags.logLevel,
			TelemetrySigNozEnable:   flags.telemetrySigNozEnable,
			TelemetrySigNozEndpoint: flags.telemetrySigNozEndpoint,
			TelemetrySigNozAPIKey:   flags.telemetrySigNozAPIKey,
			WithSysInit:             flags.withSysInit,
		})
		if err != nil {
			return err
		}

		return nil

	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {

	err := rootCmd.Execute()
	if err != nil {
		os.Exit(1)
	}
}

func ExecuteWithErr() error {
	return rootCmd.Execute()
}

func init() {
	manager.Version = Version

	// Here you will define your flags and configuration settings.
	// Cobra supports persistent flags, which, if defined here,
	// will be global for your application.

	// rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.agentd.yaml)")

	// Cobra also supports local flags, which will only run
	// when this action is called directly.
	rootCmd.PersistentFlags().StringVar(&flags.stdoutFile, "stdout", "", "stdout file")
	rootCmd.PersistentFlags().StringVar(&flags.stderrFile, "stderr", "", "stderr file")
	rootCmd.PersistentFlags().StringVar(&flags.settingsFile, "settings", "", "settings file")
	rootCmd.PersistentFlags().BoolVar(&flags.launchTelemetry, "launch-telemetry", false, "launch telemetry")
	rootCmd.PersistentFlags().BoolVar(&flags.launchProxyServer, "launch-proxy-server", false, "launch proxy server")
	rootCmd.PersistentFlags().BoolVar(&flags.launchTransparentCache, "launch-transparent-cache", false, "launch transparent cache")
	rootCmd.PersistentFlags().BoolVar(&flags.launchSandbox, "launch-sandbox", false, "launch the sandbox data plane")
	rootCmd.PersistentFlags().StringVar(&flags.logLevel, "log-level", "info", "log level (debug, info, warn, error)")
	rootCmd.PersistentFlags().BoolVar(&flags.telemetrySigNozEnable, "telemetry-signoz-enable", false, "enable SigNoz telemetry export")
	rootCmd.PersistentFlags().StringVar(&flags.telemetrySigNozEndpoint, "telemetry-signoz-endpoint", "", "SigNoz OTLP endpoint (e.g., ingest.us.signoz.cloud:443)")
	rootCmd.PersistentFlags().StringVar(&flags.telemetrySigNozAPIKey, "telemetry-signoz-api-key", "", "SigNoz ingestion API key")
	rootCmd.PersistentFlags().BoolVar(&flags.withSysInit, "with-sysinit", false, "run system initialization diagnostics on startup")
	rootCmd.PersistentFlags().StringVar(&flags.renderTelemetryTemplate, "render-telemetry-template", "", "render this collector config template and exit")
	rootCmd.PersistentFlags().StringVar(&flags.renderTelemetryVars, "render-telemetry-vars", "", "JSON inputs for --render-telemetry-template")
	rootCmd.PersistentFlags().StringVar(&flags.renderTelemetryOut, "render-telemetry-out", "", "where --render-telemetry-template writes the config (default stdout)")
}
