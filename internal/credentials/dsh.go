package credentials

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// dshProvider reads a named value from the DSH credential store's YAML file.
// DSH keeps plain named secrets under "refs:"; the file is read-only for us.
type dshProvider struct {
	path string
	name string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	token   string
}

func newDSHProvider(path, name string) *dshProvider {
	return &dshProvider{path: path, name: name}
}

func (p *dshProvider) Get(context.Context) (Credential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	token, err := p.readLocked()
	if err != nil {
		return Credential{}, authError(err)
	}
	return Credential{Bearer: token, Source: "dsh:" + p.name}, nil
}

// read is used at construction time to fail fast on a broken file.
func (p *dshProvider) read() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readLocked()
}

func (p *dshProvider) readLocked() (string, error) {
	info, err := os.Stat(p.path)
	if err != nil {
		return "", fmt.Errorf("credential file %s: %w", p.path, err)
	}
	if p.token != "" && info.ModTime().Equal(p.modTime) && info.Size() == p.size {
		return p.token, nil
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		return "", fmt.Errorf("credential file %s: %w", p.path, err)
	}
	var doc struct {
		Refs map[string]string `yaml:"refs"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("parse %s: %w", p.path, err)
	}
	token := strings.TrimSpace(doc.Refs[p.name])
	if token == "" {
		return "", fmt.Errorf("%s has no refs.%s", p.path, p.name)
	}
	p.token, p.modTime, p.size = token, info.ModTime(), info.Size()
	return token, nil
}

func (p *dshProvider) Invalidate() {
	p.mu.Lock()
	p.token, p.modTime, p.size = "", time.Time{}, 0
	p.mu.Unlock()
}
func (p *dshProvider) Refreshable() bool { return true }
func (p *dshProvider) Describe() string  { return "dsh:" + p.name + " (" + p.path + ")" }
