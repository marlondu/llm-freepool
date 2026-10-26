// Package upstream owns outbound calls to relays: per-source credentials,
// key rotation on rate limits, and an optional self-imposed request rate limit
// (FR-1.2, FR-1.3, FR-1.6).
package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-api-gateway/internal/ratelimit"
)

// NewHTTPClient returns a client suitable for both catalog calls and long-lived
// SSE streams: no overall Timeout (that would truncate a stream), only
// per-phase bounds (D8).
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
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
	}
}

// Key is one credential for a source. Secrets are held here in memory only.
type Key struct {
	ID     string
	Secret string

	mu            sync.Mutex
	cooldownUntil time.Time
	lastError     string
	uses          int
}

// NewKey returns a key with a generated id when none is given.
func NewKey(id, secret string) *Key {
	if id == "" {
		id = "key-" + strconv.Itoa(int(time.Now().UnixNano()%1_000_000))
	}
	return &Key{ID: id, Secret: secret}
}

// available reports whether the key may be used now.
func (k *Key) available(now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return !now.Before(k.cooldownUntil)
}

// cooldown parks the key and records why.
func (k *Key) cooldown(until time.Time, reason string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if until.After(k.cooldownUntil) {
		k.cooldownUntil = until
	}
	k.lastError = reason
}

func (k *Key) noteUse() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.uses++
}

// cooldownExpiry reports when the key becomes available again.
func (k *Key) cooldownExpiry() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.cooldownUntil
}

