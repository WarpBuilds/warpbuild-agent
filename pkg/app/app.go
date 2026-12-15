package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/warpbuilds/warpbuild-agent/pkg/hooks"
	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
	"github.com/warpbuilds/warpbuild-agent/pkg/proxy"
	"github.com/warpbuilds/warpbuild-agent/pkg/sandbox"
	"github.com/warpbuilds/warpbuild-agent/pkg/sysinit"
	"github.com/warpbuilds/warpbuild-agent/pkg/tcache"
	"github.com/warpbuilds/warpbuild-agent/pkg/telemetry"
)

type ApplicationOptions struct {
	SettingsFile            string `json:"settings_file"`
	StdoutFile              string `json:"stdout_file"`
	StderrFile              string `json:"stderr_file"`
	LaunchTelemetry         bool   `json:"launch_telemetry"`
	LaunchProxyServer       bool   `json:"launch_cache_proxy_server"`
	LaunchTransparentCache  bool   `json:"launch_transparent_cache"`
	LaunchSandbox           bool   `json:"launch_sandbox"`
	LogLevel                string `json:"log_level"`
	TelemetrySigNozEnable   bool   `json:"telemetry_signoz_enable"`
	TelemetrySigNozEndpoint string `json:"telemetry_signoz_endpoint"`
	TelemetrySigNozAPIKey   string `json:"telemetry_signoz_api_key"`
	WithSysInit             bool   `json:"with_sysinit"`
}

func (opts *ApplicationOptions) ApplyDefaults() {
	if opts.SettingsFile == "" {
		opts.SettingsFile = "/var/lib/warpbuild-agentd/settings.json"
	}
	if opts.LogLevel == "" {
		opts.LogLevel = "info"
	}
}

type Settings struct {
	Agent     *AgentSettings     `json:"agent"`
	Runner    *RunnerSettings    `json:"runner"`
	Telemetry *TelemetrySettings `json:"telemetry"`
	Proxy     *ProxySettings     `json:"proxy"`
	Sandbox   *SandboxSettings   `json:"sandbox"`
}

func (s *Settings) ApplyDefaults() {
	if s.Telemetry != nil {
		s.Telemetry.ApplyDefaults()
	}
}

type AgentSettings struct {
	WarmWarpdrive           bool   `json:"warm_warpdrive,omitzero"`
	ID                      string `json:"id"`
	PollingSecret           string `json:"polling_secret"`
	RunnerVerificationToken string `json:"runner_verification_token"`
	HostURL                 string `json:"host_url"`
	ExitFileLocation        string `json:"exit_file_location"`
}

type TelemetrySettings struct {
	BaseDirectory string `json:"base_directory"`
	Enabled       bool   `json:"enabled"`
	// At what frequency to push the telemetry data to the server. This is in seconds.
	PushFrequency string `json:"push_frequency"`
	// Port is the port on which the otel receiver is exposed.
	//
	// Default: 33931
	Port int `json:"port"`
}

func (t *TelemetrySettings) ApplyDefaults() {

	if t.Port == 0 {
		t.Port = 33931
	}

}

type ProxySettings struct {
	CacheProxyPort   string `json:"cache_proxy_port"`
	CacheBackendHost string `json:"cache_backend_host"`
}

// TransparentCacheSettings come with the job, in the variable manager.TransparentCacheVariable.
type TransparentCacheSettings struct {
	// Port is the port the cache server listens on.
	//
	// Default: 49161
	Port int `json:"port"`
	// GitHubResultsURL is the backup for GitHub's results address, used when the job hook
	// cannot read it from the runner's log.
	GitHubResultsURL string `json:"github_results_url"`
	// DownloadLimitMBPerSec caps how fast the cache server downloads from storage, for the whole
	// VM, in megabytes per second. 0 means no cap.
	DownloadLimitMBPerSec int `json:"download_limit_mb_per_sec"`
}

func (t *TransparentCacheSettings) ApplyDefaults() {
	if t.Port == 0 {
		t.Port = 49161
	}
}

type SandboxSettings struct {
	sandbox.Options
	ControlTokenFile string `json:"control_token_file"`
	TLSCertFile      string `json:"tls_cert_file"`
	TLSKeyFile       string `json:"tls_key_file"`
}

func readIfSet(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}

	return os.ReadFile(path)
}

func (s *SandboxSettings) resolve() (sandbox.Options, error) {
	opts := s.Options

	token, err := readIfSet(s.ControlTokenFile)
	if err != nil {
		return opts, err
	}
	if token != nil {
		opts.ControlToken = strings.TrimSpace(string(token))
	}

	if opts.TLSCert, err = readIfSet(s.TLSCertFile); err != nil {
		return opts, err
	}
	if opts.TLSKey, err = readIfSet(s.TLSKeyFile); err != nil {
		return opts, err
	}

	return opts, nil
}

