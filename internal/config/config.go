// Package config defines safeproxy's YAML configuration, its documented
// defaults, and validation. Everything the proxy does with an upstream is
// fixed by this file: clients can never choose a URL, only a configured
// upstream and an endpoint on it.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that YAML decodes from a string such as "60s".
// A bare integer is interpreted as seconds, which keeps the schema pleasant
// for values that are naturally whole seconds.
type Duration time.Duration

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// String implements fmt.Stringer.
func (d Duration) String() string { return time.Duration(d).String() }

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar, got %s", value.Tag)
	}
	if value.Tag == "!!int" {
		var seconds int64
		if err := value.Decode(&seconds); err != nil {
			return err
		}
		*d = Duration(time.Duration(seconds) * time.Second)
		return nil
	}
	var text string
	if err := value.Decode(&text); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", text, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// Config is the complete safeproxy configuration.
type Config struct {
	Listen    Listen              `yaml:"listen"`
	Server    Server              `yaml:"server"`
	Catalog   Catalog             `yaml:"catalog"`
	Log       Log                 `yaml:"log"`
	Upstreams map[string]Upstream `yaml:"upstreams"`
	Routing   Routing             `yaml:"routing"`
}

// Catalog configures model metadata enrichment from models.dev.
type Catalog struct {
	// Enabled fetches the catalogue at startup and periodically. A failed
	// fetch is logged but never prevents the proxy from serving inference.
	Enabled bool `yaml:"enabled"`
	// URL is the models.dev document. Override it to use a mirror.
	URL string `yaml:"url"`
	// Timeout bounds the initial fetch and each refresh.
	Timeout Duration `yaml:"timeout"`
	// RefreshInterval is how often the catalogue is re-fetched. Zero keeps
	// the startup snapshot for the lifetime of the process.
	RefreshInterval Duration `yaml:"refresh_interval"`
}

// Listen controls the inbound HTTP listener.
type Listen struct {
	// Addr is the address passed to net.Listen. The default is loopback-only.
	Addr string `yaml:"addr"`
	// Token, when non-empty, is required as "Authorization: Bearer <token>"
	// (or X-Api-Key) from every non-health client. It protects the proxy's
	// spending power; it is not an upstream credential.
	Token string `yaml:"token"`
	// TokenEnv names an environment variable that supplies Token.
	TokenEnv string `yaml:"token_env"`
	// TLSCert and TLSKey optionally serve HTTPS directly. In Docker, plain
	// HTTP on a private network is normally the right choice.
	TLSCert string `yaml:"tls_cert"`
	TLSKey  string `yaml:"tls_key"`
}

// Server holds transport and resource limits.
type Server struct {
	ReadHeaderTimeout     Duration `yaml:"read_header_timeout"`
	IdleTimeout           Duration `yaml:"idle_timeout"`
	ShutdownTimeout       Duration `yaml:"shutdown_timeout"`
	MaxRequestBytes       int64    `yaml:"max_request_bytes"`
	ResponseHeaderTimeout Duration `yaml:"response_header_timeout"`
	DialTimeout           Duration `yaml:"dial_timeout"`
	TLSHandshakeTimeout   Duration `yaml:"tls_handshake_timeout"`
	IdleConnTimeout       Duration `yaml:"idle_conn_timeout"`
	MaxIdleConns          int      `yaml:"max_idle_conns"`
	MaxIdleConnsPerHost   int      `yaml:"max_idle_conns_per_host"`
	ModelsCacheTTL        Duration `yaml:"models_cache_ttl"`
	AccessLog             bool     `yaml:"access_log"`
	// UseEnvProxy routes upstream requests through HTTP_PROXY, HTTPS_PROXY,
	// and NO_PROXY. For HTTPS upstreams the bearer stays inside TLS, so the
	// proxy sees the host but not the credential.
	UseEnvProxy bool `yaml:"use_env_proxy"`
	// ProxyURL is an explicit proxy and takes precedence over the environment.
	// Supported schemes: http, https, socks5, socks5h. Credentials in the URL
	// are used for Proxy-Authorization and are never logged.
	ProxyURL string `yaml:"proxy_url"`
}

