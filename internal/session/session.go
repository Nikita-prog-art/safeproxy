// Package session implements OpenCode Go's per-conversation session header
// policy. The value is an opaque routing-affinity key; it must be stable for
// one conversation and must never be a credential.
package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Nikita-prog-art/safeproxy/internal/payload"
)

// Config is the OpenCode session header policy for one upstream.
type Config struct {
	Enabled            bool
	Header             string
	FromHeaders        []string
	FromCacheKey       string
	Fallback           string
	StripSessionPrefix bool
	NativeHeaders      bool
	MaxLength          int
}

// Resolver applies one Config.
type Resolver struct {
	cfg Config
}

// New builds a Resolver.
func New(cfg Config) *Resolver {
	if cfg.Header == "" {
		cfg.Header = "x-opencode-session"
	}
	if cfg.Fallback == "" {
		cfg.Fallback = "derived"
	}
	if cfg.MaxLength <= 0 {
		cfg.MaxLength = 200
	}
	return &Resolver{cfg: cfg}
}

// Enabled reports whether the resolver should stamp a header.
func (r *Resolver) Enabled() bool { return r.cfg.Enabled }

// Header is the header name to stamp.
func (r *Resolver) Header() string { return r.cfg.Header }

// NativeHeaders reports whether the n-session / n-client pair should be sent.
func (r *Resolver) NativeHeaders() bool { return r.cfg.NativeHeaders }

// Resolve returns the value for this request. It never fails: an unusable
// inbound value is ignored, and the fallback keeps the request routable.
func (r *Resolver) Resolve(header http.Header, probe payload.Probe) string {
	if !r.cfg.Enabled {
		return ""
	}
	for _, name := range r.cfg.FromHeaders {
		if value, ok := sanitize(header.Get(name), r.cfg); ok {
			return value
		}
	}
	if r.cfg.FromCacheKey != "" {
		if value, ok := sanitize(header.Get(r.cfg.FromCacheKey), r.cfg); ok {
			return value
		}
	}
	switch r.cfg.Fallback {
	case "skip":
		return ""
	case "random":
		return "safeproxy-" + randomHex()
	default:
		if seed := probe.Seed(); seed != "" {
			sum := sha256.Sum256([]byte(seed))
			return "safeproxy-" + hex.EncodeToString(sum[:16])
		}
		return "safeproxy-" + randomHex()
	}
}

func sanitize(value string, cfg Config) (string, bool) {
	value = strings.TrimSpace(value)
	if cfg.StripSessionPrefix {
		value = strings.TrimPrefix(value, "session-")
	}
	if value == "" || len(value) > cfg.MaxLength {
		return "", false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return "", false
		}
	}
	return value, true
}

func randomHex() string {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		// crypto/rand failing is effectively fatal for a security tool, but a
		// session id is not a secret; fall back to a deterministic-enough value.
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes[:])
}
