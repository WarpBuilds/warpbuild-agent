package manager

import (
	"os"
	"testing"

	"github.com/warpbuilds/warpbuild-agent/pkg/log"
)

func TestMain(m *testing.M) {
	log.Init(&log.InitOptions{})
	os.Exit(m.Run())
}

// Transparent cache is on only for a job whose variables say so. The backend sets the variable
// when the job is given to the VM, so a VM from the warm pool gets it too.
func TestTransparentCacheForJob(t *testing.T) {
	on := transparentCacheForJob(map[string]string{
		TransparentCacheVariable: `{"github_results_url":"https://results.example/","download_limit_mb_per_sec":150}`,
	}, "/settings.json")
	if on == nil || on.GitHubResultsURL != "https://results.example/" || on.Port != 49161 || on.SettingsFile != "/settings.json" {
		t.Fatalf("on: got %+v", on)
	}

	for name, variables := range map[string]map[string]string{
		"no variable":         {"WARPBUILD_HOST_URL": "https://api.example"},
		"an empty variable":   {TransparentCacheVariable: ""},
		"a value that is cut": {TransparentCacheVariable: `{"github_results_url":"https://res`},
	} {
		if got := transparentCacheForJob(variables, "/settings.json"); got != nil {
			t.Errorf("%s: got %+v, want off", name, got)
		}
	}
}