// Log controls structured logging.
type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// Upstream is one provider the proxy can talk to.
type Upstream struct {
	Disabled bool   `yaml:"disabled"`
	BaseURL  string `yaml:"base_url"`
	// ModelsURL overrides the URL used by GET /v1/models. Empty means
	// base_url + "/models".
	ModelsURL string            `yaml:"models_url"`
	Auth      Auth              `yaml:"auth"`
	Headers   map[string]string `yaml:"headers"`
	// CatalogProvider is the models.dev provider id used to enrich this
	// upstream's /v1/models entries. Empty disables enrichment.
	CatalogProvider string `yaml:"catalog_provider"`
	// OrgID is sent as x-opencode-org-id for OpenCode when the live store
	// does not provide one.
	OrgID   string  `yaml:"org_id"`
	Session Session `yaml:"session"`
}

// Auth describes where an upstream bearer token comes from.
type Auth struct {
	// Source is one of: auto, static, env, file, dsh_credentials,
	// opencode_store. "auto" prefers token, then file, then a non-empty env
	// var, then the OpenCode store.
	Source string `yaml:"source"`
	Env    string `yaml:"env"`
	File   string `yaml:"file"`
	Token  string `yaml:"token"`
	// Name is the key under "refs:" for source dsh_credentials.
	Name string `yaml:"name"`
	// Path is the DSH credentials file for source dsh_credentials.
	Path string `yaml:"path"`
	// DB and AuthJSON override OpenCode store discovery.
	DB       string   `yaml:"db"`
	AuthJSON string   `yaml:"auth_json"`
	TTL      Duration `yaml:"ttl"`
}

// Session is the OpenCode per-conversation affinity policy.
type Session struct {
	Enabled bool   `yaml:"enabled"`
	Header  string `yaml:"header"`
	// FromHeaders is the precedence list for inbound session identifiers.
	FromHeaders []string `yaml:"from_headers"`
	// FromCacheKey is an inbound header (normally prompt_cache_key) used when
	// no explicit session header is present.
	FromCacheKey string `yaml:"from_cache_key"`
	// Fallback is derived, random, or skip.
	Fallback string `yaml:"fallback"`
	// StripSessionPrefix removes a leading "session-" before forwarding.
	StripSessionPrefix bool `yaml:"strip_session_prefix"`
	// NativeHeaders also sends n-session / n-client: deepseek-harness.
	NativeHeaders bool `yaml:"native_headers"`
	// MaxLength bounds an accepted inbound value.
	MaxLength int `yaml:"max_length"`
}

// Routing decides which upstream serves a model.
type Routing struct {
	DefaultUpstream string `yaml:"default_upstream"`
	// Models maps an exact model id to an upstream.
	Models map[string]string `yaml:"models"`
	// Prefixes maps "prefix/model" to an upstream; the prefix is stripped
	// before the request reaches that upstream.
	Prefixes map[string]string `yaml:"prefixes"`
	// AllowModels, when non-empty, is the only set of models clients may use.
	// Entries are exact ids or path.Match patterns.
	AllowModels []string `yaml:"allow_models"`
	// DenyModels always wins over AllowModels.
	DenyModels []string `yaml:"deny_models"`
}