type RunnerSettings struct {
	Provider         Provider                         `json:"provider"`
	Github           *GithubSettings                  `json:"github"`
	GithubCRI        *manager.GithubCRIOptions        `json:"github_cri"`
	GithubWindowsCRI *manager.GithubWindowsCRIOptions `json:"github_windows_cri"`
}

type ContainerOptionsVolume struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	AccessMode    string `json:"access_mode"`
}

type GithubSettings struct {
	RunnerDir  string                       `json:"runner_dir"`
	Script     string                       `json:"script"`
	StdoutFile string                       `json:"stdout_file"`
	StderrFile string                       `json:"stderr_file"`
	Envs       manager.EnvironmentVariables `json:"envs"`
}

type Provider string

const (
	ProviderGithub Provider = "github"
	// ProviderGithubCRI is the provider for the github custom runner image.
	ProviderGithubCRI Provider = "github_cri"
)

func NewApp(ctx context.Context, opts *ApplicationOptions) error {

	opts.ApplyDefaults()

	// Initialize logger with default level first
	lm, err := log.Init(&log.InitOptions{
		StdoutFile: opts.StdoutFile,
		StderrFile: opts.StderrFile,
		LogLevel:   opts.LogLevel, // Use application-level log level
	})
	if err != nil {
		return err
	}

	defer lm.Sync()

	log.Logger().Infof("starting warpbuild agent")
	log.Logger().Infof("settings file: %s", opts.SettingsFile)

	// Run sys-init diagnostics if --with-sysinit flag is present
	// The sysinit package will automatically detect the OS and run appropriate diagnostics
	if opts.WithSysInit {
		if err := sysinit.SysInit(); err != nil {
			log.Logger().Errorf("sys-init failed: %v", err)
		}
	}

	var elapsedTime time.Duration
	var settings Settings
	var foundSettings bool
	// read the settings file every 200ms
	// the settings file might not be present at startup
	ticker := time.NewTicker(200 * time.Millisecond)
	for {
		select {
		case <-ticker.C:

			log.Logger().Infof("checking for settings file at %s", opts.SettingsFile)
			log.Logger().Infof("elapsed time: %v", elapsedTime)

			// read the settings file
			settingsData, err := os.ReadFile(opts.SettingsFile)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				log.Logger().Errorf("failed to read settings file: %v", err)
				return err
			}

			log.Logger().Infof("found settings file at %s", opts.SettingsFile)

			// found the settings file, parse it
			if err := json.Unmarshal(settingsData, &settings); err != nil {
				if strings.Contains(err.Error(), "unexpected end of JSON input") {
					log.Logger().Infof("unexpected end of JSON input. We'll retry.")
					continue
				}
				log.Logger().Errorf("failed to parse settings file: %v", err)
				return err
			}

			log.Logger().Debugf("settings: %v", settings)

			foundSettings = true

		case <-ctx.Done():
			log.Logger().Infof("context cancelled")
			return nil
		}

		if foundSettings {
			break
		}
	}

	settings.ApplyDefaults()

	if opts.LaunchTelemetry {
		telemetryCtx, telemetryCtxCancel := context.WithCancel(context.Background())
		defer telemetryCtxCancel()

		// Set up signal handling to catch OS kill signals
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)

		go func() {
			sig := <-sigs
			log.Logger().Infof("Received signal %s, initiating shutdown...", sig)
			telemetryCtxCancel()
		}()

		pushFrequency, _ := time.ParseDuration(settings.Telemetry.PushFrequency)
		if err := telemetry.StartTelemetryCollection(telemetryCtx, &telemetry.TelemetryOptions{
			BaseDirectory:  settings.Telemetry.BaseDirectory,
			RunnerID:       settings.Agent.ID,
			PollingSecret:  settings.Agent.PollingSecret,
			HostURL:        settings.Agent.HostURL,
			Enabled:        settings.Telemetry.Enabled,
			PushFrequency:  pushFrequency,
			Port:           settings.Telemetry.Port,
			SigNozEnable:   opts.TelemetrySigNozEnable,
			SigNozEndpoint: opts.TelemetrySigNozEndpoint,
			SigNozAPIKey:   opts.TelemetrySigNozAPIKey,
		}); err != nil {
			log.Logger().Errorf("failed to start telemetry: %v", err)
		}

	} else if opts.LaunchProxyServer {
		proxy.StartProxyServer(ctx, &proxy.ProxyServerOptions{
			Port: settings.Proxy.CacheProxyPort,
			CacheBackendInfo: proxy.CacheBackendInfo{
				HostURL:   settings.Proxy.CacheBackendHost,
				AuthToken: settings.Agent.RunnerVerificationToken,
			},
		})
	} else if opts.LaunchSandbox {
		if settings.Sandbox == nil {
			log.Logger().Errorf("sandbox settings not configured")

			return errors.New("sandbox settings not configured")
		}

		sandboxOpts, err := settings.Sandbox.resolve()
		if err != nil {
			log.Logger().Errorf("failed to read sandbox control token: %v", err)

			return err
		}

		if err := sandbox.Serve(ctx, sandboxOpts); err != nil {
			log.Logger().Errorf("failed to start sandbox data plane: %v", err)

			return err
		}
	} else if opts.LaunchTransparentCache {
		// The agent starts this server for a job that has transparent cache on, and the server
		// gets the job's variables from the agent.
		var transparentCache TransparentCacheSettings
		if err := json.Unmarshal([]byte(os.Getenv(manager.TransparentCacheVariable)), &transparentCache); err != nil {
			log.Logger().Errorf("transparent cache settings not configured: %v", err)
			return errors.New("transparent cache settings not configured")
		}
		transparentCache.ApplyDefaults()
		var listener net.Listener
		if os.Getenv(tcache.ListenerEnv) != "" {
			file := os.NewFile(3, "transparent cache port")
			var err error
			if listener, err = net.FileListener(file); err != nil {
				log.Logger().Errorf("transparent cache: the port's socket from the agent cannot be used: %v", err)
				return err
			}
			_ = file.Close()
		}

		if err := tcache.Start(ctx, tcache.Options{
			Port:             transparentCache.Port,
			CacheBackendHost: settings.Proxy.CacheBackendHost,
			AuthToken:        settings.Agent.RunnerVerificationToken,

			GitHubResultsURL:      transparentCache.GitHubResultsURL,
			ForwardOnly:           os.Getenv(tcache.ForwardOnlyEnv) != "",
			DownloadLimitMBPerSec: transparentCache.DownloadLimitMBPerSec,
			GitHubURLFile:         os.Getenv(tcache.GitHubURLFileEnv),
			DropsFile:             os.Getenv(tcache.DropsEnv),
			EarlySaves:            os.Getenv(tcache.EarlySavesEnv) != "",
			Listener:              listener,
		}); err != nil {
			log.Logger().Errorf("failed to start transparent cache: %v", err)
			return err
		}
	} else {
		telemetryPort := 0
		if settings.Telemetry != nil {
			telemetryPort = settings.Telemetry.Port
		}

		agent, err := manager.NewAgent(&manager.AgentOptions{
			WarmWarpdrive:           settings.Agent.WarmWarpdrive,
			ID:                      settings.Agent.ID,
			PollingSecret:           settings.Agent.PollingSecret,
			HostURL:                 settings.Agent.HostURL,
			ExitFileLocation:        settings.Agent.ExitFileLocation,
			SettingsFile:            opts.SettingsFile,
			TelemetryPort:           telemetryPort,
			CacheBackendHost:        settings.Proxy.CacheBackendHost,
			RunnerVerificationToken: settings.Agent.RunnerVerificationToken,
		})
		if err != nil {
			log.Logger().Errorf("failed to create agent: %v", err)
			return err
		}

		startAgentOpts := manager.StartAgentOptions{
			Manager: &manager.ManagerOptions{
				Provider: manager.Provider(string(settings.Runner.Provider)),
			},
		}
		switch startAgentOpts.Manager.Provider {
		case manager.ProviderGithub:
			startAgentOpts.Manager.Github = &manager.GithubOptions{
				RunnerDir:  settings.Runner.Github.RunnerDir,
				Script:     settings.Runner.Github.Script,
				StdoutFile: settings.Runner.Github.StdoutFile,
				StderrFile: settings.Runner.Github.StderrFile,
				Envs:       settings.Runner.Github.Envs,
			}
		case manager.ProviderGithubCRI:
			startAgentOpts.Manager.GithubCRI = settings.Runner.GithubCRI
		case manager.ProviderGithubWindowsCRI:
			startAgentOpts.Manager.GithubWindowsCRI = settings.Runner.GithubWindowsCRI
		default:
			log.Logger().Errorf("unknown provider: %s", startAgentOpts.Manager.Provider)
			return errors.New("unknown provider")
		}

		err = agent.StartAgent(ctx, &startAgentOpts)
		if err != nil {
			log.Logger().Errorf("failed to start agent: %v", err)
			return err
		}
	}

	log.Logger().Infof("Shutdown complete.")
	return nil
}
