package config

import "slices"

// Clone returns a deep copy of the configuration.
//
// The admin API mutates a candidate configuration and validates it before making
// it live. A plain struct copy is not enough for that: slices and pointers are
// shared, so a rejected edit could still have changed the running config through
// them. Clone is what makes the transaction actually roll back.
//
// It deliberately copies only the mutable containers, not the values: everything
// reachable from Config is a string, number, bool, slice, map or pointer to one of
// those, so this is exhaustive by construction. The test in config_test.go checks
// the containers this file knows about; a new slice on Config or one of its nested
// structs needs a line here.
func (c Config) Clone() Config {
	out := c

	out.Sources = make([]Source, len(c.Sources))
	for i, src := range c.Sources {
		out.Sources[i] = src
		out.Sources[i].APIKeys = cloneStrings(src.APIKeys)
		out.Sources[i].ExtraAPIKeyEnvs = cloneStrings(src.ExtraAPIKeyEnvs)
		out.Sources[i].Protocols = cloneStrings(src.Protocols)
		out.Sources[i].Enabled = cloneBool(src.Enabled)
		if src.ExtraHeaders != nil {
			headers := make(map[string]string, len(src.ExtraHeaders))
			for k, v := range src.ExtraHeaders {
				headers[k] = v
			}
			out.Sources[i].ExtraHeaders = headers
		}
		out.Sources[i].FreeRules.Allowlist = cloneStrings(src.FreeRules.Allowlist)
		out.Sources[i].FreeRules.Denylist = cloneStrings(src.FreeRules.Denylist)
		out.Sources[i].FreeRules.ExcludeIDPatterns = cloneStrings(src.FreeRules.ExcludeIDPatterns)
	}

	out.Probe.Enabled = cloneBool(c.Probe.Enabled)
	out.Probe.DailyL2Limit = cloneInt(c.Probe.DailyL2Limit)
	out.Probe.TrustL1 = cloneBool(c.Probe.TrustL1)
	out.Probe.Levels = cloneStrings(c.Probe.Levels)

	out.Policy = c.Policy.clone()

	out.Policies = make([]NamedPolicy, len(c.Policies))
	for i, np := range c.Policies {
		out.Policies[i] = np
		out.Policies[i].Policy = np.Policy.clone()
	}

	out.Security.RequireClientKey = cloneBool(c.Security.RequireClientKey)
	return out
}

// clone deep-copies one policy's mutable fields. The pointer sections are copied
// by value so two policies never share an object the admin API can replace.
func (p Policy) clone() Policy {
	out := p
	out.OnlyFree = cloneBool(p.OnlyFree)
	out.RequireProbePass = cloneBool(p.RequireProbePass)
	out.RequireTools = cloneBool(p.RequireTools)
	out.RequireVision = cloneBool(p.RequireVision)
	out.Sources = cloneStrings(p.Sources)
	if p.Weights != nil {
		v := *p.Weights
		out.Weights = &v
	}
	if p.Penalties != nil {
		v := *p.Penalties
		out.Penalties = &v
	}
	if p.Breaker != nil {
		v := *p.Breaker
		out.Breaker = &v
	}
	return out
}

func cloneStrings(in []string) []string {
	return slices.Clone(in)
}

func cloneBool(in *bool) *bool {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneInt(in *int) *int {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}
