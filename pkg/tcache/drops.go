package tcache

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

// DropsEnv names the file where each Docker cache save that was given up is noted, one reason per
// line. The agent sets it for the cache server, and the job's last hook prints the reasons in the
// job log.
const DropsEnv = "WARPBUILD_TRANSPARENT_CACHE_DROPS"

// Reasons for the job log.
const (
	dropRestarted   = "the cache server restarted during the save"
	dropNoAnswer    = "the cache service did not answer"
	dropRefused     = "storage refused it"
	dropTooLarge    = "it is over the 10 GB limit"
	dropIncomplete  = "its upload was not complete"
	dropNoStorage   = "this runner's cache storage is not supported"
	dropUnsupported = "it was sent in a form that is not supported"
	dropEarlier     = "an earlier Docker cache save in this job was given up"
	dropDenied      = "this job may read the cache and not save to it"
)

// drops notes the Docker cache saves that were given up. BuildKit fails the whole build when a
// cache save fails, so such a save is answered as done and is noted here instead.
type drops struct {
	path string
	mu   sync.Mutex
	// any is set once a save was given up in this job. From then on the job's cache index is not
	// saved either, so the next build does not look for a layer that is not there.
	any atomic.Bool
}

func newDrops(path string) *drops {
	d := &drops{path: path}
	// A server started again in the middle of a job learns from the file that a save was given up.
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		d.any.Store(true)
	}
	return d
}

// note records one save that was given up. reason is for the job log, err for the agent's log.
func (d *drops) note(key, reason string, err error) {
	d.any.Store(true)
	log.Logger().Errorf("transparent cache: Docker cache save %q not saved, the build goes on: %s: %v", key, reason, err)
	if d.path == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ferr := os.OpenFile(d.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if ferr != nil {
		log.Logger().Errorf("transparent cache: could not note the save that was given up: %v", ferr)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, reason)
}
