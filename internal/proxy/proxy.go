// Package proxy is the HTTP front door. It forwards exactly two inference
// shapes to one configured upstream, injects the upstream credential, and
// never exposes that credential to the client.
package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Nikita-prog-art/safeproxy/internal/catalog"
	"github.com/Nikita-prog-art/safeproxy/internal/config"
	"github.com/Nikita-prog-art/safeproxy/internal/credentials"
	"github.com/Nikita-prog-art/safeproxy/internal/payload"
	"github.com/Nikita-prog-art/safeproxy/internal/routing"
	"github.com/Nikita-prog-art/safeproxy/internal/session"
)

// Upstream is one configured provider.
type Upstream struct {
	Name            string
	Base            url.URL
	Models          *url.URL
	Auth            credentials.Provider
	Headers         map[string]string
	CatalogProvider string
	OrgID           string
	Session         *session.Resolver
}

// Proxy is the safeproxy HTTP handler.
type Proxy struct {
	cfg         *config.Config
	log         *slog.Logger
	router      *routing.Router
	upstreams   map[string]*Upstream
	ordered     []string
	prefixOrder []string
	client      *http.Client
	models      *modelsCache
	catalog     *catalog.Catalog
	version     string
	proxyMode   string
}

type requestInfo struct {
	ID       string
	Upstream string
	Model    string
	Session  string
	BytesIn  int64
	Err      string
}

type route struct {
	upstream string
	endpoint string
}

type credentialFailure struct{ err error }

func (e *credentialFailure) Error() string { return e.err.Error() }
func (e *credentialFailure) Unwrap() error { return e.err }

