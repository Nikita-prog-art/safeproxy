package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Nikita-prog-art/safeproxy/internal/config"
)

type capturedRequest struct {
	Method     string
	Path       string
	RequestURI string
	Header     http.Header
	Body       []byte
}

type fakeUpstream struct {
	server   *httptest.Server
	mu       sync.Mutex
	captured []capturedRequest
	handler  func(http.ResponseWriter, *http.Request, []byte)
}

func newFakeUpstream(t *testing.T, handler func(http.ResponseWriter, *http.Request, []byte)) *fakeUpstream {
	t.Helper()
	fake := &fakeUpstream{handler: handler}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fake.mu.Lock()
		fake.captured = append(fake.captured, capturedRequest{
			Method:     r.Method,
			Path:       r.URL.Path,
			RequestURI: r.RequestURI,
			Header:     r.Header.Clone(),
			Body:       body,
		})
		fake.mu.Unlock()
		if fake.handler != nil {
			fake.handler(w, r, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","object":"chat.completion"}`))
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeUpstream) requests() []capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedRequest(nil), f.captured...)
}

func newTestConfig(t *testing.T, opencodeURL, deepseekURL string) *config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Listen.Addr = "127.0.0.1:0"
	cfg.Server.AccessLog = false
	cfg.Server.ModelsCacheTTL = config.Duration(0)

	opencode := cfg.Upstreams["opencode"]
	opencode.BaseURL = opencodeURL + "/inference/go/openai/v1"
	opencode.ModelsURL = opencodeURL + "/zen/go/v1/models"
	opencode.Auth = config.Auth{Source: "static", Token: "oc-secret"}
	opencode.Headers = map[string]string{"x-opencode-client": "cli"}
	opencode.Session.Enabled = true
	cfg.Upstreams["opencode"] = opencode

	deepseek := cfg.Upstreams["deepseek"]
	deepseek.BaseURL = deepseekURL
	deepseek.Auth = config.Auth{Source: "static", Token: "ds-secret"}
	deepseek.Session.Enabled = false
	cfg.Upstreams["deepseek"] = deepseek
	return cfg
}

func startProxy(t *testing.T, cfg *config.Config) *httptest.Server {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	handler, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(handler.Close)
	return server
}

func post(t *testing.T, url, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, data
}

func get(t *testing.T, url string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, data
}

func TestChatCompletionsPassthrough(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	status, body := post(t, server.URL+"/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`, map[string]string{
		"Authorization":      "Bearer agent-token",
		"x-api-key":          "agent-token",
		"Cookie":             "session=1",
		"x-opencode-client":  "evil",
		"x-opencode-org-id":  "evil",
		"x-opencode-session": "session-client",
		"n-session":          "evil",
		"x-request-id":       "req-123",
	})
	if status.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", status.Status, body)
	}
	if status.Header.Get("X-Safeproxy-Upstream") != "opencode" {
		t.Fatalf("upstream header = %q", status.Header.Get("X-Safeproxy-Upstream"))
	}
	requests := opencode.requests()
	if len(requests) != 1 {
		t.Fatalf("opencode requests = %d", len(requests))
	}
	request := requests[0]
	if request.Path != "/inference/go/openai/v1/chat/completions" {
		t.Fatalf("path = %q", request.Path)
	}
	if got := request.Header.Get("Authorization"); got != "Bearer oc-secret" {
		t.Fatalf("authorization = %q", got)
	}
	if got := request.Header.Get("x-opencode-client"); got != "cli" {
		t.Fatalf("x-opencode-client = %q", got)
	}
	if got := request.Header.Get("x-opencode-session"); got != "session-client" {
		t.Fatalf("session = %q", got)
	}
	if got := request.Header.Get("x-opencode-org-id"); got != "" {
		t.Fatalf("org id leaked = %q", got)
	}
	if got := request.Header.Get("x-api-key"); got != "" {
		t.Fatalf("x-api-key leaked = %q", got)
	}
	if got := request.Header.Get("Cookie"); got != "" {
		t.Fatalf("cookie leaked = %q", got)
	}
	if got := request.Header.Get("n-session"); got != "" {
		t.Fatalf("n-session leaked = %q", got)
	}
	if got := request.Header.Get("x-request-id"); got != "req-123" {
		t.Fatalf("request id = %q", got)
	}
	if string(request.Body) != `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}` {
		t.Fatalf("body changed: %s", request.Body)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["object"] != "chat.completion" {
		t.Fatalf("response body = %s", body)
	}
	if len(deepseek.requests()) != 0 {
		t.Fatal("deepseek was called")
	}
}

