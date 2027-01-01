package hooks

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/warpbuilds/warpbuild-agent/pkg/manager"
)

type cleanupCall struct {
	method, path, secret, accept, userAgent, contentType, body string
}

// A cleanup call without a reason or an exit time keeps the original empty body and no Content-Type.
func TestCleanupCallbackReason(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reason      string
		detail      string
		exitedAt    time.Time
		start       *manager.BuildkiteJobStart
		contentType string
		body        string
	}{
		{name: "no reason or exit time"},
		{
			name:        "a normal Buildkite agent exit sends the original exit time without a reason",
			exitedAt:    time.Date(2026, 12, 16, 9, 15, 2, 123000000, time.UTC),
			contentType: "application/json",
			body:        `{"buildkite_agent_exited_at":"2026-12-16T09:15:02.123Z"}`,
		},
		{
			name:        "the same cleanup carries the acquisition and attempt zero",
			exitedAt:    time.Date(2026, 12, 16, 9, 15, 2, 123000000, time.UTC),
			start:       &manager.BuildkiteJobStart{JobID: "id", StartedAt: time.Date(2026, 12, 16, 9, 15, 1, 123456789, time.UTC)},
			contentType: "application/json",
			body:        `{"buildkite_agent_exited_at":"2026-12-16T09:15:02.123Z","buildkite_job_started_at":"2026-12-16T09:15:01.123456789Z","buildkite_job_id":"id","buildkite_launch_attempt":0}`,
		},
		{name: "the job is not available", reason: "job_not_available", contentType: "application/json", body: `{"reason":"job_not_available"}`},
		{
			name:        "buildkite-agent fails",
			reason:      "agent_failed",
			detail:      "The token does not allow registration to this queue",
			contentType: "application/json",
			body:        `{"reason":"agent_failed","detail":"The token does not allow registration to this queue"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := make(chan cleanupCall, 10)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				calls <- cleanupCall{r.Method, r.URL.Path, r.Header.Get("X-POLLING-SECRET"), r.Header.Get("Accept"), r.UserAgent(), r.Header.Get("Content-Type"), string(body)}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{}`))
			}))
			t.Cleanup(backend.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			require.NoError(t, (&CleanupCallbackHook{}).PostEndHook(ctx, &manager.PostEndHookOptions{
				StartRunnerOptions: &manager.StartRunnerOptions{AgentOptions: &manager.AgentOptions{
					ID: "wr_1", HostURL: backend.URL + "/api/v1", PollingSecret: "poll",
				}},
				CleanupReason:          tc.reason,
				CleanupDetail:          tc.detail,
				BuildkiteAgentExitedAt: tc.exitedAt,
				BuildkiteJobStart:      tc.start,
			}))
			require.Len(t, calls, 1)
			want := cleanupCall{http.MethodPost, "/api/v1/runners_instance/wr_1/cleanup_hook", "poll", "application/json", "OpenAPI-Generator/1.0.0/go", tc.contentType, tc.body}
			assert.Equal(t, want, <-calls)
		})
	}
}
