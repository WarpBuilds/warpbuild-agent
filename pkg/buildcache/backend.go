package buildcache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Backend struct {
	HostURL  string
	RunnerID string
	Token    string
}

func (b Backend) validate() error {
	if b.HostURL == "" || b.RunnerID == "" || b.Token == "" {
		return errors.New("the agent settings lack the host URL, runner id or runner token")
	}

	return nil
}

type attachResponse struct {
	Status   string `json:"status"`
	VolumeID string `json:"volume_id"`
	Region   string `json:"region"`
}

var httpClient = &http.Client{Timeout: 15 * time.Second}

func (b Backend) post(ctx context.Context, path string, body any) (int, []byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	u := strings.TrimSuffix(b.HostURL, "/") + "/runners_instance/" + url.PathEscape(b.RunnerID) + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "warpbuild-agent")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	return resp.StatusCode, respBody, err
}

// The attach is idempotent per run, so retrying it is safe.
func (b Backend) attach(ctx context.Context) (attachResponse, error) {
	var out attachResponse
	var last error
	backoff := 250 * time.Millisecond
	for {
		code, body, err := b.post(ctx, "/build_cache/attach", struct{}{})
		switch {
		case err != nil:
			if ctx.Err() == nil {
				last = err
			}
		case code == http.StatusOK:
			if err := json.Unmarshal(body, &out); err != nil {
				return out, fmt.Errorf("read the attach answer: %w", err)
			}
			return out, nil
		case code >= 400 && code < 500 && code != http.StatusTooManyRequests:
			return out, fmt.Errorf("backend-core refused the attach (%d): %s", code, reason(body))
		default:
			last = fmt.Errorf("backend-core answered the attach with %d: %s", code, reason(body))
		}
		select {
		case <-ctx.Done():
			if last == nil {
				return out, fmt.Errorf("attach: %w", ctx.Err())
			}
			return out, fmt.Errorf("attach: %w (last: %w)", ctx.Err(), last)
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

func reason(body []byte) string {
	var r struct {
		Reason      string `json:"reason"`
		Message     string `json:"message"`
		Description string `json:"description"`
	}
	if json.Unmarshal(body, &r) == nil {
		for _, s := range []string{r.Reason, r.Description, r.Message} {
			if s != "" {
				return s
			}
		}
	}
	if s := strings.TrimSpace(string(body)); len(s) <= 200 {
		return s
	}

	return strings.TrimSpace(string(body[:200])) + "…"
}

func (b Backend) sendStats(ctx context.Context, s Stats) error {
	code, body, err := b.post(ctx, "/build_cache/stats", s)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return fmt.Errorf("backend-core answered the stats with %d: %s", code, reason(body))
	}

	return nil
}
