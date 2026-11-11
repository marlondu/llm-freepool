package gateway

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/routes"
	"llm-api-gateway/internal/upstream"
)

// attemptSpec describes how one client request maps onto a candidate.
//
// The two protocol handlers (OpenAI and Anthropic) differ only in how they
// build the upstream call and how they render the reply; the failover loop,
// the outcome bookkeeping and the diagnostic headers are shared.
type attemptSpec struct {
	// clientProto is used for logging and for the header it advertises.
	clientProto string

	// sources keeps protocol selection and the outbound call on one registry snapshot.
	sources *upstream.Registry

	// requested is the model name the client asked for (for the route log).
	requested string

	// bodyBytes is the request size, used for token estimation on the key's
	// daily budget when the response cannot be parsed.
	bodyBytes int64

	// stream mirrors the client's stream flag, for the route log.
	stream bool

	// noCharge records the request without spending the client key's token budget.
	noCharge bool

	// prepare returns the upstream path and body for a candidate. Returning an
	// error skips that candidate (failover continues).
	prepare func(cand pool.Entry) (path string, payload []byte, err error)

	// contentType returns the response content type, or "" to inherit the
	// upstream's. It is called before WriteHeader.
	contentType func(cand pool.Entry) string

	// write streams the upstream body to the client and reports bytes written.
	// The candidate is passed along so the writer knows which wire format the
	// upstream used, and therefore whether translation is needed.
	write func(w io.Writer, resp *http.Response, cand pool.Entry) (int64, error)

	// writeError renders a client-facing error in the client's protocol.
	// Defaults to the OpenAI envelope.
	writeError func(w http.ResponseWriter, status int, code, message string)
}

