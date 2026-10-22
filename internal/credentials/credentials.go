// Package credentials resolves upstream bearer tokens. It is the only package
// that ever sees a secret; the proxy and its logs receive a Credential value
// and never log the bearer.
package credentials

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Credential is one upstream authentication material.
type Credential struct {
	// Bearer is sent as "Authorization: Bearer <Bearer>".
	Bearer string
	// OrgID is an optional OpenCode organization id.
	OrgID string
	// Expires is the zero time when the source does not publish one.
	Expires time.Time
	// Source is a short, non-secret description for debug logs.
	Source string
}

// Provider returns the current credential for one upstream.
type Provider interface {
	Get(ctx context.Context) (Credential, error)
	Invalidate()
	// Refreshable reports whether Invalidate + Get can produce a different
	// token. Only refreshable providers are retried after a 401.
	Refreshable() bool
	// Describe names the credential source without disclosing the token.
	Describe() string
}

// Options is the flattened credential configuration for one upstream.
type Options struct {
	Source  string
	Env     string
	File    string
	Token   string
	Name    string
	DSHPath string
	// OpenCodeDB and OpenCodeAuthJSON override store discovery.
	OpenCodeDB       string
	OpenCodeAuthJSON string
	TTL              time.Duration
	// AllowOpenCodeStore enables the live store for source=auto.
	AllowOpenCodeStore bool
	// LookupEnv, HomeDir, and Now are test seams.
	LookupEnv func(string) (string, bool)
	HomeDir   func() (string, error)
	Now       func() time.Time
}

