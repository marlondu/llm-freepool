package admin

import (
	"errors"
	"fmt"
	"strings"

	"llm-freepool/internal/config"
)

// errUnknownSource marks a delete of a source id that is not in the live
// configuration, so the handler can answer 404 rather than a generic failure.
var errUnknownSource = errors.New("unknown source")

// upsertSource is the single mutation seam for a source: the config row and the
// credential lifecycle change together, and every caller (the console source
// form, model create with a base_url) goes through it.
//
// Omitted fields keep their current value on update: an empty api_key keeps the
// stored credential name, nil free_rules / protocols / extra_headers keep the
// configured ones, and nil enabled / count_tokens keep the stored flags. A
// create with no prior row uses the defaults (openai-compatible, name = id).
func (s *Server) upsertSource(req sourceRequest) error {
	if req.ID == "" {
		return fmt.Errorf("field 'id' is required")
	}
	if req.BaseURL == "" {
		return fmt.Errorf("base_url is required")
	}
	return s.withConfig(func(cfg *config.Config) error {
		var existing *config.Source
		for i := range cfg.Sources {
			if cfg.Sources[i].ID == req.ID {
				existing = &cfg.Sources[i]
				break
			}
		}

		// The credential name is not a secret: api_key names it in the store.
		// Empty means "keep whatever this source already uses", and only a
		// source with no name at all falls back to its id (the setkey default).
		name := req.APIKey
		if name == "" && existing != nil {
			name = existing.KeyName()
		}

		typ := req.Type
		if typ == "" {
			if existing != nil {
				typ = existing.Type
			} else {
				typ = config.TypeOpenAICompat
			}
		}
		display := req.Name
		if display == "" {
			if existing != nil {
				display = existing.Name
			} else {
				display = req.ID
			}
		}

		src := config.Source{
			ID: req.ID, Name: display, Type: typ,
			BaseURL:      strings.TrimRight(req.BaseURL, "/"),
			APIKey:       name,
			ExtraHeaders: req.ExtraHeaders,
			RPM:          req.RPM, Weight: req.Weight,
			Protocols:   req.Protocols,
			Enabled:     req.Enabled,
			CountTokens: req.CountTokens != nil && *req.CountTokens,
		}

		// The credential goes to the encrypted store, never to the config file.
		// An empty value means "leave the stored one alone", which is what the
		// console sends when the operator edits another field.
		if req.APIKeyValue != "" {
			if s.Secrets == nil {
				return fmt.Errorf("credential store is not available")
			}
			if name == "" {
				name = req.ID
				src.APIKey = name
			}
			if err := s.Secrets.Set(name, req.APIKeyValue); err != nil {
				return fmt.Errorf("store credential: %w", err)
			}
		}

		if req.FreeRules != nil {
			src.FreeRules = *req.FreeRules
		} else if existing != nil {
			src.FreeRules = existing.FreeRules
		}

		if existing != nil {
			if src.Enabled == nil {
				src.Enabled = existing.Enabled
			}
			if req.CountTokens == nil {
				src.CountTokens = existing.CountTokens
			}
			if req.Protocols == nil {
				src.Protocols = existing.Protocols
			}
			if req.ExtraHeaders == nil {
				src.ExtraHeaders = existing.ExtraHeaders
			}
			*existing = src
			if s.Pool != nil {
				s.Pool.SetSourceEnabled(req.ID, src.IsEnabled())
			}
			s.logger().Info("source upserted via admin api", "source", req.ID)
			return nil
		}

		cfg.Sources = append(cfg.Sources, src)
		if s.Pool != nil {
			s.Pool.SetSourceEnabled(req.ID, src.IsEnabled())
		}
		s.logger().Info("source upserted via admin api", "source", req.ID)
		return nil
	})
}

// deleteSource removes the config row, the pool entries and the stored
// credential. The credential is deleted only after the config change commits,
// so a failed config write never leaves a source without its key.
func (s *Server) deleteSource(id string) (modelsRemoved int, err error) {
	var name string
	err = s.withConfig(func(cfg *config.Config) error {
		for i, src := range cfg.Sources {
			if src.ID == id {
				name = src.KeyName()
				cfg.Sources = append(cfg.Sources[:i], cfg.Sources[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("%w %q", errUnknownSource, id)
	})
	if err != nil {
		return 0, err
	}
	if s.Pool != nil {
		modelsRemoved = s.Pool.RemoveSource(id)
	}
	if name != "" && s.Secrets != nil {
		if err := s.Secrets.Delete(name); err != nil {
			return modelsRemoved, fmt.Errorf("delete credential: %w", err)
		}
	}
	s.logger().Info("source deleted via admin api", "source", id, "models_removed", modelsRemoved)
	return modelsRemoved, nil
}
