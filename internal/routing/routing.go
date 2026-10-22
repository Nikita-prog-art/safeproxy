// Package routing maps a requested model id to one configured upstream and
// optionally strips a provider prefix from the model name.
package routing

import (
	"fmt"
	"path"
	"strings"

	"github.com/Nikita-prog-art/safeproxy/internal/config"
)

// Decision is the upstream and model the proxy will use.
type Decision struct {
	Upstream string
	Model    string
	// OriginalModel is what the client sent, for logs.
	OriginalModel string
}

// Router applies the configured model policy.
type Router struct {
	defaultUpstream string
	models          map[string]string
	prefixes        map[string]string
	allow           []string
	deny            []string
	enabled         map[string]bool
}

// New builds a Router. cfg is expected to have passed config.Validate.
func New(cfg config.Routing, enabled []string) (*Router, error) {
	known := make(map[string]bool, len(enabled))
	for _, name := range enabled {
		known[name] = true
	}
	if !known[cfg.DefaultUpstream] {
		return nil, fmt.Errorf("default upstream %q is not enabled", cfg.DefaultUpstream)
	}
	for _, pattern := range append(append([]string{}, cfg.AllowModels...), cfg.DenyModels...) {
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, fmt.Errorf("invalid model pattern %q: %w", pattern, err)
		}
	}
	r := &Router{
		defaultUpstream: cfg.DefaultUpstream,
		models:          copyMap(cfg.Models),
		prefixes:        copyMap(cfg.Prefixes),
		allow:           append([]string{}, cfg.AllowModels...),
		deny:            append([]string{}, cfg.DenyModels...),
		enabled:         known,
	}
	return r, nil
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// Resolve maps model to an upstream. forced is a path-prefix selection such as
// /opencode/v1/...; it wins over model routing.
func (r *Router) Resolve(model, forced string) (Decision, error) {
	original := strings.TrimSpace(model)
	if original == "" {
		return Decision{}, fmt.Errorf("model is required")
	}
	model = original
	upstream := ""

	if forced != "" {
		if !r.enabled[forced] {
			return Decision{}, fmt.Errorf("upstream %q is not enabled", forced)
		}
		upstream = forced
		if rest, ok := strings.CutPrefix(model, forced+"/"); ok {
			if rest == "" {
				return Decision{}, fmt.Errorf("model is required after the %q prefix", forced)
			}
			model = rest
		}
	} else if mapped, ok := r.models[model]; ok {
		upstream = mapped
	} else if prefix, rest, ok := strings.Cut(model, "/"); ok {
		if mapped, known := r.prefixes[prefix]; known {
			if rest == "" {
				return Decision{}, fmt.Errorf("model is required after the %q prefix", prefix)
			}
			upstream = mapped
			model = rest
		}
	}
	if upstream == "" {
		upstream = r.defaultUpstream
	}
	if !r.enabled[upstream] {
		return Decision{}, fmt.Errorf("routing selected disabled upstream %q", upstream)
	}
	if err := r.checkModel(model); err != nil {
		return Decision{}, err
	}
	return Decision{Upstream: upstream, Model: model, OriginalModel: original}, nil
}

// Allows reports whether the model policy permits model. It is used to filter
// upstream /models listings.
func (r *Router) Allows(model string) bool { return r.checkModel(model) == nil }

func (r *Router) checkModel(model string) error {
	for _, pattern := range r.deny {
		if matched, _ := path.Match(pattern, model); matched {
			return &DeniedError{Model: model, Pattern: pattern}
		}
	}
	if len(r.allow) == 0 {
		return nil
	}
	for _, pattern := range r.allow {
		if matched, _ := path.Match(pattern, model); matched {
			return nil
		}
	}
	return &NotAllowedError{Model: model}
}

// DeniedError means the model matched routing.deny_models.
type DeniedError struct {
	Model   string
	Pattern string
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("model %q is denied by pattern %q", e.Model, e.Pattern)
}

// NotAllowedError means the model was not in routing.allow_models.
type NotAllowedError struct{ Model string }

func (e *NotAllowedError) Error() string {
	return fmt.Sprintf("model %q is not in routing.allow_models", e.Model)
}