// New builds a Proxy from a validated configuration.
func New(cfg *config.Config, logger *slog.Logger, version string) (*Proxy, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}

	enabled := make([]string, 0, len(cfg.Upstreams))
	for name, upstream := range cfg.Upstreams {
		if !upstream.Disabled {
			enabled = append(enabled, name)
		}
	}
	sort.Strings(enabled)

	router, err := routing.New(cfg.Routing, enabled)
	if err != nil {
		return nil, err
	}

	p := &Proxy{
		cfg:       cfg,
		log:       logger,
		router:    router,
		upstreams: make(map[string]*Upstream, len(enabled)),
		version:   version,
	}

	p.ordered = append(p.ordered, cfg.Routing.DefaultUpstream)
	for _, name := range enabled {
		if name != cfg.Routing.DefaultUpstream {
			p.ordered = append(p.ordered, name)
		}
	}
	p.prefixOrder = append(p.prefixOrder, enabled...)
	sort.SliceStable(p.prefixOrder, func(i, j int) bool {
		if len(p.prefixOrder[i]) != len(p.prefixOrder[j]) {
			return len(p.prefixOrder[i]) > len(p.prefixOrder[j])
		}
		return p.prefixOrder[i] < p.prefixOrder[j]
	})

	for _, name := range enabled {
		upstreamCfg := cfg.Upstreams[name]
		parsed, err := url.Parse(upstreamCfg.BaseURL)
		if err != nil {
			return nil, fmt.Errorf("upstream %s: %w", name, err)
		}
		auth, err := credentials.New(credentials.Options{
			Source:             upstreamCfg.Auth.Source,
			Env:                upstreamCfg.Auth.Env,
			File:               upstreamCfg.Auth.File,
			Token:              upstreamCfg.Auth.Token,
			Name:               upstreamCfg.Auth.Name,
			DSHPath:            upstreamCfg.Auth.Path,
			OpenCodeDB:         upstreamCfg.Auth.DB,
			OpenCodeAuthJSON:   upstreamCfg.Auth.AuthJSON,
			TTL:                upstreamCfg.Auth.TTL.Std(),
			AllowOpenCodeStore: name == "opencode",
		})
		if err != nil {
			return nil, fmt.Errorf("upstream %s: %w", name, err)
		}
		headers := make(map[string]string, len(upstreamCfg.Headers))
		for key, value := range upstreamCfg.Headers {
			headers[key] = value
		}
		var modelsURL *url.URL
		if upstreamCfg.ModelsURL != "" {
			parsedModels, err := url.Parse(upstreamCfg.ModelsURL)
			if err != nil {
				return nil, fmt.Errorf("upstream %s: models_url: %w", name, err)
			}
			modelsURL = parsedModels
		}
		p.upstreams[name] = &Upstream{
			Name:            name,
			Base:            *parsed,
			Models:          modelsURL,
			Auth:            auth,
			Headers:         headers,
			CatalogProvider: upstreamCfg.CatalogProvider,
			OrgID:           upstreamCfg.OrgID,
			Session: session.New(session.Config{
				Enabled:            upstreamCfg.Session.Enabled,
				Header:             upstreamCfg.Session.Header,
				FromHeaders:        upstreamCfg.Session.FromHeaders,
				FromCacheKey:       upstreamCfg.Session.FromCacheKey,
				Fallback:           upstreamCfg.Session.Fallback,
				StripSessionPrefix: upstreamCfg.Session.StripSessionPrefix,
				NativeHeaders:      upstreamCfg.Session.NativeHeaders,
				MaxLength:          upstreamCfg.Session.MaxLength,
			}),
		}
	}

	proxyFunc, proxyMode, err := buildProxy(cfg.Server)
	if err != nil {
		return nil, err
	}
	p.proxyMode = proxyMode

	transport := &http.Transport{
		Proxy: proxyFunc,
		DialContext: (&net.Dialer{
			Timeout:   cfg.Server.DialTimeout.Std(),
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          cfg.Server.MaxIdleConns,
		MaxIdleConnsPerHost:   cfg.Server.MaxIdleConnsPerHost,
		IdleConnTimeout:       cfg.Server.IdleConnTimeout.Std(),
		TLSHandshakeTimeout:   cfg.Server.TLSHandshakeTimeout.Std(),
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: cfg.Server.ResponseHeaderTimeout.Std(),
		DisableCompression:    true,
	}
	p.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	p.models = newModelsCache(cfg.Server.ModelsCacheTTL.Std())
	if cfg.Catalog.Enabled {
		p.catalog = catalog.New(catalog.Options{
			URL:      cfg.Catalog.URL,
			Timeout:  cfg.Catalog.Timeout.Std(),
			Interval: cfg.Catalog.RefreshInterval.Std(),
			Client:   p.client,
			Logger:   logger,
			Version:  version,
		})
	}
	return p, nil
}

// LoadCatalog fetches the models.dev catalogue once. It is used by tests and
// by callers that want the first listing enriched before serving requests.
func (p *Proxy) LoadCatalog(ctx context.Context) error {
	if p.catalog == nil {
		return nil
	}
	return p.catalog.Load(ctx)
}

// StartCatalog loads the catalogue and starts periodic refreshes. The initial
// load blocks for at most the configured catalogue timeout.
func (p *Proxy) StartCatalog(ctx context.Context) error {
	if p.catalog == nil {
		return nil
	}
	return p.catalog.Start(ctx)
}

// CatalogStatus reports the catalogue state for diagnostics.
func (p *Proxy) CatalogStatus() (catalog.Status, bool) {
	if p.catalog == nil {
		return catalog.Status{}, false
	}
	return p.catalog.Status(), true
}

// Close releases idle upstream connections.
func (p *Proxy) Close() {
	if p.catalog != nil {
		p.catalog.Stop()
	}
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
}

// ProxyMode describes the upstream transport without disclosing the proxy URL.
func (p *Proxy) ProxyMode() string { return p.proxyMode }

func buildProxy(server config.Server) (func(*http.Request) (*url.URL, error), string, error) {
	if server.ProxyURL != "" {
		parsed, err := url.Parse(server.ProxyURL)
		if err != nil {
			// A malformed proxy URL may contain credentials; do not quote it.
			return nil, "", fmt.Errorf("server.proxy_url is not a valid URL")
		}
		return http.ProxyURL(parsed), "explicit", nil
	}
	if server.UseEnvProxy {
		return http.ProxyFromEnvironment, "environment", nil
	}
	return nil, "direct", nil
}

// Describe returns a startup summary safe to log.
func (p *Proxy) Describe() []string {
	out := make([]string, 0, len(p.ordered))
	for _, name := range p.ordered {
		upstream := p.upstreams[name]
		models := upstream.Base.String() + "/models"
		if upstream.Models != nil {
			models = upstream.Models.String()
		}
		catalog := "disabled"
		if upstream.CatalogProvider != "" && p.catalog != nil {
			catalog = upstream.CatalogProvider
		}
		out = append(out, fmt.Sprintf("%s -> %s (models: %s; auth: %s; catalog: %s)", name, upstream.Base.String(), models, upstream.Auth.Describe(), catalog))
	}
	return out
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := requestID(r)
	writer := &statusWriter{ResponseWriter: w}
	writer.Header().Set("X-Request-Id", id)
	info := &requestInfo{ID: id}
	p.serve(writer, r, info)
	p.logAccess(r, info, writer, start)
}

func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, info *requestInfo) {
	switch r.URL.Path {
	case "/healthz", "/readyz":
		p.handleHealth(w, r)
		return
	case "/":
		p.handleRoot(w, r)
		return
	}

	if !p.authorized(r) {
		info.Err = "client authentication failed"
		w.Header().Set("WWW-Authenticate", `Bearer realm="safeproxy"`)
		writeAPIError(w, http.StatusUnauthorized, "invalid_api_key", "a valid safeproxy client token is required")
		return
	}

	selected, ok := p.route(r.URL.Path)
	if !ok {
		info.Err = "unknown path"
		writeAPIError(w, http.StatusNotFound, "not_found", "unknown endpoint; use /v1/chat/completions, /v1/responses, or /v1/models")
		return
	}
	info.Upstream = selected.upstream

	if selected.endpoint == "/models" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		p.handleModels(w, r, selected, info)
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	p.handleInference(w, r, selected, info)
}