func (o *Options) normalize() {
	if o.Source == "" {
		o.Source = "auto"
	}
	o.Source = strings.ToLower(strings.TrimSpace(o.Source))
	if o.LookupEnv == nil {
		o.LookupEnv = os.LookupEnv
	}
	if o.HomeDir == nil {
		o.HomeDir = os.UserHomeDir
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// New builds a Provider. Explicit misconfiguration (an unreadable file, an
// explicit env var that is empty) fails at startup; source=auto with nothing
// configured yields a provider that fails per request, so an unused upstream
// cannot prevent the proxy from starting.
func New(opts Options) (Provider, error) {
	opts.normalize()
	switch opts.Source {
	case "static":
		if strings.TrimSpace(opts.Token) == "" {
			return nil, fmt.Errorf("auth.source=static requires auth.token")
		}
		return &staticProvider{token: strings.TrimSpace(opts.Token)}, nil
	case "env":
		if opts.Env == "" {
			return nil, fmt.Errorf("auth.source=env requires auth.env")
		}
		if strings.TrimSpace(lookup(opts, opts.Env)) == "" {
			return nil, fmt.Errorf("auth.source=env: environment variable %s is empty", opts.Env)
		}
		return &envProvider{name: opts.Env}, nil
	case "file":
		if opts.File == "" {
			return nil, fmt.Errorf("auth.source=file requires auth.file")
		}
		if err := requireReadable(opts.File); err != nil {
			return nil, err
		}
		return newFileProvider(opts.File), nil
	case "dsh_credentials":
		if opts.Name == "" {
			return nil, fmt.Errorf("auth.source=dsh_credentials requires auth.name")
		}
		path := opts.DSHPath
		if path == "" {
			home, err := opts.HomeDir()
			if err != nil {
				return nil, fmt.Errorf("resolve home directory: %w", err)
			}
			path = home + "/.dsh/.credentials.yaml"
		}
		if err := requireReadable(path); err != nil {
			return nil, err
		}
		provider := newDSHProvider(path, opts.Name)
		if _, err := provider.read(); err != nil {
			return nil, err
		}
		return provider, nil
	case "opencode_store":
		return newOpenCodeStoreProvider(opts), nil
	case "auto":
		return newAutoProvider(opts)
	default:
		return nil, fmt.Errorf("unknown auth.source %q", opts.Source)
	}
}

func newAutoProvider(opts Options) (Provider, error) {
	if strings.TrimSpace(opts.Token) != "" {
		return &staticProvider{token: strings.TrimSpace(opts.Token)}, nil
	}
	if opts.File != "" {
		if err := requireReadable(opts.File); err != nil {
			return nil, err
		}
		return newFileProvider(opts.File), nil
	}
	if opts.Env != "" && strings.TrimSpace(lookup(opts, opts.Env)) != "" {
		return &envProvider{name: opts.Env}, nil
	}
	if opts.AllowOpenCodeStore {
		return newOpenCodeStoreProvider(opts), nil
	}
	return &missingProvider{env: opts.Env}, nil
}

func lookup(opts Options, name string) string {
	value, _ := opts.LookupEnv(name)
	return value
}

func requireReadable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("credential file %s: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("credential file %s is a directory", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("credential file %s: %w", path, err)
	}
	return file.Close()
}

// staticProvider serves a token from the configuration.
type staticProvider struct{ token string }

func (p *staticProvider) Get(context.Context) (Credential, error) {
	return Credential{Bearer: p.token, Source: "static"}, nil
}
func (p *staticProvider) Invalidate()       {}
func (p *staticProvider) Refreshable() bool { return false }
func (p *staticProvider) Describe() string  { return "static" }

// envProvider reads a token from an environment variable.
type envProvider struct{ name string }

func (p *envProvider) Get(context.Context) (Credential, error) {
	token := strings.TrimSpace(os.Getenv(p.name))
	if token == "" {
		return Credential{}, fmt.Errorf("environment variable %s is empty", p.name)
	}
	return Credential{Bearer: token, Source: "env:" + p.name}, nil
}
func (p *envProvider) Invalidate()       {}
func (p *envProvider) Refreshable() bool { return false }
func (p *envProvider) Describe() string  { return "env:" + p.name }

// fileProvider reads a token from a file and follows atomic replacements.
type fileProvider struct {
	path string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	token   string
}

func newFileProvider(path string) *fileProvider { return &fileProvider{path: path} }

func (p *fileProvider) Get(context.Context) (Credential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	info, err := os.Stat(p.path)
	if err != nil {
		return Credential{}, fmt.Errorf("credential file %s: %w", p.path, err)
	}
	if p.token != "" && info.ModTime().Equal(p.modTime) && info.Size() == p.size {
		return Credential{Bearer: p.token, Source: "file:" + p.path}, nil
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		return Credential{}, fmt.Errorf("credential file %s: %w", p.path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return Credential{}, fmt.Errorf("credential file %s is empty", p.path)
	}
	p.token, p.modTime, p.size = token, info.ModTime(), info.Size()
	return Credential{Bearer: token, Source: "file:" + p.path}, nil
}
func (p *fileProvider) Invalidate() {
	p.mu.Lock()
	p.token, p.modTime, p.size = "", time.Time{}, 0
	p.mu.Unlock()
}
func (p *fileProvider) Refreshable() bool { return true }
func (p *fileProvider) Describe() string  { return "file:" + p.path }

// missingProvider keeps an unconfigured upstream alive so it can return a
// clear per-request error instead of preventing the whole proxy from starting.
type missingProvider struct{ env string }

func (p *missingProvider) Get(context.Context) (Credential, error) {
	if p.env == "" {
		return Credential{}, errors.New("no credential configured: set auth.token, auth.file, auth.dsh_credentials, or auth.source")
	}
	return Credential{}, fmt.Errorf("no credential configured: set auth.token, auth.file, auth.dsh_credentials, or %s", p.env)
}
func (p *missingProvider) Invalidate()       {}
func (p *missingProvider) Refreshable() bool { return false }
func (p *missingProvider) Describe() string {
	if p.env == "" {
		return "unconfigured"
	}
	return "unconfigured (env " + p.env + " is empty)"
}

// IsAuthError reports whether err means "no usable credential right now" as
// opposed to a programming or file-system fault. The proxy maps it to 503.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	var authErr *AuthError
	return errors.As(err, &authErr)
}

// AuthError marks a credential-resolution failure.
type AuthError struct{ Err error }

func (e *AuthError) Error() string { return e.Err.Error() }
func (e *AuthError) Unwrap() error { return e.Err }

func authError(err error) error {
	if err == nil {
		return nil
	}
	return &AuthError{Err: err}
}
