package session

import (
	"net/http"
	"testing"

	"github.com/Nikita-prog-art/safeproxy/internal/payload"
)

func testConfig() Config {
	return Config{
		Enabled:      true,
		Header:       "x-opencode-session",
		FromHeaders:  []string{"x-opencode-session", "x-safeproxy-session", "x-session-id"},
		FromCacheKey: "prompt_cache_key",
		Fallback:     "derived",
		MaxLength:    200,
	}
}

func TestResolvePrecedence(t *testing.T) {
	resolver := New(testConfig())
	header := http.Header{}
	header.Set("x-session-id", "third")
	header.Set("x-safeproxy-session", "second")
	header.Set("x-opencode-session", "first")
	if got := resolver.Resolve(header, payload.Probe{}); got != "first" {
		t.Fatalf("got %q", got)
	}
	header.Del("x-opencode-session")
	if got := resolver.Resolve(header, payload.Probe{}); got != "second" {
		t.Fatalf("got %q", got)
	}
	header.Del("x-safeproxy-session")
	header.Del("x-session-id")
	header.Set("prompt_cache_key", "cache-key")
	if got := resolver.Resolve(header, payload.Probe{}); got != "cache-key" {
		t.Fatalf("got %q", got)
	}
}

func TestResolveRejectsUnsafeValues(t *testing.T) {
	resolver := New(testConfig())
	header := http.Header{}
	header.Set("x-opencode-session", "bad value")
	probe := payload.Probe{Messages: []payload.Message{{Role: "user", Content: []byte(`"hello"`)}}}
	first := resolver.Resolve(header, probe)
	if first == "" || first == "bad value" {
		t.Fatalf("unsafe value accepted: %q", first)
	}
	second := resolver.Resolve(header, probe)
	if first != second {
		t.Fatalf("derived fallback is not stable: %q vs %q", first, second)
	}
}

func TestResolveFallbacks(t *testing.T) {
	cfg := testConfig()
	cfg.Fallback = "skip"
	if got := New(cfg).Resolve(http.Header{}, payload.Probe{}); got != "" {
		t.Fatalf("skip returned %q", got)
	}
	cfg.Fallback = "random"
	a := New(cfg).Resolve(http.Header{}, payload.Probe{})
	b := New(cfg).Resolve(http.Header{}, payload.Probe{})
	if a == "" || a == b {
		t.Fatalf("random fallback = %q, %q", a, b)
	}
}

func TestResolveStripPrefix(t *testing.T) {
	cfg := testConfig()
	cfg.StripSessionPrefix = true
	header := http.Header{}
	header.Set("x-opencode-session", "session-abc")
	if got := New(cfg).Resolve(header, payload.Probe{}); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

func TestDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.Enabled = false
	header := http.Header{}
	header.Set("x-opencode-session", "x")
	if got := New(cfg).Resolve(header, payload.Probe{}); got != "" {
		t.Fatalf("disabled resolver returned %q", got)
	}
}