func (p *Proxy) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (p *Proxy) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	endpoints := []string{"/v1/chat/completions", "/v1/responses", "/v1/models", "/healthz"}
	payload := map[string]any{
		"service":   "safeproxy",
		"version":   p.version,
		"endpoints": endpoints,
	}
	if status, ok := p.CatalogStatus(); ok {
		catalog := map[string]any{
			"loaded":    status.Loaded,
			"providers": status.Providers,
			"models":    status.Models,
		}
		if !status.FetchedAt.IsZero() {
			catalog["fetched_at"] = status.FetchedAt.UTC().Format(time.RFC3339)
		}
		if status.LastError != "" {
			catalog["last_error"] = status.LastError
		}
		payload["catalog"] = catalog
	}
	writeJSON(w, http.StatusOK, payload)
}

func (p *Proxy) authorized(r *http.Request) bool {
	if p.cfg.Listen.Token == "" {
		return true
	}
	provided := bearerToken(r)
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(p.cfg.Listen.Token)) == 1
}

func (p *Proxy) route(path string) (route, bool) {
	forced := ""
	remaining := path
	for _, name := range p.prefixOrder {
		if remaining == "/"+name {
			remaining = ""
			forced = name
			break
		}
		if strings.HasPrefix(remaining, "/"+name+"/") {
			forced = name
			remaining = strings.TrimPrefix(remaining, "/"+name)
			break
		}
	}
	if remaining == "/v1" {
		remaining = "/"
	}
	if strings.HasPrefix(remaining, "/v1/") {
		remaining = strings.TrimPrefix(remaining, "/v1")
	}
	switch remaining {
	case "/chat/completions", "/responses", "/completions", "/models":
		return route{upstream: forced, endpoint: remaining}, true
	default:
		return route{}, false
	}
}