// serveCandidates runs the failover loop for one client request.
//
// Retry semantics (FR-5.3 / FR-5.6): every attempt happens before the first byte
// reaches the client. Once headers are written the response is committed and a
// mid-stream failure terminates the connection rather than retrying.
func (s *Server) serveCandidates(w http.ResponseWriter, r *http.Request, cands []router.Candidate, spec attemptSpec) {
	started := s.clock()

	// The attempt budget is a policy setting: a "cheap" policy may allow one try,
	// the default two. Reading it from the router per request (instead of from a
	// server field written by the admin path) is what makes a saved policy take
	// effect immediately, and it keeps the request path free of a mutable field
	// that would race with the writer.
	maxAttempts := s.MaxAttempts
	if s.Router != nil {
		if pol, ok := s.Router.Policy(spec.requested); ok && pol.MaxAttempts > 0 {
			maxAttempts = pol.MaxAttempts
		}
	}
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	limit := min(maxAttempts, len(cands))

	decision := routes.Decision{
		ID:             requestIDFrom(r.Context()),
		At:             started,
		Protocol:       spec.clientProto,
		RequestedModel: spec.requested,
		Stream:         spec.stream,
		Status:         http.StatusBadGateway,
	}
	if key, ok := auth.KeyFrom(r.Context()); ok {
		decision.KeyID = key.ID
	}
	for _, c := range cands[:min(len(cands), 8)] {
		candidate := routes.Candidate{
			ModelID: c.Entry.ModelID, Source: c.Entry.Source.ID,
			Score: round3(c.Score), Detail: c.Detail,
		}
		decision.Candidates = append(decision.Candidates, candidate)
	}

	var lastErr error
	for attempt, cand := range cands[:limit] {
		attempted := attempt + 1
		s.Pool.AdmitRequest(cand.Entry.ID, s.clock())

		attemptRecord := routes.Attempt{ModelID: cand.Entry.ModelID, Source: cand.Entry.Source.ID}

		path, payload, err := spec.prepare(cand.Entry)
		if err != nil {
			s.Log.Warn("candidate cannot serve this request",
				"model", cand.Entry.ModelID, "source", cand.Entry.Source.ID, "err", err)
			attemptRecord.Outcome = "unsupported"
			attemptRecord.Error = err.Error()
			decision.Attempts = append(decision.Attempts, attemptRecord)
			s.observeAttempt(spec.clientProto, "unsupported")
			lastErr = err
			continue
		}

		attemptStart := s.clock()
		reg := spec.sources
		if reg == nil {
			reg = s.sourceRegistry()
		}
		if reg == nil {
			lastErr = fmt.Errorf("no upstream registry configured")
			continue
		}
		resp, err := reg.Do(r.Context(), cand.Entry.Source.ID, path, payload, r.Header)
		if err != nil {
			// Gateway-side transport failure: retry, but never blame the model
			// (FR-5.9).
			lastErr = err
			attemptRecord.Outcome = "network_error"
			attemptRecord.Error = truncate(err.Error(), 200)
			attemptRecord.LatencyMS = s.clock().Sub(attemptStart).Milliseconds()
			decision.Attempts = append(decision.Attempts, attemptRecord)
			s.observeAttempt(spec.clientProto, "network_error")
			s.Log.Warn("upstream dial failed",
				"model", cand.Entry.ModelID, "source", cand.Entry.Source.ID,
				"path", path, "attempt", attempted, "err", err)
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := readBounded(resp.Body, 4096)
			resp.Body.Close()
			latencyMS := s.clock().Sub(attemptStart).Milliseconds()
			lastErr = fmt.Errorf("upstream %d: %s", resp.StatusCode, msg)
			s.recordUpstreamFailure(cand.Entry, resp.StatusCode, msg, latencyMS)
			attemptRecord.Outcome = string(probe.ClassifyStatus(resp.StatusCode))
			attemptRecord.Status = resp.StatusCode
			attemptRecord.LatencyMS = latencyMS
			attemptRecord.Error = truncate(msg, 200)
			decision.Attempts = append(decision.Attempts, attemptRecord)
			s.observeAttempt(spec.clientProto, attemptRecord.Outcome)
			s.Log.Warn("upstream rejected attempt",
				"model", cand.Entry.ModelID, "source", cand.Entry.Source.ID,
				"path", path, "attempt", attempted, "status", resp.StatusCode)
			continue
		}

		chosen := s.commit(w, resp, cand.Entry, attempted, started, spec)
		attemptRecord.Outcome = "success"
		attemptRecord.Status = resp.StatusCode
		attemptRecord.LatencyMS = chosen.latencyMS
		decision.Attempts = append(decision.Attempts, attemptRecord)
		s.observeAttempt(spec.clientProto, "success")

		decision.Chosen = cand.Entry.ModelID
		decision.Source = cand.Entry.Source.ID
		decision.Score = round3(cand.Score)
		decision.Status = resp.StatusCode
		decision.Bytes = chosen.bytes
		decision.LatencyMS = chosen.latencyMS
		decision.TTFTMS = chosen.ttftMS
		s.finishRequest(r, decision, spec.bodyBytes+chosen.bytes, chosen, spec.noCharge)
		return
	}

	status := http.StatusBadGateway
	if lastErr == nil {
		status = http.StatusServiceUnavailable
		lastErr = ErrNoCandidate
	}
	s.Log.Error("all attempts failed", "protocol", spec.clientProto, "attempts", limit, "err", lastErr)
	renderError := spec.writeError
	if renderError == nil {
		renderError = writeError
	}
	renderError(w, status, "upstream_error", lastErr.Error())

	decision.Status = status
	decision.LatencyMS = s.clock().Sub(started).Milliseconds()
	s.finishRequest(r, decision, spec.bodyBytes, commitResult{}, spec.noCharge)
}

// commitResult carries what commit measured, for the route log and the key's
// token accounting.
type commitResult struct {
	bytes     int64
	latencyMS int64
	ttftMS    int64
	// usageTokens is the upstream's own token count when the response carried
	// one, and usageKnown says whether it did. When it did not, the caller falls
	// back to a byte-based estimate.
	usageTokens int64
	usageKnown  bool
}

