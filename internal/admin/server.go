// Package admin implements the management API and backs the web console
// (FR-8). It is deliberately separate from the client-facing handlers: the
// admin surface may mutate configuration, the client surface never does.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"llm-freepool/internal/account"
	"llm-freepool/internal/auth"
	"llm-freepool/internal/config"
	"llm-freepool/internal/credential"
	"llm-freepool/internal/metrics"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/probe"
	"llm-freepool/internal/routes"
	"llm-freepool/internal/sched"
	"llm-freepool/internal/secretstore"
	"llm-freepool/internal/state"
	"llm-freepool/internal/upstream"
)

// Operations are the runtime actions the admin API delegates to the server
// wiring, which owns the catalog clients and the prober.
type Operations interface {
	// ApplyConfig rebuilds the upstream registry and the router from the live
	// configuration.
	ApplyConfig() error
	// Discover refreshes the pool from one source (or all when id is empty).
	Discover(ctx context.Context, sourceID string) (DiscoverResult, error)
	// Probe runs probes for one model (or every due model when modelID is
	// empty, or the whole pool when force is set).
	Probe(ctx context.Context, modelID string, force bool) (probe.Report, error)
	// TestSource checks credentials and quota for one source.
	TestSource(ctx context.Context, sourceID string) (SourceTest, error)
}

// DiscoverResult summarizes one discovery run.
type DiscoverResult struct {
	Source   string `json:"source"`
	Free     int    `json:"free"`
	Inserted int    `json:"inserted"`
	Updated  int    `json:"updated"`
	// Pruned counts entries discovery removed because the catalog no longer
	// qualifies them (gone, turned paid, or below the size threshold).
	Pruned int `json:"pruned"`
}

// SourceTest reports a source's health.
type SourceTest struct {
	SourceID string `json:"source_id"`
	// Type is the configured relay type, so the console can explain which
	// capabilities (quota endpoint, endpoint statistics) are available.
	Type           string  `json:"type,omitempty"`
	OK             bool    `json:"ok"`
	Label          string  `json:"label,omitempty"`
	FreeTier       *bool   `json:"free_tier,omitempty"`
	LimitRemaining float64 `json:"limit_remaining,omitempty"`
	Limit          float64 `json:"limit,omitempty"`
	// FreeDailyUsed/Limit/Remaining report the account-level `:free` request
	// counter when the relay publishes one (OpenRouter). They are the real cap
	// probing must respect, unlike the gateway's own per-source counter.
	FreeDailyUsed      int `json:"free_daily_used,omitempty"`
	FreeDailyLimit     int `json:"free_daily_limit,omitempty"`
	FreeDailyRemaining int `json:"free_daily_remaining,omitempty"`
	// CatalogModels and UsableModels are filled for relays checked through their
	// catalog instead of a quota endpoint.
	CatalogModels int `json:"catalog_models,omitempty"`
	UsableModels  int `json:"usable_models,omitempty"`
	// CredentialVerified is false when the check only proved reachability; a
	// public catalog cannot confirm the key without spending inference quota.
	CredentialVerified bool   `json:"credential_verified"`
	Detail             string `json:"detail,omitempty"`
	Error              string `json:"error,omitempty"`
}

// Server is the admin API handler set.
type Server struct {
	// GetConfig returns the live configuration, and UpdateConfig applies a
	// mutation: persisting it to disk and rebuilding the running subsystems.
	// The server wiring owns both so the admin API never races the request path.
	GetConfig    func() config.Config
	UpdateConfig func(func(*config.Config) error) error

	Ops Operations

	Pool      *pool.Pool
	Keys      *auth.Store
	Budget    *probe.Budget
	Scheduler *sched.Scheduler
	RouteLog  *routes.Log
	Metrics   *metrics.Registry

	// Registry exposes redacted upstream key state (FR-8.2).
	Registry *upstream.Registry

	// Secrets is the encrypted credential store (D23). Nil means no
	// credentials are configured, which the source views report as
	// "missing" rather than pretending a key exists.
	Secrets *secretstore.Store

	// Throttle limits repeated login attempts (FR-14.5). Nil disables it, which is
	// only appropriate for tests and for a single-user deployment behind something
	// that already limits attempts.
	Throttle *account.Throttle

	// Accounts is the user directory (FR-14.1). T6 wires it; T7 adds the
	// bootstrap and T8 the login, so nothing reads it over HTTP yet. It is a field
	// rather than a constructor argument because the admin surface is assembled in
	// one place and every test that does not care about accounts should not have to
	// build one.
	Accounts *account.Store

	// Events is the management audit stream (FR-14.11, FR-13.3). Nil disables
	// auditing; every write still succeeds, it is simply not recorded. That is
	// the right failure mode: an operator's change must never be refused or
	// rolled back because a log could not be written.
	Events state.EventStore

	Version string
	Started time.Time

	Log *slog.Logger
	Now func() time.Time
}

