package manager

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

const (
	Interval = 1 * time.Second
)

type StartAgentOptions struct {
	Manager *ManagerOptions `json:"manager"`
}

type IAgent interface {
	StartAgent(ctx context.Context, opts *StartAgentOptions) error
}

type AgentOptions struct {
	WarmWarpdrive bool `json:"warm_warpdrive,omitzero"`
	// ID is the warpbuild assigned id.
	ID               string `json:"id"`
	PollingSecret    string `json:"polling_secret"`
	HostURL          string `json:"host_url"`
	ExitFileLocation string `json:"exit_file_location"`
	// WindowsOptions are options for the windows agent.
	WindowsOptions *WindowsOptions `json:"windows_options"`
	// SettingsFile is the agent's settings file. The cache server, which the agent starts as its
	// own child, reads the same one.
	SettingsFile string `json:"settings_file"`
	// TransparentCache is nil when transparent cache is off for the job this VM is given. It is
	// set when the job arrives, from the job's variables.
	TransparentCache *TransparentCacheOptions `json:"transparent_cache"`
	TelemetryPort    int                      `json:"telemetry_port"`
	// CacheBackendHost + RunnerVerificationToken let a claude agent upload its deliverables to
	// backend-cache (via the node warp-cache client).
	CacheBackendHost        string `json:"cache_backend_host"`
	RunnerVerificationToken string `json:"runner_verification_token"`
}

// TransparentCacheVariable is the job variable that turns transparent cache on. The backend sets
// it only for a job that gets it, because a VM can start before its organization is known. Its
// value is the settings as JSON.
const TransparentCacheVariable = "WARPBUILD_TRANSPARENT_CACHE"

type TransparentCacheOptions struct {
	// SettingsFile is passed to the cache server.
	SettingsFile     string `json:"settings_file"`
	Port             int    `json:"port"`
	GitHubResultsURL string `json:"github_results_url"`
}

// transparentCacheForJob reads the job's variables. It gives nil when the job does not have
// transparent cache on, or its settings cannot be read: the job then uses GitHub's cache.
func transparentCacheForJob(variables map[string]string, settingsFile string) *TransparentCacheOptions {
	value := variables[TransparentCacheVariable]
	if value == "" {
		return nil
	}
	transparentCache := &TransparentCacheOptions{Port: 49161}
	if err := json.Unmarshal([]byte(value), transparentCache); err != nil {
		log.Logger().Errorf("transparent cache: off, the job's settings could not be read: %v", err)
		return nil
	}
	transparentCache.SettingsFile = settingsFile
	return transparentCache
}

type WindowsOptions struct {
	ServiceName string `json:"service_name"`
}

func NewAgent(opts *AgentOptions) (IAgent, error) {
	cfg := warpbuild.NewConfiguration()

	if opts.HostURL == "" {
		return nil, fmt.Errorf("host url is required")
	}

	cfg.Servers[0].URL = opts.HostURL
	cfg.UserAgent = "warpbuild-agent"

	wb := warpbuild.NewAPIClient(cfg)
	return &agentImpl{
		client:           wb,
		id:               opts.ID,
		pollingSecret:    opts.PollingSecret,
		hostURL:          opts.HostURL,
		exitFileLocation: opts.ExitFileLocation,
		opts:             opts,
	}, nil
}

type agentImpl struct {
	client           *warpbuild.APIClient
	id               string
	pollingSecret    string
	hostURL          string
	exitFileLocation string
	opts             *AgentOptions
}

type ExitFile struct {
	ExitCode     int                `json:"exit_code"`
	MachineState RunnerMachineState `json:"machine_state"`
}

type RunnerMachineState string

const (
	RunnerMachineStateDirty RunnerMachineState = "dirty"
)

