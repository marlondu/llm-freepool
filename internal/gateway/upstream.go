package gateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Upstream is the outbound side: pool models live on relays reached over HTTPS
// with their own credentials (FR-1.2).
type Upstream struct {
	BaseURL string // e.g. https://openrouter.ai/api/v1
	APIKey  string

	// Headers are extra attribution headers (HTTP-Referer / X-Title).
	Headers http.Header

	// Client must allow long streaming reads: no overall Timeout, only
	// per-phase bounds. A whole-request timeout would truncate SSE streams.
	Client *http.Client
}

// NewUpstream builds an Upstream with streaming-friendly defaults.
func NewUpstream(baseURL, apiKey string) *Upstream {
	if baseURL == "" {
		baseURL = "https://openrouter.ai/api/v1"
	}
	return &Upstream{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Client: &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          128,
				MaxIdleConnsPerHost:   32,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 60 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
		},
	}
}

// forwardedHeaders are client headers worth passing upstream. Credentials are
// deliberately excluded: the relay gets the gateway's own key (FR-10.3).
var forwardedHeaders = []string{
	"Accept",
	"Anthropic-Version",
	"Anthropic-Beta",
	"User-Agent",
}

// Do sends body to the relay's chat-completions path and returns the live
// response. The caller owns resp.Body.
func (u *Upstream) Do(ctx context.Context, path string, body []byte, clientHeaders http.Header) (*http.Response, error) {
	url := u.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if u.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+u.APIKey)
	}
	for k, vs := range u.Headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	for _, name := range forwardedHeaders {
		if v := clientHeaders.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}

	resp, err := u.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream request: %w", err)
	}
	return resp, nil
}

// readBounded drains at most n bytes for error reporting.
func readBounded(r io.Reader, n int64) string {
	b, err := io.ReadAll(io.LimitReader(r, n))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
