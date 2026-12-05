package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/routes"
	"llm-api-gateway/internal/sched"
	"llm-api-gateway/internal/upstream"
)

// --- sources (FR-8.1) ---

func (s *Server) handleSourcesList(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	sources := make([]config.Source, len(cfg.Sources))
	copy(sources, cfg.Sources)

	health := map[string]pool.SourceHealth{}
	for _, h := range s.Pool.SourceHealths() {
		health[h.SourceID] = h
	}

	out := make([]map[string]any, 0, len(sources))
	for _, src := range sources {
		// Never send the credential itself: the console shows a masked form
		// derived here, so the plaintext stays server-side (FR-10.2).
		name := src.KeyName()
		masked := ""
		present := 0
		if name != "" && s.Secrets != nil {
			if value := s.Secrets.Get(name); value != "" {
				present = 1
				masked = upstream.Mask(value)
			}
		}
		view := map[string]any{
			"id":             src.ID,
			"name":           src.Name,
			"type":           src.Type,
			"base_url":       src.BaseURL,
			"enabled":        src.IsEnabled(),
			"protocols":      src.EffectiveProtocols(),
			"count_tokens":   src.CountTokens,
			"rpm_limit":      src.RPM,
			"weight":         src.Weight,
			"extra_headers":  src.ExtraHeaders,
			"api_key":        name,
			"api_key_masked": masked,
			"credentials":    present,
			"free_rules":     src.FreeRules,
			"budget_today":   s.Budget.Used(src.ID, s.clock()),
			"models":         countModels(s.Pool, src.ID),
		}
		if h, ok := health[src.ID]; ok {
			view["health"] = h
		}
		out = append(out, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

type sourceRequest struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	BaseURL string `json:"base_url"`
	// APIKey is the credential name in the encrypted store, and APIKeyValue is
	// the plaintext on write. Empty value means "leave the stored one alone",
	// which is what the console sends when the operator edits another field.
	APIKey       string            `json:"api_key"`
	APIKeyValue  string            `json:"api_key_value"`
	ExtraHeaders map[string]string `json:"extra_headers"`
	Enabled      *bool             `json:"enabled"`
	RPM          int               `json:"rpm_limit"`
	Weight       float64           `json:"weight"`
	Protocols    []string          `json:"protocols"`
	CountTokens  *bool             `json:"count_tokens"`
	FreeRules    *config.FreeRules `json:"free_rules"`
}

func (s *Server) handleSourceUpsert(w http.ResponseWriter, r *http.Request) {
	var req sourceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	// id is mandatory (D24): it names the source in config, the pool, the
	// request trace and the CLI. Deriving it from the display name made a
	// rename silently fork the source.
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "invalid_source", "field 'id' is required")
		return
	}
	if req.BaseURL == "" {
		writeError(w, http.StatusBadRequest, "invalid_source", "base_url is required")
		return
	}
	if req.Type == "" {
		req.Type = config.TypeOpenAICompat
	}
	if req.Name == "" {
		req.Name = req.ID
	}

	err := s.withConfig(func(cfg *config.Config) error {
		src := config.Source{
			ID: req.ID, Name: req.Name, Type: req.Type, BaseURL: strings.TrimRight(req.BaseURL, "/"),
			APIKey:       req.APIKey,
			ExtraHeaders: req.ExtraHeaders, RPM: req.RPM, Weight: req.Weight,
			Protocols: req.Protocols, Enabled: req.Enabled,
			CountTokens: req.CountTokens != nil && *req.CountTokens,
		}
		// The credential goes to the encrypted store, never to the config file.
		// An empty value means "leave the stored one alone", which is what the
		// console sends when the operator edits another field.
		if req.APIKeyValue != "" {
			if s.Secrets == nil {
				return fmt.Errorf("credential store is not available")
			}
			name := req.APIKey
			if name == "" {
				name = req.ID
			}
			if err := s.Secrets.Set(name, req.APIKeyValue); err != nil {
				return fmt.Errorf("store credential: %w", err)
			}
		}
		if req.FreeRules != nil {
			src.FreeRules = *req.FreeRules
		}
		for i := range cfg.Sources {
			if cfg.Sources[i].ID == req.ID {
				src.Enabled = req.Enabled
				if src.Enabled == nil {
					src.Enabled = cfg.Sources[i].Enabled
				}
				if req.CountTokens == nil {
					src.CountTokens = cfg.Sources[i].CountTokens
				}
				cfg.Sources[i] = src
				return nil
			}
		}
		cfg.Sources = append(cfg.Sources, src)
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "config_rejected", err.Error())
		return
	}

	s.Pool.SetSourceEnabled(req.ID, req.Enabled == nil || *req.Enabled)
	s.logger().Info("source upserted via admin api", "source", req.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "source": req.ID})
}

