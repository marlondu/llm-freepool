package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/metrics"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/routes"
	"llm-api-gateway/internal/translate"
	"llm-api-gateway/internal/upstream"
)

// Server is the client-facing HTTP surface.
type Server struct {
	// Router selects and orders candidates (FR-5.1).
	Router *router.Router

	// sources performs the outbound calls, including key rotation (FR-1.3).
	// It is swappable so the admin API can apply configuration changes while
	// requests are in flight.
	sources atomic.Pointer[upstream.Registry]

	// Pool receives request outcomes and breaker state (FR-4.2, FR-5.4).
	Pool *pool.Pool

	// Keys charges client keys and enforces their limits (FR-10.1).
	Keys *auth.Store

	// Metrics and RouteLog are optional observability sinks (FR-11).
	Metrics  *metrics.Registry
	RouteLog *routes.Log

	Log          *slog.Logger
	MaxAttempts  int
	MaxBodyBytes int64

	// Version identifies the running build, reported by /readyz. It is set by
	// the wiring layer from the link-time stamp instead of being a constant
	// here: a hardcoded copy drifts, and a /readyz that answers "0.4.0-m4" on a
	// 4a1a20f build is worse than no version at all, because it looks
	// authoritative during an incident.
	Version string

	// Now is injectable for tests.
	Now func() time.Time
}

// Routes builds the HTTP handler for the compatible APIs (FR-6.1, FR-6.2,
// FR-6.11).
func (s *Server) Routes() http.Handler {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.MaxAttempts <= 0 {
		s.MaxAttempts = 2
	}
	if s.MaxBodyBytes <= 0 {
		s.MaxBodyBytes = 8 << 20
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("POST /v1/responses", s.handleResponses)
	mux.HandleFunc("POST /v1/messages", s.handleMessages)
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleCountTokens)
	mux.HandleFunc("GET /v1/models", s.ModelsHandler)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	return s.withRequestID(s.withLogging(mux))
}

// SetSources installs (or replaces) the upstream registry.
func (s *Server) SetSources(reg *upstream.Registry) { s.sources.Store(reg) }

// sourceRegistry returns the active registry, if any.
func (s *Server) sourceRegistry() *upstream.Registry { return s.sources.Load() }

// Sources returns the active upstream registry (nil before it is installed).
func (s *Server) Sources() *upstream.Registry { return s.sourceRegistry() }

func (s *Server) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	counts := s.Pool.CountByState()
	ready := counts[pool.StateAvailable]+counts[pool.StateDegraded] > 0
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ready":   ready,
		"pool":    counts,
		"models":  s.Pool.Len(),
		"sources": s.Pool.SourceHealths(),
		"version": s.Version,
	})
}

