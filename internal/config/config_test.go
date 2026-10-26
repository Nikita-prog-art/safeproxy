package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Listen.Addr != "127.0.0.1:8787" {
		t.Fatalf("listen addr = %q", cfg.Listen.Addr)
	}
	if cfg.Server.MaxRequestBytes != 256<<20 {
		t.Fatalf("max request bytes = %d", cfg.Server.MaxRequestBytes)
	}
	if !cfg.Server.UseEnvProxy {
		t.Fatal("use_env_proxy should default to true")
	}
	opencode := cfg.Upstreams["opencode"]
	if opencode.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("opencode base = %q", opencode.BaseURL)
	}
	if !opencode.Session.Enabled || opencode.Session.Header != "x-opencode-session" {
		t.Fatalf("opencode session = %+v", opencode.Session)
	}
	if opencode.Auth.TTL.Std() != time.Minute {
		t.Fatalf("opencode auth ttl = %s", opencode.Auth.TTL)
	}
	if got := cfg.Routing.Models["deepseek-flash"]; got != "deepseek" {
		t.Fatalf("deepseek-flash routes to %q", got)
	}
	if !cfg.Catalog.Enabled || cfg.Catalog.URL != "https://models.dev/api.json" {
		t.Fatalf("catalog = %+v", cfg.Catalog)
	}
	if cfg.Catalog.Timeout.Std() != 15*time.Second || cfg.Catalog.RefreshInterval.Std() != 12*time.Hour {
		t.Fatalf("catalog durations = %+v", cfg.Catalog)
	}
	if opencode.CatalogProvider != "opencode-go" {
		t.Fatalf("opencode catalog provider = %q", opencode.CatalogProvider)
	}
	if cfg.Upstreams["deepseek"].CatalogProvider != "deepseek" {
		t.Fatalf("deepseek catalog provider = %q", cfg.Upstreams["deepseek"].CatalogProvider)
	}
}