// Default returns a fully populated configuration.
func Default() *Config {
	upstreams := defaultUpstreams()
	return &Config{
		Listen: Listen{
			Addr: "127.0.0.1:8787",
		},
		Server: Server{
			ReadHeaderTimeout:     Duration(15 * time.Second),
			IdleTimeout:           Duration(120 * time.Second),
			ShutdownTimeout:       Duration(10 * time.Second),
			MaxRequestBytes:       256 << 20,
			ResponseHeaderTimeout: Duration(120 * time.Second),
			DialTimeout:           Duration(10 * time.Second),
			TLSHandshakeTimeout:   Duration(10 * time.Second),
			IdleConnTimeout:       Duration(90 * time.Second),
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   16,
			ModelsCacheTTL:        Duration(5 * time.Minute),
			AccessLog:             true,
			UseEnvProxy:           true,
		},
		Log: Log{
			Level:  "info",
			Format: "text",
		},
		Catalog: Catalog{
			Enabled:         true,
			URL:             "https://models.dev/api.json",
			Timeout:         Duration(15 * time.Second),
			RefreshInterval: Duration(12 * time.Hour),
		},
		Upstreams: upstreams,
		Routing: Routing{
			DefaultUpstream: "opencode",
			Models: map[string]string{
				"deepseek-chat":     "deepseek",
				"deepseek-reasoner": "deepseek",
				"deepseek-flash":    "deepseek",
				"deepseek-v4-pro":   "deepseek",
			},
			Prefixes: map[string]string{
				"opencode": "opencode",
				"deepseek": "deepseek",
			},
		},
	}
}

func defaultUpstreams() map[string]Upstream {
	return map[string]Upstream{
		"opencode": {
			BaseURL:   "https://opencode.ai/inference/go/openai/v1",
			ModelsURL: "https://opencode.ai/zen/go/v1/models",
			Auth: Auth{
				Source: "auto",
				Env:    "OPENCODE_GO_OAUTH_TOKEN",
				TTL:    Duration(60 * time.Second),
			},
			Headers: map[string]string{
				"x-opencode-client": "cli",
			},
			CatalogProvider: "opencode-go",
			Session: Session{
				Enabled:      true,
				Header:       "x-opencode-session",
				FromHeaders:  []string{"x-opencode-session", "x-safeproxy-session", "x-session-id"},
				FromCacheKey: "prompt_cache_key",
				Fallback:     "derived",
				MaxLength:    200,
			},
		},
		"deepseek": {
			BaseURL: "https://api.deepseek.com",
			Auth: Auth{
				Source: "auto",
				Env:    "DEEPSEEK_API_KEY",
			},
			Headers:         map[string]string{},
			CatalogProvider: "deepseek",
			Session: Session{
				Enabled:   false,
				Header:    "x-opencode-session",
				Fallback:  "derived",
				MaxLength: 200,
			},
		},
	}
}

// UnmarshalYAML decodes the configuration on top of the defaults.
//
// yaml.v3 replaces map values instead of decoding into them, so a user entry
// such as "opencode: {auth: {source: env}}" would otherwise wipe the default
// base URL and headers. Known upstream entries are therefore decoded a second
// time into a copy of their default value; unknown upstreams start empty and
// must carry a base_url.
func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	base := Default()
	type plain Config
	decoded := plain(*base)
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	if decoded.Upstreams == nil {
		decoded.Upstreams = base.Upstreams
	}

	defaults := defaultUpstreams()
	if upstreams := mappingValue(node, "upstreams"); upstreams != nil && upstreams.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(upstreams.Content); i += 2 {
			name := upstreams.Content[i].Value
			def, known := defaults[name]
			if !known {
				// Keep whatever was decoded for a custom upstream.
				continue
			}
			value := def
			if err := upstreams.Content[i+1].Decode(&value); err != nil {
				return fmt.Errorf("upstream %q: %w", name, err)
			}
			decoded.Upstreams[name] = value
		}
	}
	*c = Config(decoded)
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		node = node.Content[0]
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// Load reads path (when non-empty) on top of the defaults, applies environment
// overrides, and validates the result.
func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg.applyEnv()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyEnv() {
	if v := strings.TrimSpace(os.Getenv("SAFEPROXY_LISTEN")); v != "" {
		c.Listen.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("SAFEPROXY_CLIENT_TOKEN")); v != "" {
		c.Listen.Token = v
	}
	if v := strings.TrimSpace(os.Getenv("SAFEPROXY_LOG_LEVEL")); v != "" {
		c.Log.Level = v
	}
	if v := strings.TrimSpace(os.Getenv("SAFEPROXY_LOG_FORMAT")); v != "" {
		c.Log.Format = v
	}
	if c.Listen.Token == "" && c.Listen.TokenEnv != "" {
		c.Listen.Token = strings.TrimSpace(os.Getenv(c.Listen.TokenEnv))
	}
}

