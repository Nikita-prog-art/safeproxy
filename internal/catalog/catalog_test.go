package catalog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleDocument = `{
  "opencode-go": {
    "id": "opencode-go",
    "models": {
      "glm-5.2": {
        "id": "glm-5.2",
        "name": "GLM-5.2",
        "limit": {"context": 1000000, "output": 131072},
        "modalities": {"input": ["text"], "output": ["text"]},
        "cost": {"input": 1.4, "output": 4.4}
      }
    }
  },
  "empty-provider": {"id": "empty-provider", "models": {}}
}`

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newCatalogServer(t *testing.T, document string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, document)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestRedactUserinfo(t *testing.T) {
	message := "proxyconnect http://user:supersecret@127.0.0.1:3128: connection refused"
	redacted := redactUserinfo(message)
	if strings.Contains(redacted, "supersecret") {
		t.Fatalf("credentials leaked: %s", redacted)
	}
	if !strings.Contains(redacted, "http://<redacted>@127.0.0.1:3128") {
		t.Fatalf("unexpected redaction: %s", redacted)
	}
}

func TestLoadAndLookup(t *testing.T) {
	server := newCatalogServer(t, sampleDocument)
	c := New(Options{URL: server.URL, Client: server.Client(), Logger: discardLogger(), Version: "test"})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	status := c.Status()
	if !status.Loaded || status.Providers != 1 || status.Models != 1 {
		t.Fatalf("status = %+v", status)
	}
	if status.LastError != "" {
		t.Fatalf("last error = %q", status.LastError)
	}
	if !c.HasProvider("opencode-go") || c.HasProvider("empty-provider") || c.HasProvider("missing") {
		t.Fatalf("unexpected provider presence")
	}

	metadata, ok := c.Lookup("opencode-go", "glm-5.2")
	if !ok {
		t.Fatal("glm-5.2 not found")
	}
	if metadata["name"] != "GLM-5.2" {
		t.Fatalf("metadata = %#v", metadata)
	}
	limit, _ := metadata["limit"].(map[string]any)
	if limit["context"] != float64(1000000) {
		t.Fatalf("limit = %#v", limit)
	}
	if _, ok := c.Lookup("opencode-go", "missing"); ok {
		t.Fatal("unexpected lookup hit")
	}
	if _, ok := c.Lookup("", "glm-5.2"); ok {
		t.Fatal("empty provider lookup hit")
	}

	// Lookup returns a copy: mutating it must not affect the next call.
	metadata["name"] = "mutated"
	fresh, _ := c.Lookup("opencode-go", "glm-5.2")
	if fresh["name"] != "GLM-5.2" {
		t.Fatalf("catalog metadata was mutated: %#v", fresh)
	}
}

func TestFailedRefreshKeepsSnapshot(t *testing.T) {
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, sampleDocument)
	}))
	defer server.Close()

	c := New(Options{URL: server.URL, Client: server.Client(), Logger: discardLogger()})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("initial Load: %v", err)
	}
	before := c.Status().FetchedAt

	fail.Store(true)
	if err := c.Load(context.Background()); err == nil {
		t.Fatal("failed refresh reported success")
	}
	status := c.Status()
	if !status.Loaded || status.Models != 1 {
		t.Fatalf("snapshot lost after failed refresh: %+v", status)
	}
	if status.FetchedAt != before {
		t.Fatal("fetchedAt changed after a failed refresh")
	}
	if !strings.Contains(status.LastError, "500") {
		t.Fatalf("last error = %q", status.LastError)
	}
	if _, ok := c.Lookup("opencode-go", "glm-5.2"); !ok {
		t.Fatal("snapshot lookup failed after failed refresh")
	}
}

func TestLoadRejectsBadDocuments(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"invalid json", `{`, "parse model catalogue"},
		{"empty object", `{}`, "no models"},
		{"only empty providers", `{"x":{"models":{}}}`, "no models"},
		{"wrong shape", `[]`, "parse model catalogue"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newCatalogServer(t, tc.body)
			c := New(Options{URL: server.URL, Client: server.Client(), Logger: discardLogger()})
			err := c.Load(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() = %v, want %q", err, tc.want)
			}
			if c.Status().Loaded {
				t.Fatal("bad document was installed")
			}
		})
	}
}

func TestLoadRejectsUserinfoWithoutLeaking(t *testing.T) {
	c := New(Options{URL: "http://user:supersecret@example.test/api.json", Logger: discardLogger()})
	err := c.Load(context.Background())
	if err == nil {
		t.Fatal("userinfo URL accepted")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("error leaks credentials: %v", err)
	}
}

func TestLoadHonoursTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, sampleDocument)
	}))
	defer server.Close()

	c := New(Options{URL: server.URL, Client: server.Client(), Timeout: 20 * time.Millisecond, Logger: discardLogger()})
	start := time.Now()
	err := c.Load(context.Background())
	if err == nil {
		t.Fatal("slow catalogue accepted")
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("timeout ignored: %s", elapsed)
	}
}

func TestStartRefreshesAndStops(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, sampleDocument)
	}))
	defer server.Close()

	c := New(Options{
		URL:      server.URL,
		Client:   server.Client(),
		Interval: 20 * time.Millisecond,
		Logger:   discardLogger(),
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for requests.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := requests.Load(); got < 2 {
		t.Fatalf("refresh loop made %d requests", got)
	}
	c.Stop()
	c.Stop() // idempotent

	afterStop := requests.Load()
	time.Sleep(60 * time.Millisecond)
	if got := requests.Load(); got != afterStop {
		t.Fatalf("refresh continued after Stop: %d -> %d", afterStop, got)
	}
}
