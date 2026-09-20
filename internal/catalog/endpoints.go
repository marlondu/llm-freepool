package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrEndpointsUnsupported means the relay has no per-model endpoint statistics,
// so the caller must fall back to a paid probe (FR-3.1 L1 is best-effort).
var ErrEndpointsUnsupported = errors.New("catalog: endpoint statistics unsupported")

// EndpointStats is one serving endpoint of a model, as reported by the relay.
type EndpointStats struct {
	Name         string   `json:"name"`
	Status       int      `json:"status"`
	UptimeLast30 *float64 `json:"uptime_last_30m"`
}

// Endpoints is the per-model endpoint report.
type Endpoints struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Endpoints []EndpointStats `json:"endpoints"`
}

// ListEndpoints fetches serving-endpoint statistics for one model.
//
// This is the cheapest possible liveness signal: unlike a chat completion it
// spends no request quota (FR-3.1 L1, FR-3.2).
func (c *Client) ListEndpoints(ctx context.Context, modelID string) (Endpoints, error) {
	// The model id already contains a slash and may carry a variant suffix, so
	// it is appended as a path, not escaped as a single segment.
	endpoint := c.BaseURL + "/models/" + strings.TrimPrefix(modelID, "/") + "/endpoints"
	if _, err := url.Parse(endpoint); err != nil {
		return Endpoints{}, fmt.Errorf("list endpoints: bad model id %q: %w", modelID, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Endpoints{}, err
	}
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if c.Referer != "" {
		req.Header.Set("HTTP-Referer", c.Referer)
	}
	if c.Title != "" {
		req.Header.Set("X-Title", c.Title)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Endpoints{}, fmt.Errorf("list endpoints: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return Endpoints{}, ErrEndpointsUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return Endpoints{}, fmt.Errorf("list endpoints: status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// The envelope nests the report under "data"; accept a flat object too so a
	// minor upstream shape change degrades to "inconclusive" instead of failing.
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Endpoints{}, fmt.Errorf("list endpoints: read: %w", err)
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Endpoints{}, fmt.Errorf("list endpoints: decode: %w", err)
	}
	payload := raw
	if len(envelope.Data) > 0 {
		payload = envelope.Data
	}

	var out Endpoints
	if err := json.Unmarshal(payload, &out); err != nil {
		return Endpoints{}, fmt.Errorf("list endpoints: decode payload: %w", err)
	}
	if out.Endpoints == nil {
		return Endpoints{}, ErrEndpointsUnsupported
	}
	return out, nil
}

// Healthy reports whether the report contains evidence of recent serving, and
// the evidence string for the probe record.
//
// A model with endpoints that report no traffic yet is inconclusive rather
// than unhealthy: brand-new free models legitimately have no uptime history.
func (e Endpoints) Healthy() (healthy bool, evidence string) {
	if len(e.Endpoints) == 0 {
		return false, "no serving endpoints listed"
	}
	var best float64
	for _, ep := range e.Endpoints {
		if ep.UptimeLast30 != nil && *ep.UptimeLast30 > best {
			best = *ep.UptimeLast30
		}
	}
	if best > 0 {
		return true, fmt.Sprintf("%d endpoint(s), best 30m uptime %.3f", len(e.Endpoints), best)
	}
	return false, fmt.Sprintf("%d endpoint(s), no uptime recorded yet", len(e.Endpoints))
}
