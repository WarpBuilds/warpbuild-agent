package hooks

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
	"github.com/warpbuilds/warpbuild-agent/pkg/tcache"
)

// TransparentCacheWaitHook waits, at the end of the job and before the VM is torn down, for the
// cache saves that were answered before they were in storage.
type TransparentCacheWaitHook struct{}

var _ manager.IPostEndHook = &TransparentCacheWaitHook{}

func init() {
	manager.RegisterHook[manager.IPostEndHook](&TransparentCacheWaitHook{})
}

// HookID implements manager.IPostEndHook.
func (*TransparentCacheWaitHook) HookID() string {
	return manager.TRANSPARENT_CACHE_WAIT
}

// The cache server waits at most a minute; this leaves it time to answer.
const transparentCacheWaitTimeout = 70 * time.Second

// PostEndHook implements manager.IPostEndHook. It never returns an error: a save that is not in
// storage by now is only a cache entry that is not saved.
func (*TransparentCacheWaitHook) PostEndHook(ctx context.Context, opts *manager.PostEndHookOptions) error {
	if opts == nil || opts.StartRunnerOptions == nil || opts.StartRunnerOptions.AgentOptions == nil || opts.StartRunnerOptions.AgentOptions.TransparentCache == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, transparentCacheWaitTimeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", opts.StartRunnerOptions.AgentOptions.TransparentCache.Port, tcache.WaitSavesPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil
	}
	started := time.Now()
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		log.Logger().Infof("transparent cache: did not wait for saves, the cache server did not answer: %v", err)
		return nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	log.Logger().Infof("transparent cache: waited %s for saves at the end of the job: %s %s", time.Since(started).Round(time.Millisecond), resp.Status, strings.TrimSpace(string(body)))
	return nil
}