func (p *Proxy) handleInference(w http.ResponseWriter, r *http.Request, selected route, info *requestInfo) {
	maxBytes := p.cfg.Server.MaxRequestBytes
	if r.ContentLength > maxBytes && r.ContentLength > 0 {
		info.Err = "request body exceeds max_request_bytes"
		writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return
	}

	spool, err := ReadSpool(r.Body, maxBytes)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			info.Err = err.Error()
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return
		}
		info.Err = err.Error()
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "could not read the request body")
		return
	}
	defer func() { _ = spool.Close() }()
	info.BytesIn = spool.Size()

	probe, err := readProbe(spool)
	if err != nil {
		info.Err = err.Error()
		writeAPIError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	decision, err := p.router.Resolve(probe.Model, selected.upstream)
	if err != nil {
		info.Err = err.Error()
		var denied *routing.DeniedError
		var notAllowed *routing.NotAllowedError
		if errors.As(err, &denied) || errors.As(err, &notAllowed) {
			writeAPIError(w, http.StatusForbidden, "model_not_allowed", err.Error())
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_model", err.Error())
		return
	}
	info.Upstream = decision.Upstream
	info.Model = decision.Model

	if decision.Model != probe.Model {
		rewritten, rewriteErr := rewriteModel(spool, decision.Model)
		if rewriteErr != nil {
			info.Err = rewriteErr.Error()
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "could not rewrite the model field")
			return
		}
		_ = spool.Close()
		spool = NewSpoolBytes(rewritten)
		info.BytesIn = spool.Size()
	}

	upstream := p.upstreams[decision.Upstream]
	if upstream == nil {
		info.Err = "selected upstream is not configured"
		writeAPIError(w, http.StatusBadGateway, "upstream_not_configured", "selected upstream is not configured")
		return
	}

	sessionValue := ""
	if upstream.Session.Enabled() {
		sessionValue = upstream.Session.Resolve(r.Header, probe)
		info.Session = sessionValue
	}

	response, err := p.sendWithAuthRetry(r.Context(), upstream, selected.endpoint, r, spool, sessionValue, info)
	if err != nil {
		info.Err = err.Error()
		var credentialErr *credentialFailure
		if errors.As(err, &credentialErr) {
			p.log.Warn("upstream credential unavailable", "request_id", info.ID, "upstream", upstream.Name, "error", redactUserinfo(credentialErr.err.Error()))
			writeAPIError(w, http.StatusServiceUnavailable, "upstream_auth_unavailable", "the upstream credential is unavailable; check safeproxy logs")
			return
		}
		p.log.Warn("upstream request failed", "request_id", info.ID, "upstream", upstream.Name, "error", redactUserinfo(err.Error()))
		status := http.StatusBadGateway
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			status = http.StatusGatewayTimeout
		}
		writeAPIError(w, status, "upstream_unavailable", "the upstream request failed")
		return
	}
	p.relay(w, response, info)
}

func readProbe(spool *Spool) (payload.Probe, error) {
	reader, err := spool.Open()
	if err != nil {
		return payload.Probe{}, err
	}
	defer reader.Close()
	return payload.ReadSized(reader, spool.Size())
}

func rewriteModel(spool *Spool, model string) ([]byte, error) {
	reader, err := spool.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return payload.RewriteModel(data, model)
}

func (p *Proxy) sendWithAuthRetry(ctx context.Context, upstream *Upstream, endpoint string, clientRequest *http.Request, spool *Spool, sessionValue string, info *requestInfo) (*http.Response, error) {
	credential, err := upstream.Auth.Get(ctx)
	if err != nil {
		return nil, &credentialFailure{err: err}
	}
	response, err := p.send(ctx, upstream, endpoint, clientRequest, spool, credential, sessionValue, info)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized || !upstream.Auth.Refreshable() {
		return response, nil
	}

	upstream.Auth.Invalidate()
	refreshed, refreshErr := upstream.Auth.Get(ctx)
	if refreshErr != nil {
		p.log.Warn("credential refresh after 401 failed", "request_id", info.ID, "upstream", upstream.Name, "error", redactUserinfo(refreshErr.Error()))
		return response, nil
	}
	if refreshed.Bearer == credential.Bearer {
		return response, nil
	}

	originalStatus := response.StatusCode
	originalStatusText := response.Status
	originalHeaders := response.Header.Clone()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if readErr != nil {
		body = nil
	}

	p.log.Info("retrying upstream request after 401 with the refreshed credential", "request_id", info.ID, "upstream", upstream.Name)
	retried, retryErr := p.send(ctx, upstream, endpoint, clientRequest, spool, refreshed, sessionValue, info)
	if retryErr != nil {
		p.log.Warn("retry after 401 failed", "request_id", info.ID, "upstream", upstream.Name, "error", redactUserinfo(retryErr.Error()))
		return rebuiltResponse(originalStatus, originalStatusText, originalHeaders, body), nil
	}
	return retried, nil
}

