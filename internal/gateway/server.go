package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/upstream"
)

// Server is the client-facing HTTP surface.
type Server struct {
	// Router selects and orders candidates (FR-5.1).
	Router *router.Router

	// Sources performs the outbound calls, including key rotation (FR-1.3).
	Sources *upstream.Registry

	// Pool receives request outcomes and breaker state (FR-4.2, FR-5.4).
	Pool *pool.Pool

	Log          *slog.Logger
	MaxAttempts  int
	MaxBodyBytes int64

	// Now is injectable for tests.
	Now func() time.Time
}

// Routes builds the HTTP handler for the compatible API (FR-6.1).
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
	mux.HandleFunc("GET /v1/models", s.ModelsHandler)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	return s.withRequestID(s.withLogging(mux))
}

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
		"version": Version,
	})
}

// handleChatCompletions proxies an OpenAI chat completion to a pooled model.
//
// Retry semantics (FR-5.3 / FR-5.6): every attempt happens before the first byte
// reaches the client. Once headers are written the response is committed and a
// mid-stream failure terminates the connection rather than retrying.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	started := s.clock()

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
		// Forwarded anyway; logged so a silent behaviour difference is visible
		// (FR-6.9).
		s.Log.Debug("forwarding unrecognised request fields", "fields", unknown)
	}

	requirements := req.requirements()
	cands := s.Router.Candidates(requirements, req.Model)
	if len(cands) == 0 {
		s.Log.Warn("no candidate for request",
			"requested", req.Model,
			"need_tools", requirements.NeedTools,
			"need_vision", requirements.NeedVision,
			"need_json", requirements.NeedJSON,
			"required_context", requirements.RequiredContext,
			"pool", s.Pool.CountByState())
		writeError(w, http.StatusServiceUnavailable, "no_model",
			"no available model in pool matching this request (run discovery/probing, or add a model manually)")
		return
	}

	// FR-5.7: record why this model was chosen, plus the runners-up.
	s.Log.Info("route selected",
		"requested", req.Model,
		"chosen", cands[0].Entry.ModelID,
		"score", round3(cands[0].Score),
		"candidates", len(cands),
		"order", describeRoute(cands, 3))
	for _, c := range cands[:min(3, len(cands))] {
		s.Log.Debug("candidate detail", "model", c.Entry.ModelID, "score", round3(c.Score), "detail", c.Detail)
	}

	limit := min(s.MaxAttempts, len(cands))

	var lastErr error
	for attempt, cand := range cands[:limit] {
		attempted := attempt + 1
		s.Pool.AdmitRequest(cand.Entry.ID, s.clock())

		payload, err := rewriteModel(body, cand.Entry.ModelID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "rewrite_failed", err.Error())
			return
		}

		attemptStart := s.clock()
		resp, err := s.Sources.Do(r.Context(), cand.Entry.Source.ID, "/chat/completions", payload, r.Header)
		if err != nil {
			// Gateway-side transport failure: retry, but never blame the model
			// (FR-5.9).
			lastErr = err
			s.Log.Warn("upstream dial failed",
				"model", cand.Entry.ModelID, "source", cand.Entry.Source.ID,
				"attempt", attempted, "err", err)
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := readBounded(resp.Body, 4096)
			resp.Body.Close()
			latencyMS := s.clock().Sub(attemptStart).Milliseconds()
			lastErr = fmt.Errorf("upstream %d: %s", resp.StatusCode, msg)
			s.recordUpstreamFailure(cand.Entry, resp.StatusCode, msg, latencyMS)
			s.Log.Warn("upstream rejected attempt",
				"model", cand.Entry.ModelID, "source", cand.Entry.Source.ID,
				"attempt", attempted, "status", resp.StatusCode)
			continue
		}

		s.commit(w, resp, cand.Entry, attempted, started, req.Stream)
		return
	}

	status := http.StatusBadGateway
	if lastErr == nil {
		status = http.StatusServiceUnavailable
		lastErr = ErrNoCandidate
	}
	s.Log.Error("all attempts failed", "attempts", limit, "err", lastErr)
	writeError(w, status, "upstream_error", lastErr.Error())
}

// commit writes the upstream response head and streams the body, flushing each
// read so SSE reaches the client as it is produced (NFR-1: no full buffering).
func (s *Server) commit(w http.ResponseWriter, resp *http.Response, cand pool.Entry, attempted int, started time.Time, stream bool) {
	defer resp.Body.Close()

	for _, name := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	// Disable intermediary buffering so proxies and CDNs do not batch SSE.
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set(HeaderModel, cand.ModelID)
	w.Header().Set(HeaderSource, cand.Source.ID)
	w.Header().Set(HeaderAttempts, attemptsHeader(attempted))

	w.WriteHeader(resp.StatusCode)

	out := &ttftWriter{w: w, started: started}
	n, err := copyFlush(out, resp.Body)

	ended := s.clock()
	latencyMS := ended.Sub(started).Milliseconds()
	ttftMS := out.ttft.Milliseconds()

	outcome := pool.OutcomeRecord{
		At:        ended,
		LatencyMS: latencyMS,
		TTFTMS:    ttftMS,
	}
	if err == nil {
		outcome.Success = true
	} else if errors.Is(err, context.Canceled) {
		// The client hung up: neither success nor the model's fault.
		s.Log.Info("client disconnected mid-stream", "model", cand.ModelID, "bytes", n)
		return
	} else {
		outcome.Err = err.Error()
	}
	s.Pool.RecordOutcome(cand.ID, outcome)

	s.Log.Info("request served",
		"model", cand.ModelID,
		"source", cand.Source.ID,
		"attempt", attempted,
		"stream", stream,
		"bytes", n,
		"latency_ms", latencyMS,
		"ttft_ms", ttftMS,
		"interrupted", err != nil)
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

// ttftWriter records when the first body byte reached the client.
type ttftWriter struct {
	w       http.ResponseWriter
	started time.Time
	ttft    time.Duration
	wrote   bool
}

func (t *ttftWriter) Write(b []byte) (int, error) {
	if !t.wrote {
		t.wrote = true
		t.ttft = time.Since(t.started)
	}
	n, err := t.w.Write(b)
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// copyFlush copies src to w, flushing after every read.
func copyFlush(w io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 16<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