// handleChatCompletions serves the OpenAI-compatible entry point.
//
// When the chosen relay speaks OpenAI chat completions the request body is
// forwarded untouched apart from the model name (FR-6.4); when it only speaks
// the Messages API the request and response are translated.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "failed to read request body: "+err.Error())
		return
	}

	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "missing_messages", "field 'messages' is required")
		return
	}
	if unknown := unknownRequestFields(body, 5); len(unknown) > 0 {
		s.Log.Debug("forwarding unrecognised request fields", "protocol", "openai", "fields", unknown)
	}

	requirements := req.requirements()
	cands, err := s.Router.Candidates(requirements, req.Model)
	if err != nil {
		// A concrete model that cannot be served is answered here rather than
		// substituted (FR-5.10). Before this, every one of these cases returned 200
		// with some other model and no signal to the client.
		if u, ok := asUnavailable(err); ok {
			s.Log.Warn("requested model unavailable",
				"protocol", "openai", "model", u.Model, "kind", int(u.Kind), "reason", u.Error())
			s.recordRefused(r, "openai", req.Model, req.Stream, s.clock(), u)
			writeModelUnavailable(w, u)
			return
		}
		s.Log.Error("routing failed", "protocol", "openai", "error", err)
		writeError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	cands, ok := filterByKey(cands, r)
	if len(cands) == 0 {
		if !ok && s.keyScopeExcluded(r, requirements, req.Model) {
			writeKeyScopeError(w, r)
			return
		}
		s.logNoCandidate("openai", req.Model, requirements)
		writeError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	s.logRoute("openai", req.Model, cands)

	// A translated path needs the request as a typed structure; build it once.
	var anthropicPayload []byte
	prepare := func(cand pool.Entry) (string, []byte, error) {
		openaiProto, anthropicProto := s.sourceProtocols(cand)
		switch {
		case openaiProto:
			payload, err := rewriteModel(body, cand.ModelID)
			return "/chat/completions", payload, err
		case anthropicProto:
			if anthropicPayload == nil {
				var openaiReq translate.OpenAIRequest
				if err := json.Unmarshal(body, &openaiReq); err != nil {
					return "", nil, fmt.Errorf("translate request: %w", err)
				}
				openaiReq.Model = cand.ModelID
				converted, dropped := translate.RequestToAnthropic(openaiReq)
				if msg := translate.DescribeDropped(dropped); msg != "" {
					s.Log.Debug(msg, "protocol", "openai->anthropic", "model", cand.ModelID)
				}
				payload, err := json.Marshal(converted)
				if err != nil {
					return "", nil, fmt.Errorf("translate request: %w", err)
				}
				anthropicPayload = payload
			}
			return "/messages", anthropicPayload, nil
		default:
			return "", nil, fmt.Errorf("source %s speaks neither openai nor anthropic", cand.Source.ID)
		}
	}

	write := func(out io.Writer, resp *http.Response, cand pool.Entry) (int64, error) {
		upstreamOpenAI, _ := s.sourceProtocols(cand)
		if upstreamOpenAI {
			// Same protocol as the client asked for: pass it through.
			if isEventStream(resp) {
				return copyFlush(out, resp.Body)
			}
			return copyFlush(out, resp.Body)
		}
		// The relay answered in Anthropic format and the client wants OpenAI.
		switch {
		case req.Stream && isEventStream(resp):
			return s.anthropicStreamToOpenAI(out, resp.Body)
		case req.Stream:
			// The relay ignored stream=true; synthesise a stream from the body.
			return s.anthropicJSONToOpenAIStream(out, resp.Body)
		case isEventStream(resp):
			return s.anthropicStreamToOpenAIJSON(out, resp.Body)
		default:
			return s.anthropicJSONToOpenAI(out, resp.Body)
		}
	}

	s.serveCandidates(w, r, cands, attemptSpec{
		clientProto: "openai",
		requested:   req.Model,
		bodyBytes:   int64(len(body)),
		stream:      req.Stream,
		prepare:     prepare,
		contentType: func(cand pool.Entry) string {
			if req.Stream {
				return "text/event-stream"
			}
			return ""
		},
		write:      write,
		writeError: writeError,
	})
}

// handleMessages serves the Anthropic-compatible entry point (FR-6.2).
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBodyBytes))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_body", "failed to read request body: "+err.Error())
		return
	}

	req, err := anthropic.Parse(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	sourceSnapshot := s.sourceRegistry()
	nativeOnly := req.RequiresNativeThinking()
	if unknown := unknownRequestFields(body, 5); len(unknown) > 0 {
		s.Log.Debug("forwarding unrecognised request fields", "protocol", "anthropic", "fields", unknown)
	}

	requirements := anthropicRequirements(req)
	cands, err := s.Router.Candidates(requirements, req.Model)
	if err != nil {
		if u, ok := asUnavailable(err); ok {
			s.Log.Warn("requested model unavailable",
				"protocol", "anthropic", "model", u.Model, "kind", int(u.Kind), "reason", u.Error())
			s.recordRefused(r, "anthropic", req.Model, req.Stream, s.clock(), u)
			writeAnthropicModelUnavailable(w, u)
			return
		}
		s.Log.Error("routing failed", "protocol", "anthropic", "error", err)
		writeAnthropicError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	cands, ok := filterByKey(cands, r)
	if len(cands) == 0 {
		if !ok && s.keyScopeExcluded(r, requirements, req.Model) {
			writeKeyScopeError(w, r)
			return
		}
		s.logNoCandidate("anthropic", req.Model, requirements)
		writeAnthropicError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	if nativeOnly {
		cands = nativeAnthropicCandidates(sourceSnapshot, cands)
		if len(cands) == 0 {
			writeAnthropicError(w, http.StatusServiceUnavailable, "thinking_unavailable",
				"extended thinking requires an Anthropic-native upstream, but no capable model is available")
			return
		}
	}
	s.logRoute("anthropic", req.Model, cands)

	var openaiPayload []byte
	prepare := func(cand pool.Entry) (string, []byte, error) {
		openaiProto, anthropicProto := sourceProtocolsFrom(sourceSnapshot, cand)
		switch {
		case anthropicProto:
			// Native passthrough: only the model name changes (FR-6.4).
			payload, err := rewriteModel(body, cand.ModelID)
			return "/messages", payload, err
		case openaiProto && !nativeOnly:
			if openaiPayload == nil {
				converted, dropped := translate.RequestToOpenAI(req)
				if msg := translate.DescribeDropped(dropped); msg != "" {
					s.Log.Debug(msg, "protocol", "anthropic->openai", "model", cand.ModelID)
				}
				converted.Model = cand.ModelID
				payload, err := json.Marshal(converted)
				if err != nil {
					return "", nil, fmt.Errorf("translate request: %w", err)
				}
				openaiPayload = payload
			}
			return "/chat/completions", openaiPayload, nil
		default:
			return "", nil, fmt.Errorf("source %s speaks neither anthropic nor openai", cand.Source.ID)
		}
	}

	write := func(out io.Writer, resp *http.Response, cand pool.Entry) (int64, error) {
		_, upstreamAnthropic := sourceProtocolsFrom(sourceSnapshot, cand)
		if upstreamAnthropic {
			// Native Messages passthrough (FR-6.4).
			return copyFlush(out, resp.Body)
		}
		// The relay answered in OpenAI format and the client wants Anthropic.
		switch {
		case req.Stream && isEventStream(resp):
			return s.openAIStreamToAnthropic(out, resp.Body)
		case req.Stream:
			// The relay ignored stream=true; synthesise an event stream.
			return s.openAIJSONToAnthropicStream(out, resp.Body)
		case isEventStream(resp):
			return s.openAIStreamToAnthropicJSON(out, resp.Body)
		default:
			return s.openAIJSONToAnthropic(out, resp.Body)
		}
	}

	s.serveCandidates(w, r, cands, attemptSpec{
		clientProto: "anthropic",
		sources:     sourceSnapshot,
		requested:   req.Model,
		bodyBytes:   int64(len(body)),
		stream:      req.Stream,
		prepare:     prepare,
		contentType: func(cand pool.Entry) string {
			if req.Stream {
				return "text/event-stream"
			}
			return "application/json"
		},
		write:      write,
		writeError: writeAnthropicError,
	})
}

// handleCountTokens proxies exact counting to sources that explicitly support it
// (FR-6.2). A local byte estimate is not a model's token count and is never a
// substitute for this endpoint.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBodyBytes))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_body", "failed to read request body: "+err.Error())
		return
	}
	req, err := anthropic.ParseCountTokens(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	sourceSnapshot := s.sourceRegistry()
	if unknown := unknownRequestFields(body, 5); len(unknown) > 0 {
		s.Log.Debug("forwarding unrecognised request fields", "protocol", "anthropic.count_tokens", "fields", unknown)
	}

	requirements := router.Requirements{
		NeedTools:       req.HasTools(),
		NeedVision:      req.HasVision(),
		RequiredContext: estimateTokens(req.PromptBytes()),
	}
	cands, err := s.Router.Candidates(requirements, req.Model)
	if err != nil {
		if u, ok := asUnavailable(err); ok {
			s.Log.Warn("requested model unavailable",
				"protocol", "anthropic.count_tokens", "model", u.Model, "kind", int(u.Kind), "reason", u.Error())
			s.recordRefused(r, "anthropic", req.Model, false, s.clock(), u)
			writeAnthropicModelUnavailable(w, u)
			return
		}
		s.Log.Error("routing failed", "protocol", "anthropic.count_tokens", "error", err)
		writeAnthropicError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	cands, ok := filterByKey(cands, r)
	if len(cands) == 0 {
		if !ok && s.keyScopeExcluded(r, requirements, req.Model) {
			writeKeyScopeError(w, r)
			return
		}
		s.logNoCandidate("anthropic.count_tokens", req.Model, requirements)
		writeAnthropicError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	cands = countTokensCandidates(sourceSnapshot, cands)
	if len(cands) == 0 {
		writeAnthropicError(w, http.StatusServiceUnavailable, "count_tokens_unavailable",
			"token counting requires an upstream with explicit count_tokens support, but no capable model is available")
		return
	}
	s.logRoute("anthropic.count_tokens", req.Model, cands)

	prepare := func(cand pool.Entry) (string, []byte, error) {
		if !sourceSupportsCountTokens(sourceSnapshot, cand) {
			return "", nil, fmt.Errorf("source %s does not support count_tokens", cand.Source.ID)
		}
		payload, err := rewriteModel(body, cand.ModelID)
		return "/messages/count_tokens", payload, err
	}
	write := func(out io.Writer, resp *http.Response, _ pool.Entry) (int64, error) {
		return copyFlush(out, resp.Body)
	}

	s.serveCandidates(w, r, cands, attemptSpec{
		clientProto: "anthropic",
		sources:     sourceSnapshot,
		requested:   req.Model,
		bodyBytes:   int64(len(body)),
		prepare:     prepare,
		contentType: func(pool.Entry) string { return "application/json" },
		write:       write,
		writeError:  writeAnthropicError,
		noCharge:    true,
	})
}

// --- shared logging helpers ---

func (s *Server) logRoute(protocol, requested string, cands []router.Candidate) {
	s.Log.Info("route selected",
		"protocol", protocol,
		"requested", requested,
		"chosen", cands[0].Entry.ModelID,
		"score", round3(cands[0].Score),
		"candidates", len(cands),
		"order", describeRoute(cands, 3))
	for _, c := range cands[:min(3, len(cands))] {
		s.Log.Debug("candidate detail",
			"model", c.Entry.ModelID, "score", round3(c.Score), "detail", c.Detail)
	}
}

// noModelMessage explains *why* nothing could be routed, so a fresh deployment
// is not left guessing (a pool of unprobed candidates is not an empty pool).
func (s *Server) noModelMessage() string {
	counts := s.Pool.CountByState()
	waiting := counts[pool.StateCandidate] + counts[pool.StateQuarantined]
	switch {
	case s.Pool.Len() == 0:
		return "no available model in pool: discovery has not produced any model yet " +
			"(run 'gateway discover', or the console's Discover action)"
	case waiting > 0:
		return fmt.Sprintf("no available model: %d model(s) are waiting to be probed and %d are usable. "+
			"Run 'gateway probe' (or the console's probe action); a fresh deployment can also start with -probe-on-start",
			waiting, counts[pool.StateAvailable]+counts[pool.StateDegraded])
	default:
		return "no available model in pool matching this request " +
			"(capabilities or context window may exclude every model; see /admin/api/models)"
	}
}

func (s *Server) logNoCandidate(protocol, requested string, requirements router.Requirements) {
	s.Log.Warn("no candidate for request",
		"protocol", protocol,
		"requested", requested,
		"need_tools", requirements.NeedTools,
		"need_vision", requirements.NeedVision,
		"need_json", requirements.NeedJSON,
		"required_context", requirements.RequiredContext,
		"pool", s.Pool.CountByState())
}

// --- helpers used by the translation writers ---

// isEventStream reports whether the upstream answered with SSE.
func isEventStream(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

// isClientGone reports whether an error came from the client disconnecting or
// the request being cancelled.
func isClientGone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && !netErr.Timeout() {
		// A reset while writing to the client is also a disconnect.
		return strings.Contains(err.Error(), "broken pipe") ||
			strings.Contains(err.Error(), "connection reset")
	}
	return strings.Contains(err.Error(), "broken pipe") ||
		strings.Contains(err.Error(), "connection reset")
}

// recordUpstreamFailure feeds an upstream rejection back into the pool.
//
// Transport failures are deliberately not recorded: they are gateway-side and
// must not affect a model's health (FR-5.9).
func (s *Server) recordUpstreamFailure(cand pool.Entry, status int, msg string, latencyMS int64) {
	if s.Pool == nil {
		return
	}
	now := s.clock()
	rec := pool.OutcomeRecord{At: now, LatencyMS: latencyMS, Err: truncate(msg, 200)}

	switch probe.ClassifyStatus(status) {
	case pool.VerdictRateLimited:
		rec.RateLimited = true
		s.Pool.SetState(cand.ID, pool.StateDegraded, "rate limited: "+truncate(msg, 120))
	case pool.VerdictQuotaExhausted:
		// A source-wide limit, so treat it as throttling rather than as a
		// defect of this model.
		rec.RateLimited = true
		s.Pool.SetState(cand.ID, pool.StateDegraded, "source quota exhausted")
	case pool.VerdictUnauthorized:
		s.Pool.SetState(cand.ID, pool.StateQuarantined, "unauthorized: check source api key")
	default:
		if status >= 400 && status < 500 {
			// The request, not the model: excluded from the breaker (FR-5.3).
			rec.ClientError = true
		}
	}
	s.Pool.RecordOutcome(cand.ID, rec)
}

// rewriteModel replaces the "model" field, preserving every other client field
// so provider-specific parameters survive (FR-6.9).
func rewriteModel(body []byte, model string) ([]byte, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("rewrite model: %w", err)
	}
	quoted, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	raw["model"] = quoted
	return json.Marshal(raw)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// readBounded drains at most n bytes of an error body for reporting.
func readBounded(r io.Reader, n int64) string {
	b, err := io.ReadAll(io.LimitReader(r, n))
	if err != nil {
		return ""
	}
	return trimSpace(string(b))
}

func round3(f float64) float64 {
	return float64(int(f*1000+0.5)) / 1000
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- middleware ---

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequest)
		if id == "" {
			id = fmt.Sprintf("req_%d", s.clock().UnixNano())
		}
		w.Header().Set(HeaderRequest, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyRequestID{}, id)))
	})
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.clock()
		if s.Metrics != nil {
			s.Metrics.InFlight(1)
			defer s.Metrics.InFlight(-1)
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.Log.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", s.clock().Sub(start).Milliseconds(),
			"stream", rec.flushed,
			"remote", r.RemoteAddr,
		)
	})
}

