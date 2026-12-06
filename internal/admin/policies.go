package admin

import (
	"errors"
	"fmt"
	"net/http"

	"llm-freepool/internal/config"
	"llm-freepool/internal/policy"
	"llm-freepool/internal/router"
)

// The routing policies (FR-4.7): one default policy named "auto" plus any number
// of named policies, each of which is also a virtual model name a client can send.
//
// The default policy lives in the config's top-level `policy` object and the rest
// in `policies`; that split is why these handlers treat "auto" specially rather
// than looking it up in one slice. Keeping it that way is what made the feature
// migration-free: every existing config.json already describes auto.

// Errors the handlers map onto their own status codes. A validation failure from
// withConfig stays a generic config_rejected, because it can name any field.
var (
	errUnknownPolicy = errors.New("no such policy")
	errPolicyExists  = errors.New("a policy with that name already exists")
	errDefaultPolicy = errors.New("the default policy cannot be deleted")
	errUnknownCopy   = errors.New("copy_from names an unknown policy")
	errProbeIsGlobal = errors.New("probe is deployment-wide; update it through /admin/api/policies/auto")
)

// policyUpdate is the request shape shared by PUT /policy and PUT /policies/{name}.
//
// Every field is a pointer (or a nil-able slice) because the API follows the
// existing diff semantics: a field that appears is written, an omitted one is left
// alone, and a group (weights, penalties) is replaced wholesale so a term can be
// switched off with 0.
type policyUpdate struct {
	OnlyFree         *bool                   `json:"only_free"`
	RequireProbePass *bool                   `json:"require_probe_pass"`
	MaxAttempts      *int                    `json:"max_attempts"`
	Weights          *config.WeightsConfig   `json:"weights"`
	Penalties        *config.PenaltiesConfig `json:"penalties"`
	Breaker          *config.BreakerConfig   `json:"breaker"`
	RequireTools     *bool                   `json:"require_tools"`
	RequireVision    *bool                   `json:"require_vision"`
	MinContext       *int                    `json:"min_context"`
	Sources          []string                `json:"sources"`
	// Description belongs to a named policy, not to the policy settings; it is
	// here so the editor can rename a policy's blurb in the same save.
	Description *string      `json:"description"`
	Probe       *probeUpdate `json:"probe"`
}

// probeUpdate is the deployment-wide probe section. It is not part of a policy:
// probes run for the whole pool regardless of which policy a request chooses.
type probeUpdate struct {
	Enabled      *bool `json:"enabled"`
	DailyL2Limit *int  `json:"daily_l2_limit_per_source"`
	TrustL1      *bool `json:"trust_l1"`
	Concurrency  *int  `json:"concurrency"`
}

// applyPolicyUpdate copies the request's present fields onto dst. It is shared by
// the default and named handlers so the two cannot drift; only the deployment-wide
// sections (breaker, probe) are handled by the caller, because they do not exist
// per policy.
func applyPolicyUpdate(dst *config.Policy, req policyUpdate) error {
	if req.OnlyFree != nil {
		dst.OnlyFree = req.OnlyFree
	}
	if req.RequireProbePass != nil {
		dst.RequireProbePass = req.RequireProbePass
	}
	if req.MaxAttempts != nil {
		if *req.MaxAttempts < 1 {
			return fmt.Errorf("max_attempts must be at least 1")
		}
		dst.MaxAttempts = *req.MaxAttempts
	}
	if req.Weights != nil {
		dst.Weights = req.Weights
	}
	if req.Penalties != nil {
		dst.Penalties = req.Penalties
	}
	if req.Breaker != nil {
		dst.Breaker = req.Breaker
	}
	if req.RequireTools != nil {
		dst.RequireTools = req.RequireTools
	}
	if req.RequireVision != nil {
		dst.RequireVision = req.RequireVision
	}
	if req.MinContext != nil {
		if *req.MinContext < 0 {
			return fmt.Errorf("min_context cannot be negative")
		}
		dst.MinContext = *req.MinContext
	}
	if req.Sources != nil {
		dst.Sources = req.Sources
	}
	return nil
}

// applyProbeUpdate writes the probe section when the request carried one.
func applyProbeUpdate(dst *config.Probe, req *probeUpdate) {
	if req == nil {
		return
	}
	if req.Enabled != nil {
		dst.Enabled = req.Enabled
	}
	if req.DailyL2Limit != nil {
		dst.DailyL2Limit = req.DailyL2Limit
	}
	if req.TrustL1 != nil {
		dst.TrustL1 = req.TrustL1
	}
	if req.Concurrency != nil {
		dst.Concurrency = *req.Concurrency
	}
}

