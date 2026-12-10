package credentials

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// opencodeStoreProvider reads the OpenCode CLI's current OAuth access token.
// The token is not the opencode-go API key: the inference endpoint accepts only
// the account access token from the CLI's "opencode" credential.
type opencodeStoreProvider struct {
	dbPath       string
	authJSONPath string
	ttl          time.Duration
	now          func() time.Time

	mu      sync.Mutex
	at      time.Time
	cached  Credential
	lastErr error
}

func newOpenCodeStoreProvider(opts Options) *opencodeStoreProvider {
	dbPath, authJSONPath := opencodePaths(opts)
	return &opencodeStoreProvider{
		dbPath:       dbPath,
		authJSONPath: authJSONPath,
		ttl:          opts.TTL,
		now:          opts.Now,
	}
}

func opencodePaths(opts Options) (dbPath, authJSONPath string) {
	explicitDB := strings.TrimSpace(opts.OpenCodeDB)
	if explicitDB == "" {
		explicitDB = strings.TrimSpace(lookup(opts, "OPENCODE_DB"))
	}
	explicitJSON := strings.TrimSpace(opts.OpenCodeAuthJSON)

	dataDir := ""
	if explicitDB != "" {
		dataDir = filepath.Dir(explicitDB)
	} else {
		base := strings.TrimSpace(lookup(opts, "XDG_DATA_HOME"))
		if base == "" {
			if home, err := opts.HomeDir(); err == nil {
				base = filepath.Join(home, ".local", "share")
			}
		}
		if base != "" {
			dataDir = filepath.Join(base, "opencode")
		}
	}
	if explicitDB == "" && dataDir != "" {
		explicitDB = filepath.Join(dataDir, "opencode.db")
	}
	if explicitJSON == "" && dataDir != "" {
		explicitJSON = filepath.Join(dataDir, "auth.json")
	}
	return explicitDB, explicitJSON
}

func (p *opencodeStoreProvider) Get(ctx context.Context) (Credential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	if p.ttl > 0 && !p.at.IsZero() && now.Sub(p.at) < p.ttl {
		if p.lastErr != nil {
			return Credential{}, authError(p.lastErr)
		}
		return p.cached, nil
	}

	credential, err := p.read(ctx)
	p.at = now
	if err != nil {
		p.lastErr = err
		return Credential{}, authError(fmt.Errorf("opencode credential unavailable: %w", err))
	}
	p.cached = credential
	p.lastErr = nil
	return credential, nil
}

func (p *opencodeStoreProvider) read(ctx context.Context) (Credential, error) {
	var dbErr, jsonErr error
	if p.dbPath != "" {
		var credential Credential
		credential, dbErr = p.readDatabase(ctx)
		if dbErr == nil {
			return credential, nil
		}
	}
	if p.authJSONPath != "" {
		var credential Credential
		credential, jsonErr = p.readAuthJSON()
		if jsonErr == nil {
			return credential, nil
		}
	}
	switch {
	case dbErr != nil && jsonErr != nil:
		return Credential{}, fmt.Errorf("database %s: %v; auth.json %s: %v", p.dbPath, dbErr, p.authJSONPath, jsonErr)
	case dbErr != nil:
		return Credential{}, fmt.Errorf("database %s: %w", p.dbPath, dbErr)
	default:
		return Credential{}, fmt.Errorf("auth.json %s: %w", p.authJSONPath, jsonErr)
	}
}

func (p *opencodeStoreProvider) readDatabase(ctx context.Context) (Credential, error) {
	if _, err := os.Stat(p.dbPath); err != nil {
		return Credential{}, err
	}
	dsn := sqliteReadOnlyDSN(p.dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return Credential{}, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	query, err := credentialQuery(queryCtx, db)
	if err != nil {
		return Credential{}, err
	}
	var raw string
	err = db.QueryRowContext(queryCtx, query).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, errors.New("no credential row for integration_id='opencode'")
	}
	if err != nil {
		return Credential{}, err
	}
	return parseStoredCredential([]byte(raw), "opencode-store:db")
}