func (s *Server) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Routes builds the admin handler tree. Every route is authenticated.
func (s *Server) Routes(adminAuth *auth.AdminAuth) http.Handler {
	if s.Started.IsZero() {
		s.Started = s.clock()
	}

	mux := http.NewServeMux()

	// Session lifecycle: login must be reachable without a session.
	mux.HandleFunc("POST /admin/api/login", s.handleLogin(adminAuth))
	mux.HandleFunc("POST /admin/api/logout", s.handleLogout(adminAuth))

	// The guard is the single choke point every management write passes through,
	// which is why the audit hook lives here rather than in ~25 handlers: a
	// per-handler call is a per-handler chance to forget one, and the operation
	// an operator most wants explained is exactly the one nobody remembered to
	// instrument.
	guard := func(need Capability, write bool, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := adminAuth.Authorized(r, s.clock(), write); err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
				// Denials are audited too, and they are the interesting half: a
				// rejected write is what a credential guess looks like. Reads are
				// not audited — the console polls every few seconds, which would
				// bury the writes that matter.
				s.audit(r, adminAuth, nil)
				return
			}
			// The session verified; now check the account behind it still exists and
			// is enabled. Without this, a disable or a demotion would only take
			// effect at the next login — up to twelve hours later (FR-14.10).
			p, hasPrincipal := adminAuth.SessionPrincipal(r)
			if hasPrincipal {
				if err := s.accountUsable(p); err != nil {
					s.logger().Info("session rejected: account no longer usable",
						"user_id", p.UserID, "err", err)
					writeError(w, http.StatusUnauthorized, "unauthorized",
						"this account is no longer enabled")
					s.audit(r, adminAuth, nil)
					return
				}
				// FR-14.3: an account whose password was never chosen by a person may
				// only change it. The gate is an allowlist of two paths, so a route
				// added later is refused until someone deliberately opens it.
				if s.gateForcedChange(p, r) {
					s.logger().Info("request gated: password change required",
						"user_id", p.UserID, "path", r.URL.Path)
					writeError(w, http.StatusForbidden, "password_change_required",
						forcedChangeRefused)
					s.audit(r, adminAuth, &auditOutcome{status: http.StatusForbidden})
					return
				}
			}
			// Hand the verified principal to the handler. The guard is the only
			// place that authenticates, so a handler that re-derived the principal
			// would be a second implementation of the same check — and the kind
			// that eventually disagrees with the first one about what a token
			// session is. This is also what lets the ownership-aware handlers
			// (FR-14.7) answer "whose keys am I looking at" without the Server
			// having to hold a reference to the auth wiring.
			r = withPrincipal(r, p)
			// The capability check comes after authentication and after the account
			// state check, and before the handler: 403 means "you are who you say you
			// are, you may not do this", which is a different thing from 401 and the
			// console has to tell them apart.
			if !s.hasCapability(p, need) {
				s.refuseCapability(w, r, p, need)
				s.audit(r, adminAuth, &auditOutcome{status: http.StatusForbidden})
				return
			}
			if !write {
				h(w, r)
				return
			}
			started := s.clock()
			rec := &statusRecorder{ResponseWriter: w}
			h(rec, r)
			s.audit(r, adminAuth, &auditOutcome{status: rec.status, started: started})
		}
	}

	// read and write require a capability (FR-14.6). Making it an argument rather
	// than an attribute of the handler means a route that forgets to declare one does
	// not compile — and a route that defaults to "allowed" would be exactly the kind
	// of omission this matrix exists to prevent.
	read := func(need Capability, h http.HandlerFunc) http.HandlerFunc {
		return guard(need, false, h)
	}
	write := func(need Capability, h http.HandlerFunc) http.HandlerFunc {
		return guard(need, true, h)
	}

	// The console probes the session route on every page load to learn whether
	// anyone is signed in. With no session cookie at all, "nobody" is the answer,
	// and answering 401 made the browser log a console error on the login screen —
	// the single line T28 had to whitelist (docs/requirements-20260929.md, T19).
	// So the no-cookie case answers 200 with authenticated:false. A cookie that
	// exists but does not verify still goes through the guard and gets 401: that
	// is a real "your session ended", and the console must act on it.
	//
	// The route stays in the permission matrix and still declares CapSelfService,
	// because the authenticated path is unchanged; only the case where there is
	// nobody to authorize is answered here.
	sessionProbe := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, err := r.Cookie(auth.SessionCookie); err != nil {
				writeJSON(w, http.StatusOK, map[string]any{
					"authenticated": false,
					"capabilities":  []string{},
				})
				return
			}
			h(w, r)
		}
	}

	// The one endpoint a forced-change account may reach (FR-14.3). It is a real
	// route rather than part of the guard, because the guard's job is to decide
	// whether a given request is allowed through, not to invent endpoints.
	mux.HandleFunc("POST "+passwordPath, write(CapSelfService, s.handlePasswordChange(adminAuth)))

	mux.HandleFunc("GET /admin/api/status", read(CapViewPool, s.handleStatus))

	mux.HandleFunc("GET /admin/api/sources", read(CapViewSources, s.handleSourcesList))
	mux.HandleFunc("POST /admin/api/sources", write(CapEditSources, s.handleSourceUpsert))
	mux.HandleFunc("POST /admin/api/sources/delete", write(CapEditSources, s.handleSourceDelete))
	mux.HandleFunc("POST /admin/api/sources/test", write(CapEditSources, s.handleSourceTest))
	mux.HandleFunc("POST /admin/api/sources/discover", write(CapEditSources, s.handleSourceDiscover))
	mux.HandleFunc("GET /admin/api/sources/keys", read(CapViewSources, s.handleSourceKeyStates))

	mux.HandleFunc("GET /admin/api/models", read(CapViewPool, s.handleModelsList))
	mux.HandleFunc("POST /admin/api/models", write(CapEditPool, s.handleModelCreate))
	mux.HandleFunc("POST /admin/api/models/update", write(CapEditPool, s.handleModelUpdate))
	mux.HandleFunc("POST /admin/api/models/delete", write(CapEditPool, s.handleModelDelete))
	mux.HandleFunc("POST /admin/api/models/probe", write(CapEditPool, s.handleModelProbe))
	mux.HandleFunc("GET /admin/api/models/export", read(CapViewPool, s.handleModelsExport))
	mux.HandleFunc("POST /admin/api/models/import", write(CapEditPool, s.handleModelsImport))

	// The audit stream is a read: reading it must not itself generate events.
	// User management (FR-14.9). Declared here with CapManageUser even though the
	// capability is not consulted anywhere else yet — T13's list route is the other
	// half, and having both declared in one place is what stops the vocabulary from
	// drifting between them.
	// Who am I, and what may I do. Declared with CapSelfService, which both roles
	// hold: every signed-in caller needs to render its own interface, and the console
	// gets its answers from here rather than from a role table in JavaScript
	// (FR-14.12). It is a read, so it is not audited — the console polls it. An
	// anonymous caller with no cookie at all is answered by sessionProbe with 200
	// instead of 401; see the comment on that closure.
	mux.HandleFunc("GET /admin/api/session", sessionProbe(read(CapSelfService, s.handleSession)))

	// Reading the directory is a separate capability from changing it: a deployment
	// may well want an operator who can see the accounts and their key counts but
	// cannot mint, disable or delete one. Today only administrators hold both, and
	// the split is kept so granting the read half later is a one-line change rather
	// than a new capability invented under pressure (FR-14.8).
	mux.HandleFunc("GET /admin/api/users", read(CapViewUsers, s.handleUserList))
	mux.HandleFunc("GET /admin/api/users/{id}", read(CapViewUsers, s.handleUserGet))

	mux.HandleFunc("POST /admin/api/users", write(CapManageUser, s.handleUserCreate))
	mux.HandleFunc("PATCH /admin/api/users/{id}", write(CapManageUser, s.handleUserUpdate))
	mux.HandleFunc("POST /admin/api/users/{id}/password", write(CapManageUser, s.handleUserPassword))
	mux.HandleFunc("DELETE /admin/api/users/{id}", write(CapManageUser, s.handleUserDelete))

	mux.HandleFunc("GET /admin/api/events", read(CapViewEvents, s.handleEvents))

	mux.HandleFunc("GET /admin/api/keys", read(CapManageOwnKeys, s.handleKeysList))
	mux.HandleFunc("POST /admin/api/keys", write(CapManageOwnKeys, s.handleKeyCreate))
	mux.HandleFunc("PATCH /admin/api/keys/{id}", write(CapManageOwnKeys, s.handleKeyUpdate))
	// DELETE revokes (disables) and keeps the record; POST .../delete removes it.
	// See handleKeyDelete for why they are not the same endpoint.
	mux.HandleFunc("DELETE /admin/api/keys/{id}", write(CapManageOwnKeys, s.handleKeyRevoke))
	mux.HandleFunc("POST /admin/api/keys/delete", write(CapManageOwnKeys, s.handleKeyDelete))

	// Reading the effective policy is a pool read, so `user` may see it: the matrix
	// gives ordinary accounts the pool, and hiding the weights they are being routed
	// by would only make support harder. Changing them is a separate capability.
	//
	// /policy is the pre-named-policy shape: one policy, plus the deployment-wide
	// breaker and probe sections. /policies is the real list (FR-4.7). The alias is
	// kept because scripts and the old console call it, and because an edit to
	// "auto" is exactly what it does.
	mux.HandleFunc("GET /admin/api/policies", read(CapViewPool, s.handlePoliciesList))
	mux.HandleFunc("POST /admin/api/policies", write(CapEditPolicy, s.handlePolicyCreate))
	mux.HandleFunc("PUT /admin/api/policies/{name}", write(CapEditPolicy, s.handlePolicyUpdate))
	mux.HandleFunc("DELETE /admin/api/policies/{name}", write(CapEditPolicy, s.handlePolicyDelete))
	mux.HandleFunc("GET /admin/api/policy", read(CapViewPool, s.handlePolicyGet))
	mux.HandleFunc("PUT /admin/api/policy", write(CapEditPolicy, s.handlePolicyPut))

	mux.HandleFunc("GET /admin/api/tasks", read(CapViewTasks, s.handleTasks))
	mux.HandleFunc("POST /admin/api/tasks/run", write(CapRunTasks, s.handleTaskRun))

	mux.HandleFunc("GET /admin/api/requests", read(CapViewOwnRequests, s.handleRequestsList))
	mux.HandleFunc("GET /admin/api/requests/{id}", read(CapViewOwnRequests, s.handleRequestGet))

	return mux
}