func TestResponsesStreaming(t *testing.T) {
	release := make(chan struct{})
	opencode := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
	})
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-6-luna","input":"hi","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s", response.Status)
	}
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("content-type = %q", got)
	}

	reader := bufio.NewReader(response.Body)
	first, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first, "response.created") {
		t.Fatalf("first line = %q", first)
	}
	close(release)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rest), `"delta":"hello"`) || !strings.Contains(string(rest), "response.completed") {
		t.Fatalf("stream tail = %s", rest)
	}
	if len(opencode.requests()) != 1 || opencode.requests()[0].Path != "/inference/go/openai/v1/responses" {
		t.Fatalf("requests = %+v", opencode.requests())
	}
}

func TestDeepSeekResponses(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed"}`))
	})
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	response, body := post(t, server.URL+"/v1/responses",
		`{"model":"deepseek-flash","input":"hi"}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	requests := deepseek.requests()
	if len(requests) != 1 {
		t.Fatalf("deepseek requests = %d", len(requests))
	}
	if requests[0].Path != "/responses" {
		t.Fatalf("path = %q", requests[0].Path)
	}
	if got := requests[0].Header.Get("Authorization"); got != "Bearer ds-secret" {
		t.Fatalf("authorization = %q", got)
	}
	if got := requests[0].Header.Get("x-opencode-session"); got != "" {
		t.Fatalf("deepseek received an opencode session header: %q", got)
	}
	if len(opencode.requests()) != 0 {
		t.Fatal("opencode was called")
	}
}

func TestModelPrefixAndForcedUpstream(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	response, body := post(t, server.URL+"/v1/chat/completions",
		`{"model":"deepseek/deepseek-flash","messages":[{"role":"user","content":"hi"}],"temperature":0.1}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	requests := deepseek.requests()
	if len(requests) != 1 {
		t.Fatalf("deepseek requests = %d", len(requests))
	}
	var decoded map[string]any
	if err := json.Unmarshal(requests[0].Body, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["model"] != "deepseek-flash" {
		t.Fatalf("model = %v", decoded["model"])
	}
	if decoded["temperature"] != 0.1 {
		t.Fatalf("temperature changed: %v", decoded["temperature"])
	}

	response, body = post(t, server.URL+"/deepseek/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("forced status = %s, body = %s", response.Status, body)
	}
	if len(deepseek.requests()) != 2 {
		t.Fatalf("deepseek requests = %d", len(deepseek.requests()))
	}

	response, body = post(t, server.URL+"/opencode/v1/chat/completions",
		`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("forced opencode status = %s, body = %s", response.Status, body)
	}
	if len(opencode.requests()) != 1 {
		t.Fatalf("opencode requests = %d", len(opencode.requests()))
	}
}

func TestClientToken(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	cfg.Listen.Token = "client-secret"
	server := startProxy(t, cfg)

	response, _ := post(t, server.URL+"/v1/chat/completions", `{"model":"glm-5.3","messages":[]}`, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %s", response.Status)
	}
	response, _ = post(t, server.URL+"/v1/chat/completions", `{"model":"glm-5.3","messages":[]}`,
		map[string]string{"Authorization": "Bearer wrong"})
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %s", response.Status)
	}
	response, body := post(t, server.URL+"/v1/chat/completions", `{"model":"glm-5.3","messages":[]}`,
		map[string]string{"Authorization": "Bearer client-secret"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("good token status = %s, body = %s", response.Status, body)
	}
	if got := opencode.requests()[0].Header.Get("Authorization"); got != "Bearer oc-secret" {
		t.Fatalf("upstream authorization = %q", got)
	}
	response, body = post(t, server.URL+"/v1/chat/completions", `{"model":"glm-5.3","messages":[]}`,
		map[string]string{"X-Api-Key": "client-secret"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("x-api-key status = %s, body = %s", response.Status, body)
	}
}

func TestSessionDerivedStable(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	first := `{"model":"glm-5.3","messages":[{"role":"system","content":"sys"},{"role":"user","content":"first task"}]}`
	grown := `{"model":"glm-5.3","messages":[{"role":"system","content":"sys"},{"role":"user","content":"first task"},{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`
	other := `{"model":"glm-5.3","messages":[{"role":"system","content":"sys"},{"role":"user","content":"another task"}]}`
	for _, body := range []string{first, grown, other} {
		response, data := post(t, server.URL+"/v1/chat/completions", body, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %s, body = %s", response.Status, data)
		}
	}
	requests := opencode.requests()
	if len(requests) != 3 {
		t.Fatalf("requests = %d", len(requests))
	}
	a := requests[0].Header.Get("x-opencode-session")
	b := requests[1].Header.Get("x-opencode-session")
	c := requests[2].Header.Get("x-opencode-session")
	if a == "" || !strings.HasPrefix(a, "safeproxy-") {
		t.Fatalf("derived session = %q", a)
	}
	if a != b {
		t.Fatalf("session changed as the conversation grew: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("different conversations share a session: %q", a)
	}
}

func TestRefreshAfter401(t *testing.T) {
	dir := t.TempDir()
	authJSON := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(authJSON, []byte(`{"opencode":{"access":"old-token"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opencode := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "old-token" {
			if err := os.WriteFile(authJSON, []byte(`{"opencode":{"access":"new-token"}}`), 0o600); err != nil {
				t.Errorf("write auth.json: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"expired"}}`))
			return
		}
		if token != "new-token" {
			t.Errorf("unexpected token %q", token)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"retried","object":"chat.completion"}`))
	})
	deepseek := newFakeUpstream(t, nil)
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	upstream := cfg.Upstreams["opencode"]
	upstream.Auth = config.Auth{
		Source:   "opencode_store",
		DB:       filepath.Join(dir, "missing.db"),
		AuthJSON: authJSON,
		TTL:      config.Duration(0),
	}
	cfg.Upstreams["opencode"] = upstream
	server := startProxy(t, cfg)

	response, body := post(t, server.URL+"/v1/chat/completions", `{"model":"glm-5.3","messages":[]}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	requests := opencode.requests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	if got := requests[0].Header.Get("Authorization"); got != "Bearer old-token" {
		t.Fatalf("first authorization = %q", got)
	}
	if got := requests[1].Header.Get("Authorization"); got != "Bearer new-token" {
		t.Fatalf("second authorization = %q", got)
	}
	if !strings.Contains(string(body), "retried") {
		t.Fatalf("body = %s", body)
	}
}

func TestModelDenied(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	cfg.Routing.AllowModels = []string{"glm-*"}
	server := startProxy(t, cfg)

	response, body := post(t, server.URL+"/v1/chat/completions", `{"model":"deepseek-flash","messages":[]}`, nil)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	if len(deepseek.requests()) != 0 || len(opencode.requests()) != 0 {
		t.Fatal("upstream called for a denied model")
	}
}

func TestBodyTooLarge(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	cfg.Server.MaxRequestBytes = 64
	server := startProxy(t, cfg)

	large := `{"model":"glm-5.3","messages":[{"role":"user","content":"` + strings.Repeat("x", 128) + `"}]}`
	response, body := post(t, server.URL+"/v1/chat/completions", large, nil)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	if len(opencode.requests()) != 0 {
		t.Fatal("upstream called for a too-large request")
	}
}

func TestModelsMergeAndForced(t *testing.T) {
	opencode := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/zen/go/v1/models" {
			t.Errorf("opencode path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"glm-5.3","object":"model"},{"id":"shared","object":"model"},{"id":"deepseek-v4-pro","object":"model","owned_by":"opencode"}]}`))
	})
	deepseek := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/models" {
			t.Errorf("deepseek path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-flash","object":"model"},{"id":"shared","object":"model"},{"id":"deepseek-v4-pro","object":"model","owned_by":"deepseek"}]}`))
	})
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	response, body := get(t, server.URL+"/v1/models", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	if got := response.Header.Get("X-Safeproxy-Upstreams"); got != "opencode,deepseek" {
		t.Fatalf("upstreams header = %q", got)
	}
	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if list.Object != "list" {
		t.Fatalf("object = %q", list.Object)
	}
	if len(list.Data) != 4 {
		t.Fatalf("models = %+v", list.Data)
	}
	if list.Data[0].ID != "glm-5.3" || list.Data[0].OwnedBy != "opencode" {
		t.Fatalf("first model = %+v", list.Data[0])
	}
	if list.Data[1].ID != "shared" || list.Data[1].OwnedBy != "opencode" {
		t.Fatalf("second model = %+v", list.Data[1])
	}
	if list.Data[2].ID != "deepseek-v4-pro" || list.Data[2].OwnedBy != "deepseek" {
		t.Fatalf("routing-preferred duplicate = %+v", list.Data[2])
	}
	if list.Data[3].ID != "deepseek-flash" || list.Data[3].OwnedBy != "deepseek" {
		t.Fatalf("fourth model = %+v", list.Data[3])
	}

	response, body = get(t, server.URL+"/deepseek/v1/models", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("forced status = %s, body = %s", response.Status, body)
	}
	if got := response.Header.Get("X-Safeproxy-Upstreams"); got != "deepseek" {
		t.Fatalf("forced upstreams header = %q", got)
	}
	if !strings.Contains(string(body), "deepseek-flash") || strings.Contains(string(body), "glm-5.3") {
		t.Fatalf("forced body = %s", body)
	}
}

func TestModelsEnrichedFromCatalog(t *testing.T) {
	var opencodeListings atomic.Int32
	opencode := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/zen/go/v1/models" {
			t.Errorf("opencode path = %q", r.URL.Path)
		}
		opencodeListings.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"glm-5.2","object":"model","created":123},
			{"id":"glm-5.3","object":"model","name":"Upstream GLM","context_window":999},
			{"id":"unknown-model","object":"model"}
		]}`))
	})
	deepseek := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	})

	catalogServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"opencode-go": {"models": {
				"glm-5.2": {
					"id": "glm-5.2",
					"name": "GLM-5.2",
					"description": "Open flagship GLM",
					"family": "glm",
					"limit": {"context": 1000000, "output": 131072},
					"modalities": {"input": ["text"], "output": ["text"]},
					"cost": {"input": 1.4, "output": 4.4},
					"provider": {"api": "https://opencode.ai/inference/go/openai/v1"}
				},
				"glm-5.3": {
					"id": "glm-5.3",
					"name": "Catalog GLM",
					"limit": {"context": 500000, "output": 65536}
				}
			}}
		}`))
	}))
	defer catalogServer.Close()

	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	cfg.Catalog.URL = catalogServer.URL
	cfg.Catalog.Timeout = config.Duration(5 * time.Second)
	cfg.Server.ModelsCacheTTL = config.Duration(time.Minute)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	handler, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer handler.Close()
	if err := handler.LoadCatalog(context.Background()); err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	rootResponse, rootBody := get(t, server.URL+"/", nil)
	if rootResponse.StatusCode != http.StatusOK || !strings.Contains(string(rootBody), `"loaded":true`) {
		t.Fatalf("catalog status missing from root: %s %s", rootResponse.Status, rootBody)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		response, body := get(t, server.URL+"/v1/models", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %s, body = %s", response.Status, body)
		}
		if got := response.Header.Get("X-Safeproxy-Catalog"); got != "opencode-go" {
			t.Fatalf("catalog header = %q", got)
		}
		if got := response.Header.Get("X-Safeproxy-Catalog-Matches"); got != "2" {
			t.Fatalf("catalog matches header = %q", got)
		}

		var list struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatalf("decode: %v", err)
		}
		byID := make(map[string]map[string]any, len(list.Data))
		for _, entry := range list.Data {
			byID[entry["id"].(string)] = entry
		}

		glm := byID["glm-5.2"]
		if glm == nil {
			t.Fatalf("glm-5.2 missing: %s", body)
		}
		if glm["name"] != "GLM-5.2" || glm["description"] != "Open flagship GLM" {
			t.Fatalf("catalog name/description missing: %#v", glm)
		}
		if glm["context_window"] != float64(1000000) || glm["max_output_tokens"] != float64(131072) {
			t.Fatalf("token limits missing: %#v", glm)
		}
		limit, _ := glm["limit"].(map[string]any)
		if limit["context"] != float64(1000000) {
			t.Fatalf("limit missing: %#v", glm)
		}
		modalities, _ := glm["input_modalities"].([]any)
		if len(modalities) != 1 || modalities[0] != "text" {
			t.Fatalf("modalities missing: %#v", glm)
		}
		if glm["owned_by"] != "opencode" || glm["created"] != float64(123) {
			t.Fatalf("upstream identity was overwritten: %#v", glm)
		}
		if _, hasProvider := glm["provider"]; hasProvider {
			t.Fatalf("catalog provider block should be dropped: %#v", glm)
		}

		// Upstream values win over the catalogue.
		upstreamGlm := byID["glm-5.3"]
		if upstreamGlm["name"] != "Upstream GLM" || upstreamGlm["context_window"] != float64(999) {
			t.Fatalf("upstream values were overwritten: %#v", upstreamGlm)
		}

		unknown := byID["unknown-model"]
		if _, present := unknown["context_window"]; present {
			t.Fatalf("unknown model was enriched: %#v", unknown)
		}
	}

	if got := opencodeListings.Load(); got != 1 {
		t.Fatalf("opencode listed %d times, want one cached listing", got)
	}
}

func TestUnknownPathAndHealth(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))

	response, body := get(t, server.URL+"/v1/nope", nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	response, body = get(t, server.URL+"/healthz", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok") {
		t.Fatalf("health = %s %s", response.Status, body)
	}
	response, body = get(t, server.URL+"/", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "safeproxy") {
		t.Fatalf("root = %s %s", response.Status, body)
	}
}

func TestClientTokenNotForwardedToModels(t *testing.T) {
	opencode := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	deepseek := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	cfg.Listen.Token = "client-secret"
	server := startProxy(t, cfg)
	response, body := get(t, server.URL+"/v1/models", map[string]string{"Authorization": "Bearer client-secret"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	for _, request := range append(opencode.requests(), deepseek.requests()...) {
		if got := request.Header.Get("Authorization"); strings.Contains(got, "client-secret") {
			t.Fatalf("client token forwarded: %q", got)
		}
	}
}

func TestHTMLErrorIsJSON(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	server := startProxy(t, newTestConfig(t, opencode.server.URL, deepseek.server.URL))
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewReader([]byte("not json")))
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %s", response.Status)
	}
	if got := response.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type = %q", got)
	}
	var envelope map[string]any
	if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["error"] == nil {
		t.Fatalf("body = %+v", envelope)
	}
}

func TestDescribeDoesNotLeakSecrets(t *testing.T) {
	opencode := newFakeUpstream(t, nil)
	deepseek := newFakeUpstream(t, nil)
	cfg := newTestConfig(t, opencode.server.URL, deepseek.server.URL)
	handler, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	for _, line := range handler.Describe() {
		if strings.Contains(line, "oc-secret") || strings.Contains(line, "ds-secret") {
			t.Fatalf("Describe leaked a secret: %s", line)
		}
	}
}

func TestExplicitProxy(t *testing.T) {
	var mu sync.Mutex
	var received []capturedRequest
	egress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, capturedRequest{
			Method:     r.Method,
			Path:       r.URL.Path,
			RequestURI: r.RequestURI,
			Header:     r.Header.Clone(),
			Body:       body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"via-proxy","object":"chat.completion"}`))
	}))
	defer egress.Close()

	cfg := newTestConfig(t, "http://upstream.invalid", "http://deepseek.invalid")
	cfg.Server.ProxyURL = egress.URL
	cfg.Server.UseEnvProxy = false
	server := startProxy(t, cfg)

	response, body := post(t, server.URL+"/v1/chat/completions",
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %s, body = %s", response.Status, body)
	}
	if !strings.Contains(string(body), "via-proxy") {
		t.Fatalf("body = %s", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("egress proxy received %d requests", len(received))
	}
	request := received[0]
	if !strings.HasPrefix(request.RequestURI, "http://upstream.invalid/inference/go/openai/v1/chat/completions") {
		t.Fatalf("request URI = %q", request.RequestURI)
	}
	if got := request.Header.Get("Authorization"); got != "Bearer oc-secret" {
		t.Fatalf("authorization at the proxy = %q", got)
	}
}

