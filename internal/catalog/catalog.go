// Package catalog fetches model metadata from models.dev and exposes it for
// enriching upstream model listings. The catalogue is optional: a failed fetch
// never prevents the proxy from serving inference.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultURL is the public models.dev catalogue.
const DefaultURL = "https://models.dev/api.json"

// DefaultTimeout bounds the initial catalogue fetch and every refresh.
const DefaultTimeout = 15 * time.Second

// DefaultRefreshInterval refreshes the catalogue twice a day.
const DefaultRefreshInterval = 12 * time.Hour

// maxBody caps the catalogue response. api.json is roughly 6 MiB today; the
// generous limit leaves room for growth without allowing unbounded memory use.
const maxBody = 64 << 20

// Options configures a Catalog.
type Options struct {
	URL      string
	Timeout  time.Duration
	Interval time.Duration
	Client   *http.Client
	Logger   *slog.Logger
	Version  string
}

// Catalog is a concurrency-safe snapshot of models.dev metadata.
//
// Metadata is kept per provider and per model as raw JSON so that only the
// models actually listed by an upstream are decoded.
type Catalog struct {
	opts Options

	loadMu sync.Mutex

	mu         sync.RWMutex
	providers  map[string]map[string]json.RawMessage
	fetchedAt  time.Time
	lastErr    string
	modelCount int

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
}

// Status describes the current snapshot.
type Status struct {
	Loaded    bool
	Providers int
	Models    int
	FetchedAt time.Time
	LastError string
}

// New returns a catalog. It does not perform any network I/O until Load or
// Start is called.
func New(opts Options) *Catalog {
	if strings.TrimSpace(opts.URL) == "" {
		opts.URL = DefaultURL
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Client == nil {
		opts.Client = http.DefaultClient
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	return &Catalog{opts: opts}
}

// Load fetches and installs a new snapshot. On failure the previous snapshot
// is kept, so a transient models.dev outage never degrades an already running
// proxy.
func (c *Catalog) Load(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			// A transport error can quote a proxy URL; keep credentials out
			// of logs and out of the error handed to the caller.
			err = errors.New(redactUserinfo(err.Error()))
		}
	}()

	c.loadMu.Lock()
	defer c.loadMu.Unlock()

	target, err := url.Parse(c.opts.URL)
	if err != nil {
		// url.Parse quotes its input, which could contain credentials.
		return fmt.Errorf("catalog.url is not a valid URL")
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return fmt.Errorf("catalog.url must use http or https")
	}
	if target.Host == "" {
		return fmt.Errorf("catalog.url must include a host")
	}
	if target.User != nil {
		return fmt.Errorf("catalog.url must not contain userinfo")
	}

	if c.opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.Timeout)
		defer cancel()
	}

	start := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return fmt.Errorf("build catalog request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "safeproxy/"+c.opts.Version)

	response, err := c.opts.Client.Do(request)
	if err != nil {
		c.recordError(err)
		return fmt.Errorf("fetch model catalogue: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		err := fmt.Errorf("model catalogue returned status %s", response.Status)
		c.recordError(err)
		return err
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		c.recordError(err)
		return fmt.Errorf("read model catalogue: %w", err)
	}
	if int64(len(body)) > maxBody {
		err := fmt.Errorf("model catalogue exceeds %d MiB", maxBody>>20)
		c.recordError(err)
		return err
	}

	providers, models, err := parse(body)
	if err != nil {
		c.recordError(err)
		return err
	}

	c.mu.Lock()
	c.providers = providers
	c.modelCount = models
	c.fetchedAt = time.Now()
	c.lastErr = ""
	c.mu.Unlock()

	c.opts.Logger.Info("model catalogue loaded",
		"url", target.Redacted(),
		"providers", len(providers),
		"models", models,
		"duration", time.Since(start).Round(time.Millisecond).String(),
	)
	return nil
}

func (c *Catalog) recordError(err error) {
	c.mu.Lock()
	c.lastErr = redactUserinfo(err.Error())
	c.mu.Unlock()
}

var userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]+@`)

// redactUserinfo replaces proxy credentials in a message with <redacted>.
func redactUserinfo(message string) string {
	return userinfoPattern.ReplaceAllString(message, "${1}<redacted>@")
}

// parse accepts the models.dev document: provider id -> {models: {id: {...}}}.
func parse(body []byte) (map[string]map[string]json.RawMessage, int, error) {
	var document map[string]struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, 0, fmt.Errorf("parse model catalogue: %w", err)
	}
	providers := make(map[string]map[string]json.RawMessage, len(document))
	total := 0
	for id, provider := range document {
		if strings.TrimSpace(id) == "" || len(provider.Models) == 0 {
			continue
		}
		providers[id] = provider.Models
		total += len(provider.Models)
	}
	if total == 0 {
		return nil, 0, fmt.Errorf("model catalogue contains no models")
	}
	return providers, total, nil
}

// HasProvider reports whether the current snapshot contains a provider.
func (c *Catalog) HasProvider(provider string) bool {
	if provider == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.providers[provider]
	return ok
}

// Lookup returns the models.dev metadata for one provider model. The returned
// map is a fresh copy; callers may mutate it.
func (c *Catalog) Lookup(provider, model string) (map[string]any, bool) {
	if provider == "" || model == "" {
		return nil, false
	}
	c.mu.RLock()
	raw, ok := c.providers[provider][model]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	var metadata map[string]any
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil, false
	}
	return metadata, true
}

// Status returns a snapshot of the catalogue state.
func (c *Catalog) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{
		Loaded:    !c.fetchedAt.IsZero(),
		Providers: len(c.providers),
		Models:    c.modelCount,
		FetchedAt: c.fetchedAt,
		LastError: c.lastErr,
	}
}

// Start performs one synchronous load and then refreshes the catalogue every
// Interval until ctx is cancelled or Stop is called. It returns the initial
// load error; a failed initial load still leaves the refresh loop running.
func (c *Catalog) Start(ctx context.Context) error {
	c.Stop()

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	c.lifecycleMu.Lock()
	c.cancel = cancel
	c.done = done
	c.lifecycleMu.Unlock()

	err := c.Load(runCtx)
	if err != nil {
		c.opts.Logger.Debug("model catalogue initial load failed", "url", redactUserinfo(c.opts.URL), "error", err)
	}

	go func() {
		defer close(done)
		defer cancel()
		if c.opts.Interval <= 0 {
			return
		}
		ticker := time.NewTicker(c.opts.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := c.Load(runCtx); err != nil && runCtx.Err() == nil {
					c.opts.Logger.Warn("model catalogue refresh failed", "url", redactUserinfo(c.opts.URL), "error", err)
				}
			}
		}
	}()
	return err
}

// Stop halts the refresh loop and waits for it to exit.
func (c *Catalog) Stop() {
	c.lifecycleMu.Lock()
	cancel, done := c.cancel, c.done
	c.cancel, c.done = nil, nil
	c.lifecycleMu.Unlock()
	if cancel == nil || done == nil {
		return
	}
	cancel()
	<-done
}