func TestLoadMergesKnownUpstreamDefaults(t *testing.T) {
	path := writeTemp(t, `
listen:
  addr: "127.0.0.1:9999"
upstreams:
  opencode:
    auth:
      source: env
      env: TEST_OPENCODE_TOKEN
  deepseek:
    auth:
      source: static
      token: test-deepseek
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	opencode := cfg.Upstreams["opencode"]
	if opencode.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Fatalf("default base URL was lost: %q", opencode.BaseURL)
	}
	if opencode.Headers["x-opencode-client"] != "cli" {
		t.Fatalf("default headers were lost: %#v", opencode.Headers)
	}
	if !opencode.Session.Enabled {
		t.Fatalf("default session policy was lost")
	}
	if opencode.Auth.Source != "env" || opencode.Auth.Env != "TEST_OPENCODE_TOKEN" {
		t.Fatalf("auth override = %+v", opencode.Auth)
	}
	if opencode.Auth.TTL.Std() != time.Minute {
		t.Fatalf("default ttl was lost: %s", opencode.Auth.TTL)
	}
	deepseek := cfg.Upstreams["deepseek"]
	if deepseek.BaseURL != "https://api.deepseek.com" {
		t.Fatalf("deepseek base = %q", deepseek.BaseURL)
	}
	if deepseek.Session.Enabled {
		t.Fatalf("deepseek session should stay disabled")
	}
}

func TestLoadDurationsAndRoutingMerge(t *testing.T) {
	path := writeTemp(t, `
server:
  read_header_timeout: 5s
  idle_timeout: 30
routing:
  models:
    my-model: deepseek
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.ReadHeaderTimeout.Std() != 5*time.Second {
		t.Fatalf("read header timeout = %s", cfg.Server.ReadHeaderTimeout)
	}
	if cfg.Server.IdleTimeout.Std() != 30*time.Second {
		t.Fatalf("idle timeout = %s", cfg.Server.IdleTimeout)
	}
	if cfg.Routing.Models["my-model"] != "deepseek" {
		t.Fatalf("custom route missing")
	}
	if cfg.Routing.Models["deepseek-flash"] != "deepseek" {
		t.Fatalf("default route was lost")
	}
}

func TestLoadCustomUpstream(t *testing.T) {
	path := writeTemp(t, `
upstreams:
  custom:
    base_url: "https://example.test/v1"
    auth:
      source: static
      token: t
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Upstreams["custom"].BaseURL != "https://example.test/v1" {
		t.Fatalf("custom upstream = %+v", cfg.Upstreams["custom"])
	}
	if cfg.Upstreams["opencode"].BaseURL == "" {
		t.Fatalf("known upstream defaults disappeared")
	}
}

func TestValidateRejectsUnsafeConfiguration(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"empty listen", func(c *Config) { c.Listen.Addr = "" }, "listen.addr"},
		{"bad listen", func(c *Config) { c.Listen.Addr = "nonsense" }, "listen.addr"},
		{"tls pair", func(c *Config) { c.Listen.TLSCert = "/tmp/cert" }, "tls_cert"},
		{"bad default", func(c *Config) { c.Routing.DefaultUpstream = "nope" }, "default_upstream"},
		{"unknown route", func(c *Config) { c.Routing.Models["x"] = "nope" }, "routing.models"},
		{"bad prefix", func(c *Config) { c.Routing.Prefixes["a/b"] = "deepseek" }, "must not contain a slash"},
		{"empty allow", func(c *Config) { c.Routing.AllowModels = []string{""} }, "empty patterns"},
		{"bad base", func(c *Config) { c.Upstreams["opencode"] = setBase(c.Upstreams["opencode"], "ftp://x") }, "http or https"},
		{"managed header", func(c *Config) {
			u := c.Upstreams["opencode"]
			u.Headers["Authorization"] = "x"
			c.Upstreams["opencode"] = u
		}, "managed by the proxy"},
		{"empty max body", func(c *Config) { c.Server.MaxRequestBytes = 0 }, "max_request_bytes"},
		{"bad proxy scheme", func(c *Config) { c.Server.ProxyURL = "ftp://proxy:21" }, "http, https, socks5, or socks5h"},
		{"bad proxy url", func(c *Config) { c.Server.ProxyURL = "://bad" }, "proxy_url"},
		{"base url userinfo", func(c *Config) {
			u := c.Upstreams["opencode"]
			u.BaseURL = "https://user:pass@example.test/v1"
			c.Upstreams["opencode"] = u
		}, "userinfo"},
		{"bad log level", func(c *Config) { c.Log.Level = "loud" }, "log.level"},
		{"bad auth source", func(c *Config) {
			u := c.Upstreams["opencode"]
			u.Auth.Source = "magic"
			c.Upstreams["opencode"] = u
		}, "auth.source"},
		{"bad catalog scheme", func(c *Config) { c.Catalog.URL = "ftp://models.test/api.json" }, "catalog.url"},
		{"catalog userinfo", func(c *Config) { c.Catalog.URL = "https://user:pass@models.test/api.json" }, "userinfo"},
		{"empty catalog url", func(c *Config) { c.Catalog.URL = "" }, "catalog.url"},
		{"zero catalog timeout", func(c *Config) { c.Catalog.Timeout = 0 }, "catalog.timeout"},
		{"negative catalog refresh", func(c *Config) { c.Catalog.RefreshInterval = Duration(-time.Second) }, "catalog.refresh_interval"},
		{"catalog provider newline", func(c *Config) {
			u := c.Upstreams["opencode"]
			u.CatalogProvider = "opencode\n-go"
			c.Upstreams["opencode"] = u
		}, "catalog_provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func setBase(u Upstream, base string) Upstream {
	u.BaseURL = base
	return u
}

func TestWarnings(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "present")
	cfg := Default()
	cfg.Listen.Addr = "0.0.0.0:8787"
	warnings := cfg.Warnings()
	if len(warnings) == 0 || !strings.Contains(warnings[0], "without listen.token") {
		t.Fatalf("warnings = %#v", warnings)
	}
	cfg.Listen.Addr = "127.0.0.1:8787"
	for _, warning := range cfg.Warnings() {
		if strings.Contains(warning, "without listen.token") {
			t.Fatalf("unexpected loopback warning: %s", warning)
		}
	}
}

func TestProxyURLErrorDoesNotLeakCredentials(t *testing.T) {
	cfg := Default()
	cfg.Server.ProxyURL = "http://user:supersecret@[::bad"
	err := cfg.Validate()
	if err == nil {
		t.Fatal("malformed proxy URL accepted")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("validation error leaks proxy credentials: %v", err)
	}
}

func TestWarningsForDisabledEnvProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	cfg := Default()
	cfg.Listen.Addr = "127.0.0.1:8787"
	cfg.Server.UseEnvProxy = false
	found := false
	for _, warning := range cfg.Warnings() {
		if strings.Contains(warning, "use_env_proxy is false") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %#v", cfg.Warnings())
	}
}

func TestWarningsForDisabledCatalog(t *testing.T) {
	cfg := Default()
	cfg.Listen.Addr = "127.0.0.1:8787"
	cfg.Catalog.Enabled = false
	found := false
	for _, warning := range cfg.Warnings() {
		if strings.Contains(warning, "catalog.enabled is false") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %#v", cfg.Warnings())
	}
}

func TestLoadCatalogConfiguration(t *testing.T) {
	path := writeTemp(t, `
catalog:
  url: "https://mirror.test/api.json"
  refresh_interval: 1h
upstreams:
  opencode:
    catalog_provider: opencode
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Catalog.URL != "https://mirror.test/api.json" || cfg.Catalog.RefreshInterval.Std() != time.Hour {
		t.Fatalf("catalog override = %+v", cfg.Catalog)
	}
	if !cfg.Catalog.Enabled || cfg.Catalog.Timeout.Std() != 15*time.Second {
		t.Fatalf("catalog defaults lost = %+v", cfg.Catalog)
	}
	if cfg.Upstreams["opencode"].CatalogProvider != "opencode" {
		t.Fatalf("catalog provider = %q", cfg.Upstreams["opencode"].CatalogProvider)
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("SAFEPROXY_LISTEN", "127.0.0.1:7777")
	t.Setenv("SAFEPROXY_LOG_LEVEL", "debug")
	t.Setenv("SAFEPROXY_CLIENT_TOKEN", "client-secret")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen.Addr != "127.0.0.1:7777" || cfg.Log.Level != "debug" || cfg.Listen.Token != "client-secret" {
		t.Fatalf("env overrides not applied: %+v %+v", cfg.Listen, cfg.Log)
	}
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
