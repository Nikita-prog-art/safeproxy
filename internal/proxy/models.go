package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type modelsCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]modelsCacheEntry
}

type modelsCacheEntry struct {
	expires   time.Time
	body      []byte
	upstreams []string
}

func newModelsCache(ttl time.Duration) *modelsCache {
	return &modelsCache{ttl: ttl, entries: make(map[string]modelsCacheEntry)}
}

func (c *modelsCache) get(key string) ([]byte, []string, bool) {
	if c.ttl <= 0 {
		return nil, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expires) {
		if ok {
			delete(c.entries, key)
		}
		return nil, nil, false
	}
	return entry.body, entry.upstreams, true
}

func (c *modelsCache) put(key string, body []byte, upstreams []string) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.entries[key] = modelsCacheEntry{
		expires:   time.Now().Add(c.ttl),
		body:      append([]byte(nil), body...),
		upstreams: append([]string(nil), upstreams...),
	}
	c.mu.Unlock()
}

func (p *Proxy) handleModels(w http.ResponseWriter, r *http.Request, selected route, info *requestInfo) {
	key := selected.upstream
	if body, upstreams, ok := p.models.get(key); ok {
		info.Upstream = selected.upstream
		w.Header().Set("Content-Type", "application/json")
		if len(upstreams) > 0 {
			w.Header().Set("X-Safeproxy-Upstreams", strings.Join(upstreams, ","))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	names := p.ordered
	if selected.upstream != "" {
		names = []string{selected.upstream}
	}

	type mergedModel struct {
		raw      json.RawMessage
		upstream string
	}
	order := make([]string, 0, 32)
	byID := make(map[string]mergedModel)
	used := make([]string, 0, len(names))
	var failures []string

	for _, name := range names {
		upstream := p.upstreams[name]
		entries, err := p.fetchModels(r.Context(), upstream)
		if err != nil {
			failures = append(failures, name+": "+redactUserinfo(err.Error()))
			p.log.Warn("model listing failed", "request_id", info.ID, "upstream", name, "error", redactUserinfo(err.Error()))
			continue
		}
		used = append(used, name)
		for _, raw := range entries {
			var entry map[string]any
			if err := json.Unmarshal(raw, &entry); err != nil {
				continue
			}
			id, _ := entry["id"].(string)
			if id == "" || !p.router.Allows(id) {
				continue
			}
			if _, hasOwner := entry["owned_by"]; !hasOwner {
				entry["owned_by"] = name
			}
			encoded, err := json.Marshal(entry)
			if err != nil {
				continue
			}
			if existing, duplicate := byID[id]; duplicate {
				// If the bare model routes to this upstream, prefer this
				// entry; otherwise keep the first one.
				if decision, err := p.router.Resolve(id, ""); err == nil && decision.Upstream == name && existing.upstream != name {
					byID[id] = mergedModel{raw: encoded, upstream: name}
				}
				continue
			}
			byID[id] = mergedModel{raw: encoded, upstream: name}
			order = append(order, id)
		}
	}

	if len(used) == 0 {
		message := "could not list models from any upstream"
		if len(failures) > 0 {
			info.Err = strings.Join(failures, "; ")
		} else {
			info.Err = message
		}
		writeAPIError(w, http.StatusBadGateway, "upstream_unavailable", message)
		return
	}

	merged := make([]json.RawMessage, 0, len(order))
	for _, id := range order {
		merged = append(merged, byID[id].raw)
	}
	body, err := json.Marshal(map[string]any{
		"object": "list",
		"data":   merged,
	})
	if err != nil {
		info.Err = err.Error()
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "could not encode the model list")
		return
	}
	p.models.put(key, body, used)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Safeproxy-Upstreams", strings.Join(used, ","))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (p *Proxy) fetchModels(ctx context.Context, upstream *Upstream) ([]json.RawMessage, error) {
	credential, err := upstream.Auth.Get(ctx)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	target := upstream.Base
	if upstream.Models != nil {
		target = *upstream.Models
	} else {
		target.Path = joinPath(target.Path, "/models")
		target.RawPath = ""
		target.RawQuery = ""
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	for name, value := range upstream.Headers {
		request.Header.Set(name, value)
	}
	request.Header.Set("Authorization", "Bearer "+credential.Bearer)
	if credential.OrgID != "" {
		request.Header.Set("x-opencode-org-id", credential.OrgID)
	} else if upstream.OrgID != "" {
		request.Header.Set("x-opencode-org-id", upstream.OrgID)
	}
	if upstream.Session.Enabled() {
		request.Header.Set(upstream.Session.Header(), "safeproxy-models")
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "safeproxy/"+p.version)
	request.Host = target.Host

	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errBodyTooLargeForModels
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &upstreamStatusError{Code: response.StatusCode}
	}

	var object struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &object); err == nil && object.Data != nil {
		return object.Data, nil
	}
	var array []json.RawMessage
	if err := json.Unmarshal(body, &array); err == nil {
		return array, nil
	}
	return nil, &upstreamStatusError{Code: response.StatusCode}
}

var errBodyTooLargeForModels = &modelsBodyError{}

type modelsBodyError struct{}

func (e *modelsBodyError) Error() string { return "model list exceeds 8 MiB" }

type upstreamStatusError struct {
	Code int
}

func (e *upstreamStatusError) Error() string {
	return "upstream returned status " + http.StatusText(e.Code)
}