// The CLI keeps one credential row per account it has ever used; logging in to
// another account leaves the previous row behind. Its choice is the row flagged
// `active`, so ordering by that first follows the CLI instead of picking an
// abandoned (and usually expired) token. A store written before the flag
// existed falls back to the newest time_updated, then to insertion order.
const activeCredentialQuery = `select value from credential
	where integration_id = 'opencode'
	order by coalesce(active, 0) desc, time_updated desc, rowid desc
	limit 1`

// olderCredentialQuery is for stores whose credential table has neither
// active nor time_updated.
const olderCredentialQuery = `select value from credential
	where integration_id = 'opencode'
	order by rowid desc
	limit 1`

func credentialQuery(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, `pragma table_info(credential)`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var (
			cid        int
			name       string
			typ        string
			notNull    int
			defaultV   sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultV, &primaryKey); err != nil {
			return "", err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if columns["active"] && columns["time_updated"] {
		return activeCredentialQuery, nil
	}
	return olderCredentialQuery, nil
}

func sqliteReadOnlyDSN(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		absolute = path
	}
	u := url.URL{
		Scheme:   "file",
		Path:     absolute,
		RawQuery: "mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(1)",
	}
	return u.String()
}

func (p *opencodeStoreProvider) readAuthJSON() (Credential, error) {
	data, err := os.ReadFile(p.authJSONPath)
	if err != nil {
		return Credential{}, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return Credential{}, fmt.Errorf("parse: %w", err)
	}
	entry, ok := doc["opencode"]
	if !ok {
		return Credential{}, errors.New(`no "opencode" entry`)
	}
	return parseStoredCredential(entry, "opencode-store:auth-json")
}

type storedCredential struct {
	Type     string          `json:"type"`
	Access   string          `json:"access"`
	Key      string          `json:"key"`
	Expires  json.RawMessage `json:"expires"`
	Metadata struct {
		OrgID          string `json:"orgID"`
		OrganizationID string `json:"organizationId"`
	} `json:"metadata"`
}

func parseStoredCredential(raw []byte, source string) (Credential, error) {
	var stored storedCredential
	if err := json.Unmarshal(raw, &stored); err != nil {
		return Credential{}, fmt.Errorf("parse credential JSON: %w", err)
	}
	access := strings.TrimSpace(stored.Access)
	if access == "" {
		if strings.TrimSpace(stored.Key) != "" {
			return Credential{}, errors.New("only an API key is stored; OpenCode Go inference needs the account access token")
		}
		return Credential{}, errors.New("credential has no access token")
	}
	orgID := strings.TrimSpace(stored.Metadata.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(stored.Metadata.OrganizationID)
	}
	return Credential{
		Bearer:  access,
		OrgID:   orgID,
		Expires: parseExpiry(stored.Expires),
		Source:  source,
	}, nil
}

// parseExpiry accepts epoch milliseconds (OpenCode's format), epoch seconds,
// an integer string, or RFC3339.
func parseExpiry(raw json.RawMessage) time.Time {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || text == `""` {
		return time.Time{}
	}
	text = strings.Trim(text, `"`)
	if number, err := strconv.ParseInt(text, 10, 64); err == nil && number > 0 {
		if number > 1_000_000_000_000 {
			return time.UnixMilli(number)
		}
		return time.Unix(number, 0)
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func (p *opencodeStoreProvider) Invalidate() {
	p.mu.Lock()
	p.at = time.Time{}
	p.cached = Credential{}
	p.lastErr = nil
	p.mu.Unlock()
}
func (p *opencodeStoreProvider) Refreshable() bool { return true }
func (p *opencodeStoreProvider) Describe() string {
	return "opencode-store (" + p.dbPath + ")"
}