func (a *agentImpl) StartAgent(ctx context.Context, opts *StartAgentOptions) error {

	if a.exitFileLocation == "" {
		return fmt.Errorf("exit file location is required")
	}

	drive := detectWarpdrive(a.opts.WarmWarpdrive, warpdriveHelper)
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:

			if err := a.verifyExitFile(); err != nil {
				log.Logger().Errorf("exit file verification failed: %v", err)
				log.Logger().Infof("Runner will not be started and polling will not happen.")
				continue
			}

			log.Logger().Infof("host url: %s", a.hostURL)
			log.Logger().Infof("checking for runner instance allocation details for %s", a.id)

			// Only this manager can request a job token. Telemetry polls with its own client.
			const capability = "X-WarpBuild-Buildkite"
			headers := a.client.GetConfig().DefaultHeader
			if _, err := exec.LookPath(buildkiteAgent); err == nil && a.opts.RunnerVerificationToken != "" {
				headers[capability] = "job-token-v1"
			} else {
				delete(headers, capability)
			}
			request := a.client.V1RunnerInstanceAPI.
				GetRunnerInstanceAllocationDetails(ctx, a.id).
				XPOLLINGSECRET(a.pollingSecret)
			if drive.state != "" {
				request = request.XWarpdriveGuest(drive.state)
			}
			allocationDetails, resp, err := request.Execute()
			if err != nil {
				// get url from resp
				log.Logger().Errorf("failed to get runner instance allocation details: %v", err)
				log.Logger().Errorf("Response: %+v", resp)
				continue
			}

			if allocationDetails == nil {
				log.Logger().Infof("No runner instance allocation details found. Retrying in %s", Interval)
				continue
			}

			if drive.wait(ctx, allocationDetails, mountWarpdrive) {
				continue
			}

			if allocationDetails.Status == nil || *allocationDetails.Status != "assigned" {
				status := "<nil>"
				if allocationDetails.Status != nil {
					status = *allocationDetails.Status
				}
				log.Logger().Infof("runner instance allocation details status: %s", status)
				log.Logger().Infof("Retrying in %s", Interval)
				continue
			}

			switch application := runnerApplication(allocationDetails); application {
			case ProviderClaudeAgent:
				if err := a.handleClaudeAgentAllocation(ctx, allocationDetails); err != nil {
					return err
				}
			case ProviderBuildkite:
				if err := a.handleBuildkiteAllocation(ctx, opts, allocationDetails); err != nil {
					return err
				}
			case ProviderGithub:
				if err := a.handleGithubAllocation(ctx, opts, allocationDetails); err != nil {
					return err
				}
			default:
				log.Logger().Warnf("assigned allocation has an unknown runner application %q; retrying in %s", application, Interval)
			}

		case <-ctx.Done():
			log.Logger().Infof("Context cancelled. Agent is exiting...")
			return nil
		}
	}

}

// runnerApplication is GitHub when the value is empty, as from an old backend.
func runnerApplication(details *warpbuild.CommonsRunnerInstanceAllocationDetails) Provider {
	return cmp.Or(Provider(details.GetRunnerApplication()), ProviderGithub)
}

func (a *agentImpl) handleGithubAllocation(ctx context.Context, opts *StartAgentOptions, allocationDetails *warpbuild.CommonsRunnerInstanceAllocationDetails) error {
	if allocationDetails.GhRunnerApplicationDetails == nil || allocationDetails.GhRunnerApplicationDetails.Variables == nil {
		log.Logger().Warnf("assigned allocation missing GitHub runner application details; retrying in %s", Interval)
		return nil
	}

	log.Logger().Infof("Setting additonal environment variables")
	for key, val := range *allocationDetails.GhRunnerApplicationDetails.Variables {
		os.Setenv(key, val)
	}

	a.opts.TransparentCache = transparentCacheForJob(*allocationDetails.GhRunnerApplicationDetails.Variables, a.opts.SettingsFile)

	if opts.Manager.Provider == ProviderGithubCRI {
		for key, val := range *allocationDetails.GhRunnerApplicationDetails.Variables {
			opts.Manager.GithubCRI.CMDOptions.Envs = append(opts.Manager.GithubCRI.CMDOptions.Envs, EnvironmentVariable{
				Key:   key,
				Value: val,
			})
		}
	}

	log.Logger().Infof("Starting runner")
	m := NewManager(opts.Manager)
	startRunnerOutput, err := m.StartRunner(ctx, &StartRunnerOptions{
		JitToken:     *allocationDetails.GhRunnerApplicationDetails.Jit,
		AgentOptions: a.opts,
	})
	if err != nil {
		log.Logger().Errorf("failed to start runner: %v", err)
		return err
	}

	if startRunnerOutput.RunCompletedSuccessfully {
		if err := a.writeExitFile(ctx, startRunnerOutput); err != nil {
			log.Logger().Errorf("failed to write exit file: %v", err)
			return err
		}
	}
	return nil
}