// commit writes the upstream response head and streams the body through the
// spec's writer, flushing so SSE reaches the client as it is produced (NFR-1).
func (s *Server) commit(w http.ResponseWriter, resp *http.Response, cand pool.Entry, attempted int, started time.Time, spec attemptSpec) commitResult {
	defer resp.Body.Close()

	if v := resp.Header.Get("Cache-Control"); v != "" {
		w.Header().Set("Cache-Control", v)
	}
	contentType := resp.Header.Get("Content-Type")
	if spec.contentType != nil {
		if v := spec.contentType(cand); v != "" {
			contentType = v
		}
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	// Disable intermediary buffering so proxies and CDNs do not batch SSE.
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set(HeaderModel, cand.ModelID)
	w.Header().Set(HeaderSource, cand.Source.ID)
	w.Header().Set(HeaderAttempts, attemptsHeader(attempted))

	w.WriteHeader(resp.StatusCode)

	out := &ttftWriter{w: w, started: started}
	// The capture sits between the ttft writer and the protocol writer, so it
	// observes the bytes on their way to the client without delaying, buffering
	// or altering them.
	capture := newUsageCapture(out)
	n, err := spec.write(capture, resp, cand)

	ended := s.clock()
	latencyMS := ended.Sub(started).Milliseconds()
	ttftMS := out.ttft.Milliseconds()
	usageTokens, usageKnown := responseUsage(capture.Head(), capture.Tail())

	outcome := pool.OutcomeRecord{At: ended, LatencyMS: latencyMS, TTFTMS: ttftMS}
	switch {
	case err == nil:
		outcome.Success = true
	case isClientGone(err):
		// The client hung up: neither success nor the model's fault.
		s.Log.Info("client disconnected mid-stream",
			"model", cand.ModelID, "protocol", spec.clientProto, "bytes", n)
		return commitResult{bytes: n, latencyMS: latencyMS, ttftMS: ttftMS,
			usageTokens: usageTokens, usageKnown: usageKnown}
	default:
		outcome.Err = err.Error()
	}
	s.Pool.RecordOutcome(cand.ID, outcome)

	s.Log.Info("request served",
		"model", cand.ModelID,
		"source", cand.Source.ID,
		"protocol", spec.clientProto,
		"attempt", attempted,
		"bytes", n,
		"latency_ms", latencyMS,
		"ttft_ms", ttftMS,
		"interrupted", err != nil)

	return commitResult{bytes: n, latencyMS: latencyMS, ttftMS: ttftMS,
		usageTokens: usageTokens, usageKnown: usageKnown}
}

// recordDecision writes the route decision to the trace and updates request
// metrics, without touching key billing.
//
// It is separate from finishRequest because "recorded" and "charged" are genuinely
// different questions. A request the router refused never reached an upstream, so it
// consumed no model tokens; billing it the byte-based estimate would invent usage
// out of nothing and inflate exactly the counters an operator watches to decide
// whether a key is healthy. The decision still belongs in the trace, and the status
// still belongs in the metrics — a client hammering a quarantined model has to be
// visible somewhere, and it is not the bill.
func (s *Server) recordDecision(decision routes.Decision) {
	if s.RouteLog != nil {
		s.RouteLog.Record(decision)
	}
	if s.Metrics != nil {
		s.Metrics.ObserveRequest(decision.Protocol, decision.Status,
			float64(decision.LatencyMS)/1000.0)
	}
}

// finishRequest records the route decision, charges the client key when requested,
// and updates metrics (FR-10.1, FR-11.2, FR-11.4).
func (s *Server) finishRequest(r *http.Request, decision routes.Decision, totalBytes int64, usage commitResult, noCharge bool) {
	s.recordDecision(decision)
	if noCharge {
		return
	}
	if s.Keys != nil {
		if key, ok := auth.KeyFrom(r.Context()); ok {
			// Prefer what the upstream reported. The byte-based estimate exists
			// for responses that carry no usage (streamed replies without
			// stream_options.include_usage, relays that omit it, errors), and it
			// over-counts by roughly 1.5x because HTTP framing, JSON keys and SSE
			// event delimiters are not token text. Measuring that on a live
			// deployment: a 299-byte request with a 959-byte response charged 314
			// tokens against an actual 170. So the estimate is the fallback, not
			// the default, and only days that include it are flagged as estimated
			// in the admin view.
			if usage.usageKnown && usage.usageTokens > 0 {
				s.Keys.Charge(key.ID, usage.usageTokens, false, s.clock())
			} else {
				s.Keys.Charge(key.ID, int64(estimateTokens(int(totalBytes))), true, s.clock())
			}
		}
	}
}

// observeAttempt records an upstream attempt outcome for metrics.
func (s *Server) observeAttempt(protocol, outcome string) {
	if s.Metrics != nil {
		s.Metrics.ObserveAttempt(protocol, outcome)
	}
}

// sourceProtocols reports which wire formats a candidate's source accepts.
func (s *Server) sourceProtocols(cand pool.Entry) (openai, anthropic bool) {
	return sourceProtocolsFrom(s.sourceRegistry(), cand)
}

func sourceProtocolsFrom(reg *upstream.Registry, cand pool.Entry) (openai, anthropic bool) {
	if reg == nil {
		return false, false
	}
	src, ok := reg.Get(cand.Source.ID)
	if !ok {
		return false, false
	}
	return src.Supports(upstream.ProtocolOpenAI), src.Supports(upstream.ProtocolAnthropic)
}

// ttftWriter records when the first body byte reached the client and flushes
// each write so streaming survives middleware wrappers.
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

// countWriter counts what a translated writer emitted.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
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
			if err == io.EOF {
				return total, nil
			}
			return total, err
		}
	}
}
