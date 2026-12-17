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

// A reason, with its detail if there is one, goes to the backend as a JSON body. Without a reason, the cleanup call has
// no body and no Content-Type, so that every backend version accepts it. Both calls show the backend the same client.
func TestCleanupCallbackReason(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reason      string
		detail      string
		contentType string
		body        string
	}{
		{name: "no reason"},
		{name: "the job is not available", reason: "job_not_available", contentType: "application/json", body: `{"reason":"job_not_available"}`},
		{
			name:        "Buildkite refuses the agent token",
			reason:      "agent_token_refused",
			detail:      "The token does not allow registration to this queue",
			contentType: "application/json",
			body:        `{"reason":"agent_token_refused","detail":"The token does not allow registration to this queue"}`,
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
				CleanupReason: tc.reason,
				CleanupDetail: tc.detail,
			}))
			require.Len(t, calls, 1)
			want := cleanupCall{http.MethodPost, "/api/v1/runners_instance/wr_1/cleanup_hook", "poll", "application/json", "OpenAPI-Generator/1.0.0/go warpbuild-agentd/dev", tc.contentType, tc.body}
			assert.Equal(t, want, <-calls)
		})
	}
}