// --- status ---

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	counts := s.Pool.CountByState()
	byState := make(map[string]int, len(counts))
	for state, n := range counts {
		byState[string(state)] = n
	}

	cfg := s.config()
	sources := make([]map[string]any, 0, len(cfg.Sources))
	for _, src := range cfg.Sources {
		name := src.KeyName()
		view := credential.New(s.Secrets)
		present := 0
		if view.Present(src) {
			present = 1
		}
		missing := name != "" && present == 0
		sources = append(sources, map[string]any{
			"id":             src.ID,
			"name":           src.Name,
			"type":           src.Type,
			"base_url":       src.BaseURL,
			"enabled":        src.IsEnabled(),
			"protocols":      src.EffectiveProtocols(),
			"count_tokens":   src.CountTokens,
			"rpm_limit":      src.RPM,
			"credentials":    present,
			"api_key":        name,
			"missing_secret": missing,
		})
	}
	probeCfg := map[string]any{
		"enabled":                   cfg.Probe.IsEnabled(),
		"daily_l2_limit_per_source": cfg.Probe.Limit(),
		"trust_l1":                  cfg.Probe.TrustL1Enabled(),
		"levels":                    cfg.Probe.Levels,
	}
	onlyFree := cfg.Policy.FreeOnly()
	probeRequired := cfg.Policy.ProbeRequired()

	budgetUsed := map[string]int{}
	for _, src := range cfg.Sources {
		budgetUsed[src.ID] = s.Budget.Used(src.ID, s.clock())
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":        s.Version,
		"uptime_seconds": int(s.clock().Sub(s.Started).Seconds()),
		"pool":           byState,
		"models":         s.Pool.Len(),
		"sources":        sources,
		"source_health":  s.Pool.SourceHealths(),
		"budget_today":   budgetUsed,
		"probe":          probeCfg,
		"policy": map[string]any{
			"only_free":          onlyFree,
			"require_probe_pass": probeRequired,
		},
		"api_keys": s.visibleKeyCount(r),
	})
}