func (a *agentImpl) handleClaudeAgentAllocation(ctx context.Context, allocationDetails *warpbuild.CommonsRunnerInstanceAllocationDetails) error {
	startRunnerOutput, err := a.startClaudeAgent(ctx, allocationDetails)
	if err != nil {
		log.Logger().Errorf("failed to start claude agent worker: %v", err)
		return err
	}
	if startRunnerOutput.RunCompletedSuccessfully {
		if err := a.writeExitFile(ctx, startRunnerOutput); err != nil {
			log.Logger().Errorf("failed to write exit file: %v", err)
			return err
		}
	}
	return nil
}

func (a *agentImpl) startClaudeAgent(ctx context.Context, allocationDetails *warpbuild.CommonsRunnerInstanceAllocationDetails) (*StartRunnerOutput, error) {
	details := allocationDetails.ClaudeAgentApplicationDetails
	if details == nil {
		return nil, fmt.Errorf("claude_agent allocation is missing claude_agent_application_details")
	}

	log.Logger().Infof("Starting Claude managed-agent worker for session %s", details.GetSessionId())

	copts := DefaultClaudeOptions(details.GetMaxIdle())
	copts.HostURL = a.hostURL
	copts.PollingSecret = a.pollingSecret
	copts.RunnerInstanceID = a.id
	copts.EnvID = details.GetEnvId()
	copts.EnvKey = details.GetEnvKey()
	copts.SessionID = details.GetSessionId()
	if details.WorkId != nil {
		copts.WorkID = *details.WorkId
	}
	copts.CacheBackendHost = a.opts.CacheBackendHost
	copts.RunnerVerificationToken = a.opts.RunnerVerificationToken
	if err := provisionClaudeWorker(copts); err != nil {
		return nil, err
	}
	m := NewManager(&ManagerOptions{Provider: ProviderClaudeAgent, Claude: copts})
	return m.StartRunner(ctx, &StartRunnerOptions{AgentOptions: a.opts})
}

func (a *agentImpl) writeExitFile(ctx context.Context, opts *StartRunnerOutput) error {
	log.Logger().Infof("Runner completed successfully. Marking vm as dirty")

	ef := &ExitFile{
		ExitCode:     0,
		MachineState: RunnerMachineStateDirty,
	}

	data, err := json.Marshal(ef)
	if err != nil {
		log.Logger().Errorf("failed to marshal exit file: %v", err)
		return err
	}

	f, err := os.Create(a.exitFileLocation)
	if err != nil && !os.IsExist(err) {
		log.Logger().Errorf("failed to create exit file: %v", err)
		return err
	}

	defer f.Close()

	_, err = f.Write(data)
	if err != nil {
		log.Logger().Errorf("failed to write exit file: %v", err)
		return err
	}

	log.Logger().Infof("Exiting...")
	return nil

}

func (a *agentImpl) verifyExitFile() error {
	// read the exit file
	log.Logger().Infof("Verifying exit file at %s", a.exitFileLocation)

	f, err := os.Open(a.exitFileLocation)
	if err != nil && os.IsNotExist(err) {
		log.Logger().Infof("exit file does not exist. VM is clean. Continuing with agent startup...")
		// the exit file does not exist which means the vm is clean
		return nil
	} else if err != nil {
		log.Logger().Errorf("failed to open exit file: %v", err)
		return err
	}
	defer f.Close()

	// read the exit file
	var ef ExitFile
	err = json.NewDecoder(f).Decode(&ef)
	if err != nil {
		log.Logger().Errorf("failed to decode exit file: %v", err)
		return err
	}

	if ef.MachineState == RunnerMachineStateDirty {
		log.Logger().Errorf("exit file exists and machine state is dirty. Exiting...")
		return fmt.Errorf("exit file exists and machine state is dirty. VMs must be clean before starting the agent")
	} else {
		log.Logger().Infof("exit file exists and machine state is '%s'. Continuing with agent startup...", ef.MachineState)
	}

	return nil

}
