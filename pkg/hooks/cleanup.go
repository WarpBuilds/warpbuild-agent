package hooks

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
	"github.com/warpbuilds/warpbuild-agent/pkg/warpbuild"
)

// CLEANUP_CALLBACK_HOOK is defined in pkg/manager so the hook run order can name it.
const CLEANUP_CALLBACK_HOOK = manager.CLEANUP_CALLBACK_HOOK

type CleanupCallbackHook struct{}

var _ manager.IPostEndHook = &CleanupCallbackHook{}

func init() {
	manager.RegisterHook[manager.IPostEndHook](&CleanupCallbackHook{})
}

func NewWarpBuildClient(opts *manager.AgentOptions) *warpbuild.APIClient {
	cfg := warpbuild.NewConfiguration()
	cfg.Servers[0].URL = opts.HostURL
	cfg.UserAgent = manager.UserAgent()
	return warpbuild.NewAPIClient(cfg)
}

// HookID implements manager.IPostEndHook.
func (*CleanupCallbackHook) HookID() string {
	return CLEANUP_CALLBACK_HOOK
}

// PostEndHook implements manager.IPostEndHook.
func (*CleanupCallbackHook) PostEndHook(ctx context.Context, opts *manager.PostEndHookOptions) error {
	ticker := time.NewTicker(5 * time.Second)
	for {
		select {
		case <-ticker.C:
			res, err := callCleanupHook(ctx, opts)
			if err != nil {
				log.Logger().Errorf("failed to call cleanup hook runner instance: %v", err)
				continue
			}
			if res.StatusCode == http.StatusOK {
				return nil
			}
		case <-ctx.Done():
			log.Logger().Infof("Context cancelled. Agent is exiting...")
			return nil
		}
	}
}

// callCleanupHook sends a reason through manager.PostRunnerInstance because the generated call has no body. Without a
// reason, the call stays the generated one, which every backend version accepts.
func callCleanupHook(ctx context.Context, opts *manager.PostEndHookOptions) (*http.Response, error) {
	agent := opts.StartRunnerOptions.AgentOptions
	if opts.CleanupReason == "" {
		_, res, err := NewWarpBuildClient(agent).V1RunnerInstanceAPI.
			RunnerInstanceCleanupHook(ctx, agent.ID).
			XPOLLINGSECRET(agent.PollingSecret).
			Execute()
		return res, err
	}

	body, err := json.Marshal(struct {
		Reason string `json:"reason"`
		Detail string `json:"detail,omitempty"`
	}{opts.CleanupReason, opts.CleanupDetail})
	if err != nil {
		return nil, err
	}
	return manager.PostRunnerInstance(ctx, agent, "cleanup_hook", http.Header{"X-Polling-Secret": {agent.PollingSecret}}, body)
}