// State is a key's runtime status, used by the admin surface later (FR-8.2).
type KeyState struct {
	ID            string    `json:"id"`
	Masked        string    `json:"masked"`
	Uses          int       `json:"uses"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
}

// State returns a redacted view of the key.
func (k *Key) State() KeyState {
	k.mu.Lock()
	defer k.mu.Unlock()
	return KeyState{
		ID:            k.ID,
		Masked:        Mask(k.Secret),
		Uses:          k.uses,
		CooldownUntil: k.cooldownUntil,
		LastError:     k.lastError,
	}
}

// Mask renders a secret for display: never the full value (FR-10.3).
func Mask(secret string) string {
	if secret == "" {
		return ""
	}
	if len(secret) <= 8 {
		return "…"
	}
	return secret[:8] + "…" + secret[len(secret)-4:]
}

// Wire protocols a source may speak.
const (
	ProtocolOpenAI    = "openai"    // /chat/completions
	ProtocolAnthropic = "anthropic" // /messages
)

// Source is one relay endpoint plus its credentials.
type Source struct {
	ID      string
	Name    string
	BaseURL string
	// Type is the configured relay type (FR-1.2), e.g. "openrouter" or
	// "modelscope". It is carried here because catalog capabilities differ per
	// type: the probe needs it to know whether a free L1 endpoint report exists
	// (FR-3.1), and the wiring layer needs it to pick a catalog adapter (FR-2.1).
	Type     string
	Headers  http.Header
	Disabled bool

	// Protocols lists the wire formats the relay accepts, which decides whether
	// a client request can be passed through or must be translated (FR-6.4).
	Protocols []string

	// CountTokens declares support for /messages/count_tokens, which is not
	// implied by Anthropic Messages protocol support.
	CountTokens bool

	// RPM caps gateway-side request rate for this source. 0 disables it.
	RPM int

	keys    []*Key
	rotate  int
	limiter *ratelimit.Bucket
}

// NewSource builds a source. baseURL should include the API version segment
// (e.g. https://openrouter.ai/api/v1). An empty protocols list means OpenAI
// chat completions, the only format every relay is assumed to serve.
func NewSource(id, name, baseURL string, keys []*Key, rpm int) *Source {
	s := &Source{
		ID:        id,
		Name:      name,
		BaseURL:   strings.TrimRight(baseURL, "/"),
		Protocols: []string{ProtocolOpenAI},
		RPM:       rpm,
	}
	s.keys = keys
	s.limiter = ratelimit.New(rpm)
	return s
}

// SetProtocols declares which wire formats the relay accepts.
func (s *Source) SetProtocols(protocols []string) {
	if len(protocols) == 0 {
		protocols = []string{ProtocolOpenAI}
	}
	s.Protocols = protocols
}

// SupportsAny reports whether the source speaks any of the given protocols.
func (s *Source) SupportsAny(want ...string) bool {
	for _, have := range s.Protocols {
		for _, w := range want {
			if have == w {
				return true
			}
		}
	}
	return false
}

// Supports reports whether the source speaks one protocol.
func (s *Source) Supports(protocol string) bool { return s.SupportsAny(protocol) }

// Keys returns the configured keys.
func (s *Source) Keys() []*Key { return s.keys }

// KeyStates returns redacted state for every key.
func (s *Source) KeyStates() []KeyState {
	out := make([]KeyState, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, k.State())
	}
	return out
}

// PrimaryKey returns a usable secret, preferring the first key not cooling
// down. It is used for catalog calls, which do not benefit from rotation.
func (s *Source) PrimaryKey() string {
	if len(s.keys) == 0 {
		return ""
	}
	now := time.Now()
	for _, k := range s.keys {
		if k.available(now) {
			return k.Secret
		}
	}
	return s.keys[0].Secret
}

// pickKey returns the next available key, rotating for fairness. When every key
// is cooling down it returns the one that recovers soonest, with fallback=true:
// refusing locally would turn a source's rate limit into a gateway error, and
// with a single key there is nothing better to try.
func (s *Source) pickKey(now time.Time) (key *Key, fallback bool) {
	if len(s.keys) == 0 {
		return nil, false
	}
	for i := 0; i < len(s.keys); i++ {
		k := s.keys[(s.rotate+i)%len(s.keys)]
		if k.available(now) {
			s.rotate = (s.rotate + i + 1) % len(s.keys)
			return k, false
		}
	}

	soonest := s.keys[0]
	for _, k := range s.keys[1:] {
		if k.cooldownExpiry().Before(soonest.cooldownExpiry()) {
			soonest = k
		}
	}
	return soonest, true
}

// cooldownForKeys is how long a key is parked after an auth/quota rejection.
const authCooldown = time.Hour

// Do performs path (e.g. "/chat/completions") against the source.
//
// On 429/402/401/403 it parks the key that got rejected and retries with the
// next one, so a single exhausted account does not take the source down
// (FR-1.3). The returned response body is the caller's to close.
func (s *Source) Do(ctx context.Context, path string, body []byte, clientHeaders http.Header) (*http.Response, error) {
	if s.Disabled {
		return nil, fmt.Errorf("source %s is disabled", s.ID)
	}

	if err := s.limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("source %s rate limit: %w", s.ID, err)
	}

	attempts := len(s.keys)
	if attempts == 0 {
		attempts = 1 // keyless source (local mock, or a public endpoint)
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		var key *Key
		if len(s.keys) > 0 {
			var fallback bool
			key, fallback = s.pickKey(time.Now())
			if fallback {
				logger().Debug("all keys are cooling down; using the soonest to recover", "source", s.ID)
			}
		}

		resp, err := s.doOnce(ctx, path, body, clientHeaders, key)
		if err != nil {
			// Transport-level failure: nothing to rotate for, and the caller
			// must be able to tell this apart from an upstream rejection
			// (FR-5.9).
			return nil, err
		}

		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			if key != nil {
				key.cooldown(time.Now().Add(retryAfter(resp, 60*time.Second)), "429 rate limited")
			}
			if attempt == attempts-1 {
				return resp, nil // let the caller see the 429
			}
			lastErr = fmt.Errorf("429 from %s key %s", s.ID, keyID(key))
			drain(resp)
			continue

		case http.StatusPaymentRequired:
			if key != nil {
				key.cooldown(time.Now().Add(authCooldown), "402 quota exhausted")
			}
			if attempt == attempts-1 {
				return resp, nil
			}
			lastErr = fmt.Errorf("402 (quota exhausted) from %s key %s", s.ID, keyID(key))
			drain(resp)
			continue

		case http.StatusUnauthorized, http.StatusForbidden:
			if key != nil {
				key.cooldown(time.Now().Add(authCooldown), fmt.Sprintf("%d rejected key", resp.StatusCode))
			}
			if attempt == attempts-1 {
				return resp, nil
			}
			lastErr = fmt.Errorf("%d (auth) from %s key %s", resp.StatusCode, s.ID, keyID(key))
			drain(resp)
			continue
		}

		if key != nil {
			key.noteUse()
		}
		return resp, nil
	}

	return nil, fmt.Errorf("source %s: exhausted %d keys: %v", s.ID, attempts, lastErr)
}

func (s *Source) doOnce(ctx context.Context, path string, body []byte, clientHeaders http.Header, key *Key) (*http.Response, error) {
	url := s.BaseURL + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != nil && key.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+key.Secret)
	}
	for name, values := range s.Headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	for _, name := range forwardedHeaders {
		if v := clientHeaders.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}

	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *Source) client() *http.Client { return defaultClient }

// defaultClient is shared: transports are pooled per host, and all sources use
// the same streaming-friendly settings.
var defaultClient = NewHTTPClient()

// SetHTTPClient overrides the client (tests inject one).
func SetHTTPClient(c *http.Client) {
	if c != nil {
		defaultClient = c
	}
}

func keyID(k *Key) string {
	if k == nil {
		return "-"
	}
	return k.ID
}

// logger returns the package logger used for low-signal operational notes.
func logger() *slog.Logger {
	if pkgLogger != nil {
		return pkgLogger
	}
	return slog.Default()
}

var pkgLogger *slog.Logger

// SetLogger sets the package logger (optional).
func SetLogger(l *slog.Logger) { pkgLogger = l }

// forwardedHeaders are client headers worth passing to the relay. Credentials
// are never forwarded: the relay gets the gateway's own key (FR-10.3).
var forwardedHeaders = []string{
	"Accept",
	"Anthropic-Version",
	"Anthropic-Beta",
	"User-Agent",
}

func drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// retryAfter reads the Retry-After header, accepting either delay-seconds or an
// HTTP date (RFC 9110 §10.2.3), falling back to def.
func retryAfter(resp *http.Response, def time.Duration) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return def
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		if secs == 0 {
			return def
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
		return def
	}
	return def
}

// Registry holds every configured source.
type Registry struct {
	mu      sync.RWMutex
	sources map[string]*Source
	order   []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{sources: make(map[string]*Source)}
}

// Add registers (or replaces) a source.
func (r *Registry) Add(s *Source) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sources[s.ID]; !exists {
		r.order = append(r.order, s.ID)
	}
	r.sources[s.ID] = s
}

// Get returns a source by id.
func (r *Registry) Get(id string) (*Source, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sources[id]
	return s, ok
}

// All returns sources in configuration order.
func (r *Registry) All() []*Source {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Source, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.sources[id])
	}
	return out
}

// Len returns the number of sources.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.sources)
}

// Do calls a source by id.
func (r *Registry) Do(ctx context.Context, sourceID, path string, body []byte, headers http.Header) (*http.Response, error) {
	s, ok := r.Get(sourceID)
	if !ok {
		return nil, fmt.Errorf("unknown source %q", sourceID)
	}
	return s.Do(ctx, path, body, headers)
}

// ErrNoSource is returned when a source id is unknown.
var ErrNoSource = errors.New("upstream: unknown source")