func TestBuildProxyModes(t *testing.T) {
	cases := []struct {
		name    string
		server  config.Server
		mode    string
		wantErr bool
	}{
		{"environment", config.Server{UseEnvProxy: true}, "environment", false},
		{"direct", config.Server{UseEnvProxy: false}, "direct", false},
		{"explicit", config.Server{UseEnvProxy: true, ProxyURL: "http://proxy:3128"}, "explicit", false},
		{"bad", config.Server{ProxyURL: "://bad"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxyFunc, mode, err := buildProxy(tc.server)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode != tc.mode {
				t.Fatalf("mode = %q, want %q", mode, tc.mode)
			}
			if mode == "direct" && proxyFunc != nil {
				t.Fatal("direct mode returned a proxy function")
			}
			if mode != "direct" && proxyFunc == nil {
				t.Fatal("proxy mode returned a nil proxy function")
			}
		})
	}
}

func TestBuildProxyErrorDoesNotLeak(t *testing.T) {
	_, _, err := buildProxy(config.Server{ProxyURL: "http://user:supersecret@[::bad"})
	if err == nil {
		t.Fatal("malformed proxy URL accepted")
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("buildProxy error leaks proxy credentials: %v", err)
	}
}

func ExampleProxy() {
	fmt.Println("safeproxy forwards /v1/chat/completions and /v1/responses")
	// Output: safeproxy forwards /v1/chat/completions and /v1/responses
}
