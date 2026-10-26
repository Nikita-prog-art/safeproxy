package proxy

import "strings"

// enrichModel merges models.dev metadata into one /v1/models entry. Fields the
// upstream already reports win, because the upstream is authoritative for its
// own ids, names, and limits; the catalogue only fills gaps.
func (p *Proxy) enrichModel(entry map[string]any, provider string) bool {
	if p.catalog == nil || provider == "" {
		return false
	}
	id, _ := entry["id"].(string)
	if id == "" {
		return false
	}
	metadata, ok := p.catalog.Lookup(provider, id)
	if !ok {
		return false
	}
	for key, value := range metadata {
		switch key {
		case "id", "provider":
			// Identity comes from the upstream; provider.api duplicates the
			// configured base URL and would only confuse clients.
			continue
		}
		setIfMissing(entry, key, value)
	}
	if limit, ok := metadata["limit"].(map[string]any); ok {
		if context, ok := wholeNumber(limit["context"]); ok {
			setIfMissing(entry, "context_window", context)
		}
		if output, ok := wholeNumber(limit["output"]); ok {
			setIfMissing(entry, "max_output_tokens", output)
		}
	}
	if modalities, ok := metadata["modalities"].(map[string]any); ok {
		if value, ok := modalities["input"]; ok {
			setIfMissing(entry, "input_modalities", value)
		}
		if value, ok := modalities["output"]; ok {
			setIfMissing(entry, "output_modalities", value)
		}
	}
	return true
}

// catalogProviders returns the distinct models.dev provider ids available for
// the upstreams that served a listing.
func (p *Proxy) catalogProviders(upstreams []string) []string {
	if p.catalog == nil {
		return nil
	}
	out := make([]string, 0, len(upstreams))
	seen := make(map[string]bool, len(upstreams))
	for _, name := range upstreams {
		upstream := p.upstreams[name]
		if upstream == nil || upstream.CatalogProvider == "" {
			continue
		}
		provider := upstream.CatalogProvider
		if seen[provider] || !p.catalog.HasProvider(provider) {
			continue
		}
		seen[provider] = true
		out = append(out, provider)
	}
	return out
}

// setIfMissing fills a field only when the upstream left it absent, null, or
// empty. False and zero remain meaningful upstream values.
func setIfMissing(entry map[string]any, key string, value any) {
	current, exists := entry[key]
	if exists && current != nil {
		if text, isString := current.(string); !isString || strings.TrimSpace(text) != "" {
			return
		}
	}
	entry[key] = value
}

// wholeNumber converts a decoded JSON number into an integer. models.dev uses
// integers for token limits, but encoding/json decodes them as float64.
func wholeNumber(value any) (int64, bool) {
	number, ok := value.(float64)
	if !ok || number <= 0 {
		return 0, false
	}
	return int64(number), true
}