// policyView renders one policy with its effective values.
//
// Effective matters because the console treats GET as a diff baseline and sends
// back only what changed: showing a zero where the router substitutes a default
// would make the next unrelated save silently overwrite the default with zero.
func policyView(name, description string, builtin bool, p config.Policy) map[string]any {
	sources := p.Sources
	if sources == nil {
		sources = []string{}
	}
	proj := policy.Project(p)
	return map[string]any{
		"name":               name,
		"description":        description,
		"builtin":            builtin,
		"only_free":          boolOr(p.OnlyFree, true),
		"require_probe_pass": boolOr(p.RequireProbePass, true),
		"max_attempts":       p.MaxAttempts,
		"require_tools":      p.ToolsRequired(),
		"require_vision":     p.VisionRequired(),
		"min_context":        p.MinContext,
		"sources":            sources,
		"weights":            proj.WeightsConfig,
		"penalties":          proj.PenaltiesConfig,
	}
}

// policiesView is the GET /admin/api/policies body. Breaker and probe are under
// "global" because they describe the deployment: the breaker state hangs off pool
// entries, and probes run for the whole pool regardless of which policy a request
// chooses.
func policiesView(cfg config.Config) map[string]any {
	list := make([]map[string]any, 0, 1+len(cfg.Policies))
	list = append(list, policyView(router.DefaultPolicyName, router.DefaultPolicyDescription, true, cfg.Policy))
	for _, np := range cfg.Policies {
		list = append(list, policyView(np.Name, np.Description, false, np.Policy))
	}

	probeCfg := cfg.Probe
	return map[string]any{
		"default":  router.DefaultPolicyName,
		"policies": list,
		"global": map[string]any{
			"breaker": policy.Project(cfg.Policy).BreakerConfig,
			"probe": map[string]any{
				"enabled":                   probeCfg.IsEnabled(),
				"daily_l2_limit_per_source": probeCfg.Limit(),
				"trust_l1":                  probeCfg.TrustL1Enabled(),
				"levels":                    probeCfg.Levels,
				"concurrency":               probeCfg.Concurrency,
			},
		},
	}
}

// handlePoliciesList serves GET /admin/api/policies.
func (s *Server) handlePoliciesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, policiesView(s.config()))
}