// Validate rejects configurations that could turn into an SSRF or a silently
// broken route. It deliberately does not require credentials to be present:
// an unused upstream may legitimately be configured ahead of time.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Listen.Addr) == "" {
		return fmt.Errorf("listen.addr must not be empty")
	}
	if _, _, err := net.SplitHostPort(c.Listen.Addr); err != nil {
		return fmt.Errorf("listen.addr %q: %w", c.Listen.Addr, err)
	}
	if (c.Listen.TLSCert == "") != (c.Listen.TLSKey == "") {
		return fmt.Errorf("listen.tls_cert and listen.tls_key must be set together")
	}
	if strings.ContainsAny(c.Listen.Token, "\r\n") {
		return fmt.Errorf("listen.token must not contain a newline")
	}
	if strings.ContainsAny(c.Catalog.URL, "\r\n") {
		return fmt.Errorf("catalog.url must not contain a newline")
	}
	if c.Server.MaxRequestBytes <= 0 {
		return fmt.Errorf("server.max_request_bytes must be positive")
	}
	if c.Server.ModelsCacheTTL.Std() < 0 {
		return fmt.Errorf("server.models_cache_ttl must not be negative")
	}
	if c.Server.ProxyURL != "" {
		proxyURL, err := url.Parse(c.Server.ProxyURL)
		if err != nil {
			// Do not wrap: a malformed proxy URL may include credentials, and
			// url.Parse's error quotes the input.
			return fmt.Errorf("server.proxy_url is not a valid URL")
		}
		switch proxyURL.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("server.proxy_url must use http, https, socks5, or socks5h")
		}
		if proxyURL.Host == "" {
			return fmt.Errorf("server.proxy_url must include a host")
		}
	}
	if c.Catalog.RefreshInterval.Std() < 0 {
		return fmt.Errorf("catalog.refresh_interval must not be negative")
	}
	if c.Catalog.Enabled {
		if strings.TrimSpace(c.Catalog.URL) == "" {
			return fmt.Errorf("catalog.url must not be empty when catalog.enabled is true")
		}
		catalogURL, err := url.Parse(c.Catalog.URL)
		if err != nil {
			return fmt.Errorf("catalog.url is not a valid URL")
		}
		if catalogURL.Scheme != "http" && catalogURL.Scheme != "https" {
			return fmt.Errorf("catalog.url must use http or https")
		}
		if catalogURL.Host == "" {
			return fmt.Errorf("catalog.url must include a host")
		}
		if catalogURL.User != nil {
			return fmt.Errorf("catalog.url must not contain userinfo")
		}
		if c.Catalog.Timeout.Std() <= 0 {
			return fmt.Errorf("catalog.timeout must be positive when catalog.enabled is true")
		}
	}
	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("log.level must be debug, info, warn, or error")
	}
	switch strings.ToLower(c.Log.Format) {
	case "text", "json":
	default:
		return fmt.Errorf("log.format must be text or json")
	}

	enabled := make(map[string]bool, len(c.Upstreams))
	for name, upstream := range c.Upstreams {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("upstream name must not be empty")
		}
		if upstream.Disabled {
			continue
		}
		if err := validateUpstream(name, upstream); err != nil {
			return err
		}
		enabled[name] = true
	}
	if len(enabled) == 0 {
		return fmt.Errorf("at least one upstream must be enabled")
	}
	if !enabled[c.Routing.DefaultUpstream] {
		return fmt.Errorf("routing.default_upstream %q is not an enabled upstream", c.Routing.DefaultUpstream)
	}
	for model, upstream := range c.Routing.Models {
		if !enabled[upstream] {
			return fmt.Errorf("routing.models[%q] names unknown or disabled upstream %q", model, upstream)
		}
	}
	for prefix, upstream := range c.Routing.Prefixes {
		if strings.TrimSpace(prefix) == "" {
			return fmt.Errorf("routing.prefixes contains an empty prefix")
		}
		if strings.Contains(prefix, "/") {
			return fmt.Errorf("routing.prefixes key %q must not contain a slash", prefix)
		}
		if !enabled[upstream] {
			return fmt.Errorf("routing.prefixes[%q] names unknown or disabled upstream %q", prefix, upstream)
		}
	}
	for _, pattern := range append(append([]string{}, c.Routing.AllowModels...), c.Routing.DenyModels...) {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("routing allow/deny lists must not contain empty patterns")
		}
	}
	return nil
}