func (p *Proxy) send(ctx context.Context, upstream *Upstream, endpoint string, clientRequest *http.Request, spool *Spool, credential credentials.Credential, sessionValue string, info *requestInfo) (*http.Response, error) {
	reader, err := spool.Open()
	if err != nil {
		return nil, err
	}
	target := upstream.Base
	target.Path = joinPath(target.Path, endpoint)
	target.RawPath = ""
	target.RawQuery = joinQuery(target.RawQuery, clientRequest.URL.RawQuery)

	request, err := http.NewRequestWithContext(ctx, clientRequest.Method, target.String(), reader)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	request.ContentLength = spool.Size()
	request.GetBody = func() (io.ReadCloser, error) { return spool.Open() }

	copyRequestHeaders(request.Header, clientRequest.Header)
	if request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if request.Header.Get("User-Agent") == "" {
		request.Header.Set("User-Agent", "safeproxy/"+p.version)
	}
	request.Header.Set("Authorization", "Bearer "+credential.Bearer)
	for name, value := range upstream.Headers {
		request.Header.Set(name, value)
	}
	if credential.OrgID != "" {
		request.Header.Set("x-opencode-org-id", credential.OrgID)
	} else if upstream.OrgID != "" {
		request.Header.Set("x-opencode-org-id", upstream.OrgID)
	}
	if sessionValue != "" {
		request.Header.Set(upstream.Session.Header(), sessionValue)
		if upstream.Session.NativeHeaders() {
			request.Header.Set("n-session", sessionValue)
			request.Header.Set("n-client", "deepseek-harness")
		}
	}
	request.Header.Set("X-Request-Id", info.ID)
	request.Host = target.Host

	return p.client.Do(request)
}

func rebuiltResponse(status int, statusText string, headers http.Header, body []byte) *http.Response {
	if statusText == "" {
		statusText = fmt.Sprintf("%d %s", status, http.StatusText(status))
	}
	return &http.Response{
		StatusCode:    status,
		Status:        statusText,
		Header:        headers,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func (p *Proxy) relay(w http.ResponseWriter, response *http.Response, info *requestInfo) {
	if response.Body == nil {
		response.Body = http.NoBody
	}
	defer func() { _ = response.Body.Close() }()

	copyResponseHeaders(w.Header(), response.Header)
	w.Header().Set("X-Request-Id", info.ID)
	if info.Upstream != "" {
		w.Header().Set("X-Safeproxy-Upstream", info.Upstream)
	}
	w.WriteHeader(response.StatusCode)

	flusher, _ := w.(http.Flusher)
	if _, err := io.Copy(flushWriter{w: w, f: flusher}, response.Body); err != nil && !errors.Is(err, context.Canceled) {
		p.log.Debug("response copy ended early", "request_id", info.ID, "error", redactUserinfo(err.Error()))
	}
}

func (p *Proxy) logAccess(r *http.Request, info *requestInfo, writer *statusWriter, start time.Time) {
	if !p.cfg.Server.AccessLog {
		return
	}
	if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
		return
	}
	attributes := []any{
		"request_id", info.ID,
		"method", r.Method,
		"path", r.URL.Path,
		"status", writer.Status(),
		"duration_ms", time.Since(start).Milliseconds(),
		"bytes_in", info.BytesIn,
		"bytes_out", writer.bytes,
		"remote", remoteHost(r.RemoteAddr),
	}
	if info.Upstream != "" {
		attributes = append(attributes, "upstream", info.Upstream)
	}
	if info.Model != "" {
		attributes = append(attributes, "model", logValue(info.Model, 256))
	}
	if info.Session != "" {
		attributes = append(attributes, "session", logValue(info.Session, 256))
	}
	if info.Err != "" {
		attributes = append(attributes, "error", logValue(redactUserinfo(info.Err), 1024))
	}
	level := slog.LevelInfo
	if writer.Status() >= http.StatusInternalServerError {
		level = slog.LevelWarn
	}
	p.log.Log(r.Context(), level, "request", attributes...)
}

func logValue(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

func remoteHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}