// handlePolicyCreate serves POST /admin/api/policies.
//
// Creating a policy is deliberately separate from reading its settings: the
// console creates one, then edits it with PUT, which is the same flow the rest of
// the admin API uses.
func (s *Server) handlePolicyCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		CopyFrom    string `json:"copy_from"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if err := config.ValidatePolicyName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_policy_name", err.Error())
		return
	}

	copyFrom := req.CopyFrom
	if copyFrom == "" {
		copyFrom = router.DefaultPolicyName
	}

	err := s.withConfig(func(cfg *config.Config) error {
		for _, np := range cfg.Policies {
			if np.Name == req.Name {
				return errPolicyExists
			}
		}

		policy, err := copyPolicyFrom(cfg, copyFrom)
		if err != nil {
			return err
		}
		cfg.Policies = append(cfg.Policies, config.NamedPolicy{
			Name:        req.Name,
			Description: req.Description,
			Policy:      policy,
		})
		return nil
	})
	if err != nil {
		writePolicyWriteError(w, err)
		return
	}
	s.logger().Info("policy created via admin api", "policy", req.Name, "copy_from", copyFrom)

	// Re-read so the answer carries the effective values (defaults filled), which
	// saves the console a round trip before it renders the editor.
	cfg := s.config()
	for _, np := range cfg.Policies {
		if np.Name == req.Name {
			writeJSON(w, http.StatusCreated, policyView(np.Name, np.Description, false, np.Policy))
			return
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{"name": req.Name})
}

// copyPolicyFrom returns the settings a new policy starts from. "none" means the
// factory defaults, which is what an operator wants when the new policy is meant
// to be stricter than auto rather than a variant of it.
//
// Pointers and slices are deep-copied: the two policies must own their settings,
// or editing one would change the other.
func copyPolicyFrom(cfg *config.Config, name string) (config.Policy, error) {
	var src config.Policy
	switch name {
	case "none":
		src = config.Default().Policy
	case router.DefaultPolicyName:
		src = cfg.Policy
	default:
		found := false
		for _, np := range cfg.Policies {
			if np.Name == name {
				src, found = np.Policy, true
				break
			}
		}
		if !found {
			return config.Policy{}, errUnknownCopy
		}
	}

	out := src
	out.Breaker = nil // deployment-wide; never copied onto a named policy
	if src.Weights != nil {
		w := *src.Weights
		out.Weights = &w
	}
	if src.Penalties != nil {
		p := *src.Penalties
		out.Penalties = &p
	}
	if src.OnlyFree != nil {
		v := *src.OnlyFree
		out.OnlyFree = &v
	}
	if src.RequireProbePass != nil {
		v := *src.RequireProbePass
		out.RequireProbePass = &v
	}
	if src.RequireTools != nil {
		v := *src.RequireTools
		out.RequireTools = &v
	}
	if src.RequireVision != nil {
		v := *src.RequireVision
		out.RequireVision = &v
	}
	if src.Sources != nil {
		out.Sources = append([]string(nil), src.Sources...)
	}
	return out, nil
}

// handlePolicyUpdate serves PUT /admin/api/policies/{name}.
func (s *Server) handlePolicyUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req policyUpdate
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	err := s.withConfig(func(cfg *config.Config) error {
		if name == router.DefaultPolicyName {
			if req.Description != nil {
				return fmt.Errorf("the default policy's description is built in")
			}
			// The breaker and probe are deployment-wide and only the default policy
			// may carry them, so /policies/auto is a complete replacement for the
			// legacy /policy route.
			if err := applyPolicyUpdate(&cfg.Policy, req); err != nil {
				return err
			}
			applyProbeUpdate(&cfg.Probe, req.Probe)
			return nil
		}
		if req.Breaker != nil {
			return fmt.Errorf("breaker is a deployment setting; set it on the default policy instead")
		}
		if req.Probe != nil {
			return errProbeIsGlobal
		}
		for i := range cfg.Policies {
			if cfg.Policies[i].Name != name {
				continue
			}
			if err := applyPolicyUpdate(&cfg.Policies[i].Policy, req); err != nil {
				return err
			}
			if req.Description != nil {
				cfg.Policies[i].Description = *req.Description
			}
			return nil
		}
		return errUnknownPolicy
	})
	if err != nil {
		writePolicyWriteError(w, err)
		return
	}
	s.logger().Info("policy updated via admin api", "policy", name)

	cfg := s.config()
	if name == router.DefaultPolicyName {
		writeJSON(w, http.StatusOK, policyView(name, router.DefaultPolicyDescription, true, cfg.Policy))
		return
	}
	for _, np := range cfg.Policies {
		if np.Name == name {
			writeJSON(w, http.StatusOK, policyView(np.Name, np.Description, false, np.Policy))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePolicyDelete serves DELETE /admin/api/policies/{name}.
//
// Deleting does not reroute the name to auto: a client that still sends it gets
// the ordinary unknown-model answer, which is honest about the name having gone
// away. Silently sending that traffic somewhere else would hide a mistake in a
// client's configuration.
func (s *Server) handlePolicyDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == router.DefaultPolicyName {
		writeError(w, http.StatusBadRequest, "cannot_delete_default", errDefaultPolicy.Error())
		return
	}

	err := s.withConfig(func(cfg *config.Config) error {
		for i := range cfg.Policies {
			if cfg.Policies[i].Name != name {
				continue
			}
			cfg.Policies = append(cfg.Policies[:i], cfg.Policies[i+1:]...)
			return nil
		}
		return errUnknownPolicy
	})
	if err != nil {
		writePolicyWriteError(w, err)
		return
	}
	s.logger().Info("policy deleted via admin api", "policy", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": name})
}

// writePolicyWriteError maps the handlers' sentinel errors onto the documented
// codes. Everything else came from config validation or the state layer, and is a
// rejection rather than a server fault.
func writePolicyWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errUnknownPolicy):
		writeError(w, http.StatusNotFound, "unknown_policy", err.Error())
	case errors.Is(err, errPolicyExists):
		writeError(w, http.StatusBadRequest, "invalid_policy_name", err.Error())
	case errors.Is(err, errUnknownCopy):
		writeError(w, http.StatusBadRequest, "unknown_policy", "copy_from: "+err.Error())
	case errors.Is(err, errProbeIsGlobal):
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "config_rejected", err.Error())
	}
}