func validateUpstream(name string, upstream Upstream) error {
	if strings.TrimSpace(upstream.BaseURL) == "" {
		return fmt.Errorf("upstream %q: base_url must not be empty", name)
	}
	parsed, err := url.Parse(upstream.BaseURL)
	if err != nil {
		return fmt.Errorf("upstream %q: base_url: %w", name, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("upstream %q: base_url must use http or https", name)
	}
	if parsed.Host == "" {
		return fmt.Errorf("upstream %q: base_url must include a host", name)
	}
	if parsed.User != nil {
		return fmt.Errorf("upstream %q: base_url must not contain userinfo; use auth instead", name)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("upstream %q: base_url must not carry a query or fragment", name)
	}
	if upstream.ModelsURL != "" {
		modelsURL, err := url.Parse(upstream.ModelsURL)
		if err != nil {
			return fmt.Errorf("upstream %q: models_url is not a valid URL", name)
		}
		if (modelsURL.Scheme != "http" && modelsURL.Scheme != "https") || modelsURL.Host == "" {
			return fmt.Errorf("upstream %q: models_url must be an absolute http(s) URL", name)
		}
		if modelsURL.User != nil {
			return fmt.Errorf("upstream %q: models_url must not contain userinfo; use auth instead", name)
		}
	}
	if upstream.CatalogProvider != strings.TrimSpace(upstream.CatalogProvider) {
		return fmt.Errorf("upstream %q: catalog_provider must not have leading or trailing whitespace", name)
	}
	if strings.ContainsAny(upstream.CatalogProvider, "\r\n") {
		return fmt.Errorf("upstream %q: catalog_provider must not contain a newline", name)
	}
	switch upstream.Auth.Source {
	case "auto", "", "static", "env", "file", "dsh_credentials", "opencode_store":
	default:
		return fmt.Errorf("upstream %q: unknown auth.source %q", name, upstream.Auth.Source)
	}
	if upstream.Auth.Source == "dsh_credentials" && upstream.Auth.Name == "" {
		return fmt.Errorf("upstream %q: auth.name is required for dsh_credentials", name)
	}
	if upstream.Auth.TTL.Std() < 0 {
		return fmt.Errorf("upstream %q: auth.ttl must not be negative", name)
	}
	for header, value := range upstream.Headers {
		if !validHeaderName(header) {
			return fmt.Errorf("upstream %q: invalid header name %q", name, header)
		}
		lower := strings.ToLower(header)
		switch lower {
		case "authorization", "proxy-authorization", "host", "content-length", "transfer-encoding",
			"connection", "cookie", "x-api-key", "x-request-id", "x-opencode-session",
			"x-opencode-org-id", "n-session", "n-client", "x-forwarded-for", "x-real-ip", "forwarded":
			return fmt.Errorf("upstream %q: header %q is managed by the proxy and cannot be set", name, header)
		}
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("upstream %q: header %q contains a newline", name, header)
		}
	}
	if upstream.Session.Enabled {
		if strings.TrimSpace(upstream.Session.Header) == "" {
			return fmt.Errorf("upstream %q: session.header must not be empty", name)
		}
		if !validHeaderName(upstream.Session.Header) {
			return fmt.Errorf("upstream %q: invalid session.header %q", name, upstream.Session.Header)
		}
		switch upstream.Session.Fallback {
		case "derived", "random", "skip", "":
		default:
			return fmt.Errorf("upstream %q: session.fallback must be derived, random, or skip", name)
		}
		if upstream.Session.MaxLength < 0 {
			return fmt.Errorf("upstream %q: session.max_length must not be negative", name)
		}
		for _, header := range upstream.Session.FromHeaders {
			if !validHeaderName(header) {
				return fmt.Errorf("upstream %q: invalid session.from_headers entry %q", name, header)
			}
		}
		if upstream.Session.FromCacheKey != "" && !validHeaderName(upstream.Session.FromCacheKey) {
			return fmt.Errorf("upstream %q: invalid session.from_cache_key %q", name, upstream.Session.FromCacheKey)
		}
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))) {
			return false
		}
	}
	return true
}