func (s *Server) handleSourceDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	removed := 0
	err := s.withConfig(func(cfg *config.Config) error {
		for i, src := range cfg.Sources {
			if src.ID == req.ID {
				cfg.Sources = append(cfg.Sources[:i], cfg.Sources[i+1:]...)
				removed = 1
				return nil
			}
		}
		return fmt.Errorf("unknown source %q", req.ID)
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown_source", err.Error())
		return
	}
	if removed == 1 {
		removed = s.Pool.RemoveSource(req.ID)
	}
	s.logger().Info("source deleted via admin api", "source", req.ID, "models_removed", removed)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models_removed": removed})
}

func (s *Server) handleSourceTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if s.Ops == nil {
		writeError(w, http.StatusServiceUnavailable, "ops_unavailable", "source testing is not wired")
		return
	}
	result, err := s.Ops.TestSource(r.Context(), req.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "source_test_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleSourceDiscover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	_ = decodeJSON(w, r, &req)
	if s.Ops == nil {
		writeError(w, http.StatusServiceUnavailable, "ops_unavailable", "discovery is not wired")
		return
	}
	result, err := s.Ops.Discover(r.Context(), req.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "discover_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleSourceKeyStates reports per-key health without exposing secrets
// (FR-8.2).
func (s *Server) handleSourceKeyStates(w http.ResponseWriter, r *http.Request) {
	if s.Registry == nil {
		writeError(w, http.StatusServiceUnavailable, "registry_unavailable", "no upstream registry")
		return
	}
	out := []map[string]any{}
	for _, src := range s.Registry.All() {
		out = append(out, map[string]any{
			"source_id": src.ID,
			"rpm_limit": src.RPM,
			"protocols": src.Protocols,
			"keys":      src.KeyStates(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

// --- models (FR-8.3) ---

func (s *Server) handleModelsList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	source := q.Get("source")
	freeOnly := q.Get("free") == "true"
	limit := atoiDefault(q.Get("limit"), 0)

	// Filtering, ordering and paging happen in the pool, not here (FR-13.6).
	// The handler used to copy the whole pool, filter in Go, and only then
	// truncate — so a 50-row page cost the same as a full dump.
	page := s.Pool.List(pool.ListOptions{
		State:    pool.State(state),
		SourceID: source,
		FreeOnly: freeOnly,
		Contains: q.Get("q"),
		Sort:     q.Get("sort"),
		Desc:     q.Get("order") == "desc",
		Limit:    limit,
		Offset:   atoiDefault(q.Get("offset"), 0),
	})

	views := make([]map[string]any, 0, len(page.Entries))
	for _, e := range page.Entries {
		views = append(views, modelView(e))
	}
	counts := s.Pool.CountByState()
	byState := make(map[string]int, len(counts))
	for st, n := range counts {
		byState[string(st)] = n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models": views, "count": len(views), "pool_size": s.Pool.Len(), "by_state": byState,
		// total is the match count before paging; count is how many rows this
		// response carries. A console needs both to tell "showing 50 of 2000"
		// from "there is nothing left to show".
		"total": page.Total, "limit": limit, "offset": atoiDefault(q.Get("offset"), 0),
	})
}

func modelView(e pool.Entry) map[string]any {
	view := map[string]any{
		"id":             e.ID,
		"model_id":       e.ModelID,
		"display_name":   e.DisplayName,
		"source":         e.Source.ID,
		"state":          e.State,
		"state_reason":   e.StateReason,
		"is_free":        e.IsFree,
		"free_evidence":  e.FreeEvidence,
		"context_length": e.ContextLength,
		"created":        e.Created,
		"tools":          e.Tools,
		"vision":         e.Vision,
		"json":           e.JSON,
		"manual":         e.Manual,
		"calls":          e.Stats.Calls,
		"success":        e.Stats.Success,
		"rate_limited":   e.Stats.RateLimited,
		"p50_ms":         e.Stats.LatencyPercentile(0.5),
		"p95_ms":         e.Stats.LatencyPercentile(0.95),
		"ttft_p50_ms":    e.Stats.TTFTPercentile(0.5),
		"last_verdict":   e.Health.LastVerdict,
		"last_error":     e.Health.LastError,
		"next_probe_at":  e.Health.NextProbeAt,
		"probes":         e.Health.Probes,
		"breaker":        e.Breaker,
		"first_seen":     e.FirstSeen,
	}
	if len(e.Health.History) > 0 {
		view["last_probes"] = e.Health.History
	}
	return view
}

type modelCreateRequest struct {
	SourceID      string `json:"source_id"`
	ModelID       string `json:"model_id"`
	DisplayName   string `json:"display_name"`
	ContextLength int    `json:"context_length"`
	Canonical     string `json:"canonical"`
	Tools         bool   `json:"tools"`
	Vision        bool   `json:"vision"`
	JSON          bool   `json:"json"`
	// A manual source can be created on the fly by providing base_url.
	BaseURL     string   `json:"base_url"`
	APIKey      string   `json:"api_key"`
	APIKeyValue string   `json:"api_key_value"`
	Protocols   []string `json:"protocols"`
	SourceName  string   `json:"source_name"`
	AssumedFree bool     `json:"assumed_free"`
	State       string   `json:"state"`
}

// handleModelCreate adds a model by hand (FR-8.3), optionally creating a
// custom source for it.
func (s *Server) handleModelCreate(w http.ResponseWriter, r *http.Request) {
	var req modelCreateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.ModelID == "" {
		writeError(w, http.StatusBadRequest, "invalid_model", "model_id is required")
		return
	}

	if req.BaseURL != "" {
		// Create (or update) a manual source for this endpoint. The source id
		// is mandatory (D24): the caller names it rather than having it derived
		// from the display name or the model id.
		if req.SourceID == "" {
			writeError(w, http.StatusBadRequest, "invalid_model", "source_id is required when base_url is given")
			return
		}
		src := sourceRequest{
			ID: req.SourceID, Name: firstNonEmpty(req.SourceName, req.SourceID),
			Type: config.TypeManual, BaseURL: req.BaseURL,
			APIKey: req.APIKey, APIKeyValue: req.APIKeyValue, Protocols: req.Protocols,
		}
		if err := s.upsertSource(src); err != nil {
			writeError(w, http.StatusBadRequest, "config_rejected", err.Error())
			return
		}
	} else if req.SourceID == "" {
		writeError(w, http.StatusBadRequest, "invalid_model", "source_id or base_url is required")
		return
	}

	cfg := s.config()
	var found *config.Source
	for i := range cfg.Sources {
		if cfg.Sources[i].ID == req.SourceID {
			found = &cfg.Sources[i]
			break
		}
	}
	if found == nil {
		writeError(w, http.StatusNotFound, "unknown_source", "unknown source "+req.SourceID)
		return
	}

	state := pool.StateCandidate
	switch req.State {
	case string(pool.StateAvailable):
		state = pool.StateAvailable
	case "":
		if !found.IsEnabled() {
			state = pool.StateDisabled
		}
	}

	entry := pool.Entry{
		ID:            pool.EntryID(req.SourceID, req.ModelID),
		Source:        pool.Source{ID: found.ID, Name: found.Name, BaseURL: found.BaseURL, Disabled: !found.IsEnabled()},
		ModelID:       req.ModelID,
		DisplayName:   firstNonEmpty(req.DisplayName, req.ModelID),
		Canonical:     firstNonEmpty(req.Canonical, req.ModelID),
		IsFree:        req.AssumedFree,
		FreeEvidence:  "manual",
		ContextLength: req.ContextLength,
		Tools:         req.Tools,
		Vision:        req.Vision,
		JSON:          req.JSON,
		State:         state,
	}
	inserted := s.Pool.Upsert(entry)
	s.logger().Info("model added via admin api",
		"model", req.ModelID, "source", req.SourceID, "inserted", inserted)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": entry.ID, "inserted": inserted})
}

func (s *Server) handleModelUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID           string   `json:"id"`
		State        string   `json:"state"`
		Pinned       *bool    `json:"pinned"`
		Locked       *bool    `json:"locked"`
		Disabled     *bool    `json:"disabled"`
		Weight       *float64 `json:"weight"`
		Note         *string  `json:"note"`
		ResetBreaker bool     `json:"reset_breaker"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if _, ok := s.Pool.Get(req.ID); !ok {
		writeError(w, http.StatusNotFound, "unknown_model", "unknown model entry "+req.ID)
		return
	}

	s.Pool.SetManual(req.ID, func(m *pool.Manual) {
		if req.Pinned != nil {
			m.Pinned = *req.Pinned
		}
		if req.Locked != nil {
			m.Locked = *req.Locked
		}
		if req.Disabled != nil {
			m.Disabled = *req.Disabled
		}
		if req.Weight != nil {
			m.Weight = *req.Weight
		}
		if req.Note != nil {
			m.Note = *req.Note
		}
	})
	if req.State != "" {
		s.Pool.SetState(req.ID, pool.State(req.State), "set by operator")
	}
	if req.ResetBreaker {
		s.Pool.CloseBreaker(req.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleModelDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if !s.Pool.Delete(req.ID) {
		writeError(w, http.StatusNotFound, "unknown_model", "unknown model entry "+req.ID)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleModelProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		All   bool   `json:"all"`
		Force bool   `json:"force"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if s.Ops == nil {
		writeError(w, http.StatusServiceUnavailable, "ops_unavailable", "probing is not wired")
		return
	}
	modelID := req.ID
	if req.All {
		modelID = ""
		req.Force = true
	}
	report, err := s.Ops.Probe(r.Context(), modelID, req.Force)
	if err != nil {
		writeError(w, http.StatusBadGateway, "probe_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleModelsExport(w http.ResponseWriter, r *http.Request) {
	snapshot := s.Pool.Snapshot()
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) handleModelsImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode    string          `json:"mode"` // merge (default) or replace
		Entries json.RawMessage `json:"entries"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	var entries []pool.Entry
	if len(req.Entries) > 0 {
		if err := json.Unmarshal(req.Entries, &entries); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_entries", err.Error())
			return
		}
	} else {
		// Accept a full StateData payload as produced by the export endpoint.
		var data pool.StateData
		if err := json.Unmarshal(mustJSONBytes(req), &data); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_entries", err.Error())
			return
		}
		entries = data.Entries
	}
	if req.Mode == "replace" {
		for _, id := range idsOf(s.Pool) {
			s.Pool.Delete(id)
		}
	}
	if len(entries) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_entries", "no entries to import")
		return
	}
	s.Pool.Restore(entries)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "imported": len(entries), "mode": firstNonEmpty(req.Mode, "merge")})
}

// --- client keys (FR-8.2 / FR-10.1) ---

// handleKeysList returns the keys the caller may see: everything for an
// administrator, only its own for an ordinary account (FR-14.7).
//
// The filtering happens here rather than in the store's List because "who is
// asking" is an admin-layer question; the store only knows owners.
func (s *Server) handleKeysList(w http.ResponseWriter, r *http.Request) {
	p, _ := s.sessionPrincipal(r)
	keys := s.Keys.List()
	if !s.seesEveryKey(p) {
		keys = s.Keys.ListByOwner(p.UserID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label          string   `json:"label"`
		ModelAllowlist []string `json:"model_allowlist"`
		RPM            int      `json:"rpm_limit"`
		DailyTokenCap  int      `json:"daily_token_cap"`
		TTLSeconds     int      `json:"ttl_seconds"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	// A key created through the console belongs to whoever created it. The
	// request has no owner field on purpose: letting a caller name another account
	// would make "mint a credential for someone" a side effect of a label, and it
	// is a decision T12 should make explicitly.
	//
	// A token session has no account identity, so its keys stay system-level —
	// which is the same rule the CLI follows, and is why §3.4 calls the CLI's
	// behaviour "the system-level semantic".
	p, _ := s.sessionPrincipal(r)
	secret, view, err := s.Keys.Create(auth.CreateOptions{
		Label:          req.Label,
		ModelAllowlist: req.ModelAllowlist,
		RPM:            req.RPM,
		DailyTokenCap:  req.DailyTokenCap,
		TTL:            ttl,
		OwnerID:        p.UserID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "key_create_failed", err.Error())
		return
	}
	if err := s.Keys.Save(); err != nil {
		s.logger().Error("failed to persist keys", "err", err)
	}
	s.logger().Info("client key created", "id", view.ID, "label", view.Label)
	writeJSON(w, http.StatusCreated, map[string]any{
		"key": view,
		// The secret is returned exactly once (FR-10.1).
		"secret": secret,
	})
}

func (s *Server) handleKeyUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Label          *string  `json:"label"`
		Enabled        *bool    `json:"enabled"`
		ModelAllowlist []string `json:"model_allowlist"`
		RPM            *int     `json:"rpm_limit"`
		DailyTokenCap  *int     `json:"daily_token_cap"`
		TTLSeconds     *int     `json:"ttl_seconds"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if !s.refuseForeignKey(w, r, id) {
		return
	}
	view, err := s.Keys.Update(id, func(k *auth.Key) error {
		if req.Label != nil {
			k.Label = *req.Label
		}
		if req.Enabled != nil {
			k.Enabled = *req.Enabled
		}
		if req.ModelAllowlist != nil {
			k.ModelAllowlist = req.ModelAllowlist
		}
		if req.RPM != nil {
			k.RPM = *req.RPM
		}
		if req.DailyTokenCap != nil {
			k.DailyTokenCap = *req.DailyTokenCap
		}
		if req.TTLSeconds != nil {
			if *req.TTLSeconds <= 0 {
				k.ExpiresAt = nil
			} else {
				expires := time.Now().UTC().Add(time.Duration(*req.TTLSeconds) * time.Second)
				k.ExpiresAt = &expires
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown_key", err.Error())
		return
	}
	if err := s.Keys.Save(); err != nil {
		s.logger().Error("failed to persist keys", "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": view})
}

func (s *Server) handleKeyRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.refuseForeignKey(w, r, id) {
		return
	}
	if err := s.Keys.Revoke(id); err != nil {
		writeError(w, http.StatusNotFound, "unknown_key", err.Error())
		return
	}
	if err := s.Keys.Save(); err != nil {
		s.logger().Error("failed to persist keys", "err", err)
	}
	s.logger().Info("client key revoked", "id", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleKeyDelete removes a key permanently.
//
// It is a separate endpoint from DELETE /admin/api/keys/{id}, which keeps
// revoking (disabling) the key. That split is deliberate: revoke is reversible
// and keeps the usage history, delete is neither, and silently turning a
// documented "delete" into a "disable" would make a console button mean two
// different things depending on which version shipped it. POST mirrors
// /admin/api/sources/delete, the existing pattern for destructive actions.
func (s *Server) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		id = req.ID
	}
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	if !s.refuseForeignKey(w, r, id) {
		return
	}
	// Report what is being destroyed first, so the caller can see the usage that
	// goes with it.
	if v, ok := s.Keys.Get(id); ok {
		s.logger().Info("client key deleted",
			"id", v.ID, "label", v.Label,
			"usage_requests", v.Usage.Requests, "usage_tokens", v.Usage.Tokens)
	}
	if err := s.Keys.Delete(id); err != nil {
		writeError(w, http.StatusNotFound, "unknown_key", err.Error())
		return
	}
	if err := s.Keys.Save(); err != nil {
		s.logger().Error("failed to persist keys", "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- policy (FR-8.5) ---

func (s *Server) handlePolicyGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	policy := cfg.Policy
	probeCfg := cfg.Probe

	writeJSON(w, http.StatusOK, map[string]any{
		"only_free":          boolOr(policy.OnlyFree, true),
		"require_probe_pass": boolOr(policy.RequireProbePass, true),
		"max_attempts":       policy.MaxAttempts,
		"weights":            effectiveWeights(policy.Weights),
		"penalties":          effectivePenalties(policy.Penalties),
		"breaker":            effectiveBreaker(policy.Breaker),
		"probe": map[string]any{
			"enabled":                   probeCfg.IsEnabled(),
			"daily_l2_limit_per_source": probeCfg.Limit(),
			"trust_l1":                  probeCfg.TrustL1Enabled(),
			"levels":                    probeCfg.Levels,
			"concurrency":               probeCfg.Concurrency,
		},
	})
}

func (s *Server) handlePolicyPut(w http.ResponseWriter, r *http.Request) {
	// The legacy route edits the default policy in the old response shape. The
	// field-by-field work is shared with PUT /policies/{name} so the two cannot
	// disagree about what a given field means.
	var req policyUpdate
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	err := s.withConfig(func(cfg *config.Config) error {
		if req.Description != nil {
			return fmt.Errorf("the default policy's description is built in")
		}
		if err := applyPolicyUpdate(&cfg.Policy, req); err != nil {
			return err
		}
		applyProbeUpdate(&cfg.Probe, req.Probe)
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "config_rejected", err.Error())
		return
	}
	s.logger().Info("policy updated via admin api")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- tasks (FR-8.6) ---

// handleTasks serves the job list and run history (FR-7.4, FR-13.5).
//
// Query parameters:
//
//	limit    newest N runs; default 50
//	since    duration ("7d") or RFC3339; default 7d
//	until    RFC3339; default now
//	job      exact job name
//	failed   "true" keeps only runs that reported an error
//	source   "live" (in-memory) or "trace" (persisted); default "auto"
//
// "?failed=true&since=7d" is the query this endpoint exists for: what broke while
// nobody was watching. It is answered from disk, so it still works after a
// restart that cleared the in-memory history.
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if s.Scheduler == nil {
		writeJSON(w, http.StatusOK, map[string]any{"jobs": []any{}, "history": []any{}, "count": 0})
		return
	}
	jobs := []map[string]any{}
	for _, job := range s.Scheduler.Jobs() {
		jobs = append(jobs, map[string]any{
			"name":     job.Name,
			"interval": job.Interval.String(),
		})
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i]["name"].(string) < jobs[j]["name"].(string) })

	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 50)
	if limit <= 0 {
		limit = 50
	}
	failedOnly := q.Get("failed") == "true"
	jobName := q.Get("job")

	// A bare listing is what the console polls; the in-memory history answers it
	// without touching the disk.
	wantsRecent := jobName == "" && !failedOnly && q.Get("since") == "" && q.Get("until") == ""
	store := s.Scheduler.HistoryStore()
	source := q.Get("source")
	if store == nil {
		source = "live"
	}

	var (
		history []sched.Run
		out     = map[string]any{"jobs": jobs, "source": "live"}
	)
	if source == "trace" || (source != "live" && !wantsRecent && store != nil) {
		now := s.clock()
		filter := sched.HistoryFilter{Job: jobName, FailedOnly: failedOnly, Limit: limit, To: now}
		if raw := q.Get("since"); raw != "" {
			t, err := parseEventTime(raw, now)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad_request",
					"since must be RFC3339 or a duration like 168h")
				return
			}
			filter.From = t
		} else {
			filter.From = now.Add(-7 * 24 * time.Hour)
		}
		if raw := q.Get("until"); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad_request", "until must be RFC3339")
				return
			}
			filter.To = t
		}
		result, err := store.Query(filter)
		if err != nil {
			s.logger().Error("job history query failed", "err", err)
			writeError(w, http.StatusInternalServerError, "query_failed", "could not read the job history")
			return
		}
		history = result.Runs
		out["source"] = "trace"
		out["files_read"] = result.FilesRead
		out["skipped"] = result.Skipped
	} else {
		history = s.Scheduler.History()
		if limit > 0 && len(history) > limit {
			history = history[:limit]
		}
	}
	out["history"] = history
	out["count"] = len(history)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTaskRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if s.Scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler_unavailable", "no scheduler")
		return
	}
	run, err := s.Scheduler.Trigger(req.Name)
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown_task", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// --- request tracing (FR-11.4) ---

// handleRequestsList serves the request trace (FR-13.4).
//
// Query parameters:
//
//	limit      newest N decisions; default 50
//	since      duration ("24h") or RFC3339; default 24h
//	until      RFC3339; default now
//	id         exact request id
//	model      substring of the requested or chosen model
//	status     exact HTTP status
//	key        exact calling key id
//	source     "live" (in-memory ring) or "trace" (persisted); default "auto"
//
// "auto" reads the ring when it already holds enough matches, and falls back to
// the persisted trace otherwise. That is what makes a restart a non-event: the
// console keeps working, and a window wider than the ring still answers from
// disk instead of silently reporting a short history.
func (s *Server) handleRequestsList(w http.ResponseWriter, r *http.Request) {
	if s.RouteLog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"requests": []any{}})
		return
	}
	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 50)
	if limit <= 0 {
		limit = 50
	}

	trace := s.RouteLog.Trace()
	source := q.Get("source")
	now := s.clock()
	filter := routes.TraceFilter{
		From:      now.Add(-24 * time.Hour),
		Limit:     limit,
		RequestID: q.Get("id"),
		Model:     q.Get("model"),
		KeyID:     q.Get("key"),
	}
	// An ordinary account sees only the requests made with its own keys, and the
	// restriction is pushed into the scan rather than applied to the page that came
	// back. Filtering afterwards would be wrong in a way that is easy to miss: the
	// limit is applied first, so an account whose traffic is mostly other people's
	// would see a short page and conclude it had been idle (FR-14.7).
	//
	// The caller's own ?key= parameter is kept, not discarded. The two filters are
	// independent and both apply, so asking for one of your keys narrows within your
	// own set, and asking for somebody else's key narrows to the empty set — which
	// is the correct answer and needs no special case.
	if p, _ := s.sessionPrincipal(r); !s.seesEveryRequest(p) {
		filter.KeyIDs = s.ownKeyIDs(p)
	}
	if raw := q.Get("since"); raw != "" {
		t, err := parseEventTime(raw, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request",
				"since must be RFC3339 or a duration like 24h")
			return
		}
		filter.From = t
	}
	if raw := q.Get("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "until must be RFC3339")
			return
		}
		filter.To = t
	}
	if raw := q.Get("status"); raw != "" {
		code, err := strconv.Atoi(raw)
		if err != nil || code < 100 || code > 599 {
			writeError(w, http.StatusBadRequest, "bad_request", "status must be an HTTP status code")
			return
		}
		filter.Status = code
	}

	// A pure "give me the newest N" query is what the console polls, and the ring
	// answers it without touching the disk.
	//
	// KeyIDs is part of this test: an ownership restriction makes the query no
	// longer "the newest N of everything", and answering it from the ring without
	// applying that restriction would hand an ordinary account the whole live view
	// of a deployment it is only supposed to see a slice of.
	wantsRecent := filter.RequestID == "" && filter.Model == "" && filter.Status == 0 &&
		filter.KeyID == "" && filter.KeyIDs == nil && q.Get("since") == "" && q.Get("until") == ""
	if source != "trace" && trace == nil {
		source = "live"
	}
	if source == "live" || (source != "trace" && wantsRecent) {
		// The same predicate the disk query uses, so the live view and the
		// historical view cannot disagree about one request.
		recent := s.RouteLog.RecentWhere(limit, filter.Matches)
		writeJSON(w, http.StatusOK, map[string]any{
			"requests": recent,
			"count":    len(recent),
			"retained": s.RouteLog.Len(),
			"source":   "live",
		})
		return
	}

	result, err := trace.Query(filter)
	if err != nil {
		s.logger().Error("request trace query failed", "err", err)
		writeError(w, http.StatusInternalServerError, "query_failed", "could not read the request trace")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requests": result.Decisions,
		// count is how many rows this response carries, matching
		// /admin/api/events. A console should not have to learn two shapes.
		"count":    len(result.Decisions),
		"retained": s.RouteLog.Len(),
		"source":   "trace",
		// skipped surfaces lines that could not be decoded, so an operator can
		// tell a short history from a damaged one.
		"files_read": result.FilesRead,
		"skipped":    result.Skipped,
	})
}

func (s *Server) handleRequestGet(w http.ResponseWriter, r *http.Request) {
	if s.RouteLog == nil {
		writeError(w, http.StatusServiceUnavailable, "routes_unavailable", "no route log")
		return
	}
	id := r.PathValue("id")
	p, _ := s.sessionPrincipal(r)
	decision, ok := s.RouteLog.Get(id)
	if !ok {
		// The id came from an X-Request-Id response header, so a client can hold
		// one from before a restart. Falling back to the persisted trace is what
		// makes the trace worth having: the ring is the fast path, the disk is
		// the answer.
		//
		// The fallback query carries the caller's key restriction, so an ordinary
		// account cannot reach another account's decision by id even on the disk
		// path — the restriction has to be in the query, not only in the check
		// below, or this branch would be the way around it.
		filter := routes.TraceFilter{RequestID: id, Limit: 1}
		if !s.seesEveryRequest(p) {
			filter.KeyIDs = s.ownKeyIDs(p)
		}
		if trace := s.RouteLog.Trace(); trace != nil {
			if found, err := trace.Query(filter); err == nil && len(found.Decisions) == 1 {
				writeJSON(w, http.StatusOK, found.Decisions[0])
				return
			}
		}
		writeError(w, http.StatusNotFound, "unknown_request", "no decision recorded for that id")
		return
	}
	// The in-memory ring is not filtered, so ownership is checked here. A decision
	// with no key on it cannot be attributed to this caller, which is the safe
	// direction: an unattributed request is somebody's, just not provably ours.
	if !s.maySeeDecision(p, decision.KeyID) {
		writeError(w, http.StatusNotFound, "unknown_request", "no decision recorded for that id")
		return
	}
	writeJSON(w, http.StatusOK, decision)
}

// maySeeDecision reports whether a caller may read the trace entry for a request
// made with this key.
func (s *Server) maySeeDecision(p auth.Principal, keyID string) bool {
	if s.seesEveryRequest(p) {
		return true
	}
	if keyID == "" || p.UserID == "" {
		return false
	}
	owner, ok := s.Keys.OwnerOf(keyID)
	return ok && owner == p.UserID
}

// --- effective policy values ---

// The defaults live in the router and the pool; the admin API reports them so
// an operator sees what is actually in force rather than a null.
//
// The repair below is not a policy decision, it is a report of one. Both
// consumption points already substitute a default for a non-positive value —
// router.New repairs TargetLatencyMS and RecentFailWindow, pool.NewBreaker
// repairs ProbeWindow — because zero is not a usable value for any of them. This
// function applies the *same* substitution so GET reports the number that is
// really in force. Reporting the stored zero instead would be a lie with
// consequences: the console would render "0 ms" as the latency target, and
// because the console PUTs back what it read, it would write that zero into
// config.json and make the drift permanent.
//
// Only those three fields are repaired. The weight terms (Newest, Success,
// Latency, ...) are left exactly as stored, because for them zero *is*
// meaningful: a weight of zero switches that term off, which is a decision the
// operator is entitled to make.

func effectiveWeights(w *config.WeightsConfig) config.WeightsConfig {
	if w != nil {
		out := *w
		d := router.DefaultWeights()
		if out.TargetLatencyMS <= 0 {
			out.TargetLatencyMS = d.TargetLatencyMS
		}
		if out.RecentFailWindowSeconds <= 0 {
			out.RecentFailWindowSeconds = int(d.RecentFailWindow / time.Second)
		}
		return out
	}
	d := router.DefaultWeights()
	return config.WeightsConfig{
		Newest: d.Newest, Success: d.Success, Latency: d.Latency,
		ContextFit: d.ContextFit, Manual: d.Manual,
		TargetLatencyMS:         d.TargetLatencyMS,
		RecentFailWindowSeconds: int(d.RecentFailWindow / time.Second),
	}
}

func effectivePenalties(p *config.PenaltiesConfig) config.PenaltiesConfig {
	if p != nil {
		return *p
	}
	d := router.DefaultWeights()
	return config.PenaltiesConfig{RateLimit: d.PenaltyRateLimit, RecentFail: d.PenaltyRecentFail}
}

func effectiveBreaker(b *config.BreakerConfig) config.BreakerConfig {
	if b != nil {
		out := *b
		// Repaired for the same reason as in effectiveWeights: the breaker already
		// substitutes this default at construction, so a stored zero is not in force.
		if out.ProbeWindowSeconds <= 0 {
			out.ProbeWindowSeconds = int(pool.DefaultBreakerPolicy().ProbeWindow / time.Second)
		}
		return out
	}
	d := pool.DefaultBreakerPolicy()
	return config.BreakerConfig{
		MinSamples:         d.MinSamples,
		ErrorRate:          d.ErrorRate,
		CooldownSeconds:    int(d.BaseCooldown / time.Second),
		MaxCooldownSeconds: int(d.MaxCooldown / time.Second),
		ProbeWindowSeconds: int(d.ProbeWindow / time.Second),
	}
}

// --- helpers ---

func (s *Server) upsertSource(req sourceRequest) error {
	if req.BaseURL == "" {
		return fmt.Errorf("base_url is required")
	}
	return s.withConfig(func(cfg *config.Config) error {
		src := config.Source{
			ID: req.ID, Name: req.Name, Type: req.Type, BaseURL: strings.TrimRight(req.BaseURL, "/"),
			APIKey: req.APIKey, Protocols: req.Protocols, RPM: req.RPM,
			CountTokens: req.CountTokens != nil && *req.CountTokens,
		}
		if req.APIKeyValue != "" {
			if s.Secrets == nil {
				return fmt.Errorf("credential store is not available")
			}
			name := req.APIKey
			if name == "" {
				name = req.ID
			}
			if err := s.Secrets.Set(name, req.APIKeyValue); err != nil {
				return fmt.Errorf("store credential: %w", err)
			}
		}
		for i := range cfg.Sources {
			if cfg.Sources[i].ID == req.ID {
				src.Enabled = cfg.Sources[i].Enabled
				if req.CountTokens == nil {
					src.CountTokens = cfg.Sources[i].CountTokens
				}
				cfg.Sources[i] = src
				return nil
			}
		}
		cfg.Sources = append(cfg.Sources, src)
		return nil
	})
}

func countModels(p *pool.Pool, sourceID string) int {
	return p.List(pool.ListOptions{SourceID: sourceID}).Total
}

func idsOf(p *pool.Pool) []string {
	entries := p.All()
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return out
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRE.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func mustJSONBytes(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return data
}