// statusRecorder records the status code and whether the body was streamed.
// It deliberately forwards Flush so streaming is not broken by the wrapper.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	flushed bool
	wrote   bool
}

func (r *statusRecorder) WriteHeader(status int) {
	if !r.wrote {
		r.status = status
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	r.flushed = true
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type ctxKeyRequestID struct{}

// requestIDFrom returns the request id attached by the middleware.
func requestIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(ctxKeyRequestID{}).(string); ok {
		return id
	}
	return ""
}

// filterByKey drops candidates the presented key may not use (FR-10.1).
//
// It returns the filtered list and whether anything is left; an empty result
// for a key that had candidates is a permission problem, not a pool problem.
func filterByKey(cands []router.Candidate, r *http.Request) ([]router.Candidate, bool) {
	key, ok := auth.KeyFrom(r.Context())
	if !ok || len(key.ModelAllowlist) == 0 {
		return cands, len(cands) > 0
	}
	allowed := make([]router.Candidate, 0, len(cands))
	for _, c := range cands {
		if key.Allows(c.Entry.ModelID) || key.Allows(c.Entry.Canonical) {
			allowed = append(allowed, c)
		}
	}
	return allowed, len(allowed) > 0
}

func nativeAnthropicCandidates(reg *upstream.Registry, cands []router.Candidate) []router.Candidate {
	native := make([]router.Candidate, 0, len(cands))
	for _, c := range cands {
		if _, ok := sourceProtocolsFrom(reg, c.Entry); ok {
			native = append(native, c)
		}
	}
	return native
}

func countTokensCandidates(reg *upstream.Registry, cands []router.Candidate) []router.Candidate {
	capable := make([]router.Candidate, 0, len(cands))
	for _, c := range cands {
		if sourceSupportsCountTokens(reg, c.Entry) {
			capable = append(capable, c)
		}
	}
	return capable
}

func sourceSupportsCountTokens(reg *upstream.Registry, cand pool.Entry) bool {
	if reg == nil {
		return false
	}
	src, ok := reg.Get(cand.Source.ID)
	return ok && src.CountTokens && src.Supports(upstream.ProtocolAnthropic)
}

// keyScopeExcluded reports whether the pool had candidates that the presented
// key's allowlist then removed, which is a permission problem rather than an
// empty pool.
func (s *Server) keyScopeExcluded(r *http.Request, requirements router.Requirements, requested string) bool {
	key, ok := auth.KeyFrom(r.Context())
	if !ok || len(key.ModelAllowlist) == 0 {
		return false
	}
	// A router error means the router already has an answer — the model does not
	// exist, is quarantined, or cannot do what was asked. That is not a key-scope
	// problem, and reporting it as one would replace a precise error with "your key
	// is not allowed to use any model", which is both wrong and unactionable.
	cands, err := s.Router.Candidates(requirements, requested)
	return err == nil && len(cands) > 0
}

// writeKeyScopeError explains that the key's allowlist excluded every candidate.
func writeKeyScopeError(w http.ResponseWriter, r *http.Request) {
	message := "this api key is not allowed to use any model matching the request"
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		writeAnthropicError(w, http.StatusForbidden, "model_not_allowed", message)
		return
	}
	writeError(w, http.StatusForbidden, "model_not_allowed", message)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