// Warnings returns non-fatal deployment concerns for the startup log.
func (c *Config) Warnings() []string {
	var out []string
	host, _, _ := net.SplitHostPort(c.Listen.Addr)
	if !isLoopbackHost(host) && c.Listen.Token == "" {
		out = append(out, fmt.Sprintf("listening on %s without listen.token: any client that can reach this address can spend upstream credits; keep it on a private Docker network", c.Listen.Addr))
	}
	if !isLoopbackHost(host) && c.Listen.TLSCert == "" && c.Listen.Token != "" {
		out = append(out, "the client token travels over plain HTTP; use a private network or configure TLS")
	}
	if c.Listen.TokenEnv != "" && c.Listen.Token == "" {
		out = append(out, fmt.Sprintf("listen.token_env %q is set but empty: client authentication is disabled", c.Listen.TokenEnv))
	}
	if !c.Server.UseEnvProxy && c.Server.ProxyURL == "" && envProxyConfigured() {
		out = append(out, "use_env_proxy is false: HTTP_PROXY/HTTPS_PROXY are ignored for upstream requests")
	}
	if c.Server.ProxyURL != "" && envProxyConfigured() {
		out = append(out, "server.proxy_url is set: HTTP_PROXY/HTTPS_PROXY are ignored for upstream requests")
	}
	if !c.Catalog.Enabled {
		for name, upstream := range c.Upstreams {
			if !upstream.Disabled && upstream.CatalogProvider != "" {
				out = append(out, fmt.Sprintf("upstream %s: catalog_provider is set but catalog.enabled is false: /v1/models will not be enriched", name))
			}
		}
	}
	for name, upstream := range c.Upstreams {
		if upstream.Disabled {
			continue
		}
		if parsed, err := url.Parse(upstream.BaseURL); err == nil && parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
			out = append(out, fmt.Sprintf("upstream %s uses plain HTTP: its credential will cross the network unencrypted", name))
		}
		if upstream.ModelsURL != "" {
			if parsed, err := url.Parse(upstream.ModelsURL); err == nil && parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
				out = append(out, fmt.Sprintf("upstream %s models_url uses plain HTTP: the credential will cross the network unencrypted", name))
			}
		}
		if upstream.Auth.Source != "auto" && upstream.Auth.Source != "" {
			continue
		}
		if upstream.Auth.Token != "" || upstream.Auth.File != "" || (upstream.Auth.Env != "" && os.Getenv(upstream.Auth.Env) != "") {
			continue
		}
		if name == "opencode" || upstream.Auth.Source == "opencode_store" {
			out = append(out, fmt.Sprintf("upstream %s: no static credential, using the live OpenCode credential store", name))
			continue
		}
		out = append(out, fmt.Sprintf("upstream %s: no credential configured; requests will fail until %s, auth.file, or auth.dsh_credentials is set", name, envLabel(upstream.Auth.Env)))
	}
	return out
}

func envLabel(name string) string {
	if name == "" {
		return "auth.token"
	}
	return name
}

func envProxyConfigured() bool {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