// visibleKeyCount reports how many keys this caller may see.
//
// It is not a cosmetic adjustment: "how many credentials exist in this
// deployment" is exactly the kind of figure the matrix withholds from an ordinary
// account, and it would otherwise leak through the one endpoint every role can
// read.
func (s *Server) visibleKeyCount(r *http.Request) int {
	p, _ := s.sessionPrincipal(r)
	if s.seesEveryKey(p) {
		return s.Keys.Len()
	}
	return len(s.ownKeyIDs(p))
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// decodeJSON reads a bounded JSON body into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(trimSpace(body)) == 0 {
		return errors.New("request body is empty")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}

func trimSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\n' || b[start] == '\r' || b[start] == '\t') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\n' || b[end-1] == '\r' || b[end-1] == '\t') {
		end--
	}
	return b[start:end]
}

// config returns the live configuration.
func (s *Server) config() config.Config {
	if s.GetConfig == nil {
		return config.Default()
	}
	return s.GetConfig()
}

// withConfig applies a mutation through the wiring, which persists it and
// rebuilds the affected subsystems (FR-12.1).
func (s *Server) withConfig(mutate func(*config.Config) error) error {
	if s.UpdateConfig == nil {
		return errConfigReadOnly
	}
	return s.UpdateConfig(mutate)
}

// errConfigReadOnly guards against a partially wired admin server.
var errConfigReadOnly = errors.New("admin: configuration updates are not wired")
