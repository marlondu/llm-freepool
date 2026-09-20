package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/upstream"
)

// Server is the client-facing HTTP surface.
type Server struct {
	Selector     Selector
	Sources      *upstream.Registry
	Log          *slog.Logger
	MaxAttempts  int
	MaxBodyBytes int64

	// Pool receives state feedback after upstream failures.
	Pool *pool.Pool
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
	body := map[string]any{
		"ready":  ready,
		"pool":   counts,
		"models": s.Pool.Len(),
	}
	writeJSON(w, status, body)
}

// handleChatCompletions proxies an OpenAI chat completion to a pooled model.
//
// Retry semantics (FR-5.3 / FR-5.6): every attempt happens before the first
// byte reaches the client. Once headers are written the response is committed
// and a mid-stream failure terminates the connection rather than retrying.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "failed to read request body: "+err.Error())
		return
	}

	var req struct {
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "missing_messages", "field 'messages' is required")
		return
	}

	candidates := s.Selector.Candidates(r.Context(), req.Model)
	if len(candidates) == 0 {
		writeError(w, http.StatusServiceUnavailable, "no_model",
			"no available model in pool (run discovery/probing, or add a model manually)")
		return
	}

	limit := s.MaxAttempts
	if limit > len(candidates) {
		limit = len(candidates)
	}

	var lastErr error
	for attempt, cand := range candidates[:limit] {
		attempted := attempt + 1

		payload, err := rewriteModel(body, cand.ModelID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "rewrite_failed", err.Error())
			return
		}

		resp, err := s.Sources.Do(r.Context(), cand.Source.ID, "/chat/completions", payload, r.Header)
		if err != nil {
			lastErr = err
			s.Log.Warn("upstream dial failed", "model", cand.ModelID, "attempt", attempted, "err", err)
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := readBounded(resp.Body, 4096)
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream %d: %s", resp.StatusCode, msg)
			s.noteFailure(cand, resp.StatusCode, msg)
			s.Log.Warn("upstream rejected attempt",
				"model", cand.ModelID, "attempt", attempted, "status", resp.StatusCode)
			continue
		}

		s.commit(w, resp, cand, attempted)
		return
	}

	status := http.StatusBadGateway
	if lastErr == nil {
		status = http.StatusServiceUnavailable
		lastErr = ErrNoCandidate
	}
	if s.Log != nil {
		s.Log.Error("all attempts failed", "attempts", limit, "err", lastErr)
	}
	writeError(w, status, "upstream_error", lastErr.Error())
}

// commit writes the upstream response head and streams the body, flushing each
// read so SSE reaches the client as it is produced (NFR-1: no full buffering).
func (s *Server) commit(w http.ResponseWriter, resp *http.Response, cand pool.Entry, attempted int) {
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

	n, err := copyFlush(w, resp.Body)
	if err != nil && !errors.Is(err, context.Canceled) {
		// The client already has the response head, so a retry is no longer
		// possible: log and let the connection close (FR-5.6).
		s.Log.Warn("stream interrupted", "model", cand.ModelID, "bytes", n, "err", err)
		return
	}
	s.Log.Info("request served",
		"model", cand.ModelID, "source", cand.Source.ID, "attempt", attempted, "bytes", n)
}

// noteFailure feeds upstream failures back into the pool state machine (FR-3.4).
func (s *Server) noteFailure(cand pool.Entry, status int, msg string) {
	if s.Pool == nil {
		return
	}
	// A 429 or an auth rejection is the model's or the source's problem. Other
	// statuses are logged but left alone here: the probe cycle owns transitions,
	// so one bad request cannot quarantine a healthy model.
	switch probe.ClassifyStatus(status) {
	case pool.VerdictRateLimited:
		s.Pool.SetState(cand.ID, pool.StateDegraded, "rate limited: "+truncate(msg, 200))
	case pool.VerdictUnauthorized:
		s.Pool.SetState(cand.ID, pool.StateQuarantined, "unauthorized: check source api key")
	case pool.VerdictQuotaExhausted:
		s.Pool.SetState(cand.ID, pool.StateDegraded, "source quota exhausted: "+truncate(msg, 200))
	}
}

// copyFlush copies src to w, flushing after every read.
func copyFlush(w http.ResponseWriter, src io.Reader) (int64, error) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			if flusher != nil {
				flusher.Flush()
			}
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
	return strings.TrimSpace(string(b))
}

// --- middleware ---

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequest)
		if id == "" {
			id = fmt.Sprintf("req_%d", time.Now().UnixNano())
		}
		w.Header().Set(HeaderRequest, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyRequestID{}, id)))
	})
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.Log.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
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
