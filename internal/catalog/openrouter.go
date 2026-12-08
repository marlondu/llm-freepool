package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultBaseURL is the OpenRouter API root (note: includes /api/v1).
const DefaultBaseURL = "https://openrouter.ai/api/v1"

// Client fetches a relay's model catalog.
type Client struct {
	BaseURL string
	APIKey  string // optional for OpenRouter's public catalog
	HTTP    *http.Client

	// Optional OpenRouter attribution headers.
	Referer string
	Title   string
}

// NewClient returns a Client with sane defaults.
func NewClient(baseURL, apiKey string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		HTTP: &http.Client{
			// Catalog fetches are small and must never hang the scheduler.
			Timeout: 30 * time.Second,
		},
	}
}

// ListModels fetches every catalog entry (FR-2.1).
func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("list models: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("list models: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("list models: decode: %w", err)
	}
	return out.Data, nil
}

// KeyInfo is the relay's view of the configured key (OpenRouter GET /key).
// Reading it costs no inference quota, so it is the cheapest way to check a
// source and to budget probing (FR-1.4, FR-3.2).
type KeyInfo struct {
	Label          string  `json:"label"`
	Usage          float64 `json:"usage"`
	Limit          float64 `json:"limit"`
	LimitRemaining float64 `json:"limit_remaining"`
	IsFreeTier     bool    `json:"is_free_tier"`
	// UsageDaily is the credits spent today (paid inference only).
	UsageDaily float64 `json:"usage_daily"`
	// FreeDaily is the account-level `:free` request counter for the current UTC
	// day. It is the authoritative cap probing must respect: our own per-source
	// counter cannot see serving traffic, and the account cap is shared.
	FreeDaily struct {
		Used      int `json:"used"`
		Limit     int `json:"limit"`
		Remaining int `json:"remaining"`
	} `json:"free_model_daily_requests"`
	RateLimit struct {
		Requests int    `json:"requests"`
		Interval string `json:"interval"`
	} `json:"rate_limit"`
}

// GetKey returns quota information for the configured API key.
func (c *Client) GetKey(ctx context.Context) (KeyInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/key", nil)
	if err != nil {
		return KeyInfo{}, err
	}
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return KeyInfo{}, fmt.Errorf("get key: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return KeyInfo{}, fmt.Errorf("get key: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out struct {
		Data KeyInfo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return KeyInfo{}, fmt.Errorf("get key: decode: %w", err)
	}
	return out.Data, nil
}

// DiscoverFree returns every model classified as free, with evidence (FR-2.2).
func (c *Client) DiscoverFree(ctx context.Context, policy FreePolicy) ([]Model, map[string]Rule, error) {
	models, err := c.ListModels(ctx)
	if err != nil {
		return nil, nil, err
	}
	free, evidence := FilterFree(models, policy)
	return free, evidence, nil
}

// FilterFree classifies a model list and returns the free ones with the rule
// that matched each (FR-2.2/FR-2.3).
//
// It is the single classification path: every catalog adapter funnels through
// here, so a new source type cannot accidentally acquire different free rules.
func FilterFree(models []Model, policy FreePolicy) ([]Model, map[string]Rule) {
	free := make([]Model, 0, len(models))
	evidence := make(map[string]Rule)
	for _, m := range models {
		if ok, rule := Classify(m, policy); ok {
			free = append(free, m)
			evidence[m.ID] = rule
		}
	}
	return free, evidence
}
