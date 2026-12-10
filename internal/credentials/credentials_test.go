package credentials

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStaticProvider(t *testing.T) {
	provider, err := New(Options{Source: "static", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "secret" || provider.Refreshable() {
		t.Fatalf("credential = %+v refreshable=%v", credential, provider.Refreshable())
	}
	if strings.Contains(provider.Describe(), "secret") {
		t.Fatal("Describe leaks the token")
	}
}

func TestEnvProvider(t *testing.T) {
	t.Setenv("TEST_SAFEPROXY_TOKEN", "env-secret")
	provider, err := New(Options{Source: "env", Env: "TEST_SAFEPROXY_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "env-secret" {
		t.Fatalf("bearer = %q", credential.Bearer)
	}
}

func TestExplicitEnvMissingFailsAtStartup(t *testing.T) {
	if _, err := New(Options{Source: "env", Env: "TEST_SAFEPROXY_MISSING"}); err == nil {
		t.Fatal("missing env accepted")
	}
}

func TestMissingAutoProviderIsLazy(t *testing.T) {
	provider, err := New(Options{Source: "auto", Env: "TEST_SAFEPROXY_MISSING"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Get(context.Background()); err == nil {
		t.Fatal("missing provider returned a credential")
	}
	if !strings.Contains(provider.Describe(), "unconfigured") {
		t.Fatalf("Describe = %q", provider.Describe())
	}
}

func TestFileProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := New(Options{Source: "file", File: path})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil || credential.Bearer != "first" {
		t.Fatalf("Get = %+v, %v", credential, err)
	}
	if err := os.WriteFile(path, []byte("second-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider.Invalidate()
	credential, err = provider.Get(context.Background())
	if err != nil || credential.Bearer != "second-token" {
		t.Fatalf("Get after rotation = %+v, %v", credential, err)
	}
}

func TestDSHProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".credentials.yaml")
	content := "refs:\n  DEEPSEEK_API_KEY: sk-dsh\n  OTHER: x\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := New(Options{Source: "dsh_credentials", Name: "DEEPSEEK_API_KEY", DSHPath: path})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil || credential.Bearer != "sk-dsh" {
		t.Fatalf("Get = %+v, %v", credential, err)
	}
	if _, err := New(Options{Source: "dsh_credentials", Name: "MISSING", DSHPath: path}); err == nil {
		t.Fatal("missing ref accepted at startup")
	}
}

func TestOpenCodeAuthJSON(t *testing.T) {
	dir := t.TempDir()
	authJSON := filepath.Join(dir, "auth.json")
	content := `{"opencode":{"type":"oauth","access":"st-json","expires":1793955765906,"metadata":{"orgID":"org-1"}}}`
	if err := os.WriteFile(authJSON, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := New(Options{
		Source:           "opencode_store",
		OpenCodeDB:       filepath.Join(dir, "missing.db"),
		OpenCodeAuthJSON: authJSON,
		TTL:              0,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "st-json" || credential.OrgID != "org-1" {
		t.Fatalf("credential = %+v", credential)
	}
	if credential.Expires.Year() != 2026 {
		t.Fatalf("expiry = %v", credential.Expires)
	}
	if !provider.Refreshable() {
		t.Fatal("store provider must be refreshable")
	}
}

func TestOpenCodeSQLite(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	writeCredential(t, dbPath, `{"type":"oauth","access":"st-db","expires":1793955765906,"metadata":{"orgID":"org-db"}}`)

	provider, err := New(Options{
		Source:           "opencode_store",
		OpenCodeDB:       dbPath,
		OpenCodeAuthJSON: filepath.Join(dir, "auth.json"),
		TTL:              0,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "st-db" || credential.OrgID != "org-db" {
		t.Fatalf("credential = %+v", credential)
	}

	writeCredential(t, dbPath, `{"type":"oauth","access":"st-rotated","metadata":{"orgID":"org-db"}}`)
	provider.Invalidate()
	credential, err = provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "st-rotated" {
		t.Fatalf("rotated credential = %+v", credential)
	}
}

func TestOpenCodeSQLitePicksActiveAccount(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`create table credential (
		id text primary key,
		integration_id text,
		label text not null,
		value text not null,
		connector_id text,
		method_id text,
		active integer,
		time_created integer not null,
		time_updated integer not null)`); err != nil {
		t.Fatal(err)
	}
	// An older, abandoned account is written first; a plain SELECT would pick
	// it. Only the row flagged active belongs to the account in use now.
	if _, err := db.Exec(`insert into credential values
		('cred-old','opencode','Personal','{"type":"oauth","access":"st-old","metadata":{"orgID":"org-old"}}',null,null,0,100,100),
		('cred-new','opencode','Default','{"type":"oauth","access":"st-new","metadata":{"orgID":"wrk-new"}}',null,null,1,200,200)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	provider, err := New(Options{
		Source:           "opencode_store",
		OpenCodeDB:       dbPath,
		OpenCodeAuthJSON: filepath.Join(dir, "auth.json"),
		TTL:              0,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if credential.Bearer != "st-new" || credential.OrgID != "wrk-new" {
		t.Fatalf("credential = %+v", credential)
	}
}

func TestOpenCodeOnlyAPIKeyIsRejected(t *testing.T) {
	dir := t.TempDir()
	authJSON := filepath.Join(dir, "auth.json")
	content := `{"opencode":{"type":"api","key":"sk-only"}}`
	if err := os.WriteFile(authJSON, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := New(Options{
		Source:           "opencode_store",
		OpenCodeDB:       filepath.Join(dir, "missing.db"),
		OpenCodeAuthJSON: authJSON,
		TTL:              0,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Get(context.Background())
	if err == nil || !strings.Contains(err.Error(), "account access token") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "sk-only") {
		t.Fatal("error leaks the API key")
	}
}

func TestOpenCodeCacheTTL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	writeCredential(t, dbPath, `{"access":"st-one"}`)
	now := time.Unix(1000, 0)
	provider, err := New(Options{
		Source:           "opencode_store",
		OpenCodeDB:       dbPath,
		OpenCodeAuthJSON: filepath.Join(dir, "missing.json"),
		TTL:              time.Minute,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	writeCredential(t, dbPath, `{"access":"st-two"}`)
	second, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Bearer != second.Bearer {
		t.Fatalf("cache was bypassed: %q vs %q", first.Bearer, second.Bearer)
	}
	now = now.Add(2 * time.Minute)
	third, err := provider.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Bearer != "st-two" {
		t.Fatalf("credential did not refresh after ttl: %+v", third)
	}
}

func TestAutoSelection(t *testing.T) {
	dir := t.TempDir()
	authJSON := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(authJSON, []byte(`{"opencode":{"access":"st-auto"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := New(Options{
		Source:             "auto",
		Env:                "TEST_SAFEPROXY_OPENCODE",
		AllowOpenCodeStore: true,
		OpenCodeDB:         filepath.Join(dir, "missing.db"),
		OpenCodeAuthJSON:   authJSON,
		TTL:                0,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := provider.Get(context.Background())
	if err != nil || credential.Bearer != "st-auto" {
		t.Fatalf("Get = %+v, %v", credential, err)
	}

	t.Setenv("TEST_SAFEPROXY_OPENCODE", "st-env")
	provider, err = New(Options{
		Source:             "auto",
		Env:                "TEST_SAFEPROXY_OPENCODE",
		AllowOpenCodeStore: true,
		OpenCodeDB:         filepath.Join(dir, "missing.db"),
		OpenCodeAuthJSON:   authJSON,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, err = provider.Get(context.Background())
	if err != nil || credential.Bearer != "st-env" {
		t.Fatalf("env override = %+v, %v", credential, err)
	}
}

func TestParseExpiry(t *testing.T) {
	if got := parseExpiry([]byte("1793955765906")); got.Year() != 2026 {
		t.Fatalf("ms expiry = %v", got)
	}
	if got := parseExpiry([]byte("1793955765")); got.Year() != 2026 {
		t.Fatalf("s expiry = %v", got)
	}
	if got := parseExpiry([]byte(`"2026-11-06T12:00:00Z"`)); got.Year() != 2026 {
		t.Fatalf("rfc3339 expiry = %v", got)
	}
	if got := parseExpiry([]byte("null")); !got.IsZero() {
		t.Fatalf("null expiry = %v", got)
	}
}

func writeCredential(t *testing.T, path, value string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`create table if not exists credential (integration_id text primary key, value text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`insert or replace into credential (integration_id, value) values ('opencode', ?)`, value); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
