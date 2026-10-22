package routing

import (
	"errors"
	"testing"

	"github.com/Nikita-prog-art/safeproxy/internal/config"
)

func testRouter(t *testing.T) *Router {
	t.Helper()
	router, err := New(config.Routing{
		DefaultUpstream: "opencode",
		Models: map[string]string{
			"deepseek-flash": "deepseek",
			"my-model":       "deepseek",
		},
		Prefixes: map[string]string{
			"opencode": "opencode",
			"deepseek": "deepseek",
		},
	}, []string{"opencode", "deepseek"})
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func TestResolve(t *testing.T) {
	router := testRouter(t)
	cases := []struct {
		model    string
		forced   string
		upstream string
		resolved string
	}{
		{"deepseek-v4.1-flash", "", "opencode", "deepseek-v4.1-flash"},
		{"deepseek-flash", "", "deepseek", "deepseek-flash"},
		{"deepseek/deepseek-flash", "", "deepseek", "deepseek-flash"},
		{"opencode/glm-5.3", "", "opencode", "glm-5.3"},
		{"unknown/vendor-model", "", "opencode", "unknown/vendor-model"},
		{"deepseek-v4.1-flash", "deepseek", "deepseek", "deepseek-v4.1-flash"},
		{"deepseek/deepseek-v4.1-flash", "deepseek", "deepseek", "deepseek-v4.1-flash"},
		{"deepseek-flash", "opencode", "opencode", "deepseek-flash"},
	}
	for _, tc := range cases {
		decision, err := router.Resolve(tc.model, tc.forced)
		if err != nil {
			t.Fatalf("Resolve(%q, %q): %v", tc.model, tc.forced, err)
		}
		if decision.Upstream != tc.upstream || decision.Model != tc.resolved {
			t.Fatalf("Resolve(%q, %q) = %+v, want %s/%s", tc.model, tc.forced, decision, tc.upstream, tc.resolved)
		}
	}
}

func TestResolveErrors(t *testing.T) {
	router := testRouter(t)
	if _, err := router.Resolve("", ""); err == nil {
		t.Fatal("empty model accepted")
	}
	if _, err := router.Resolve("deepseek/", ""); err == nil {
		t.Fatal("empty model after prefix accepted")
	}
	if _, err := router.Resolve("x", "missing"); err == nil {
		t.Fatal("unknown forced upstream accepted")
	}
}

func TestAllowDeny(t *testing.T) {
	router, err := New(config.Routing{
		DefaultUpstream: "opencode",
		Models:          map[string]string{},
		Prefixes:        map[string]string{"deepseek": "deepseek"},
		AllowModels:     []string{"glm-*", "deepseek-flash"},
		DenyModels:      []string{"*-free"},
	}, []string{"opencode", "deepseek"})
	if err != nil {
		t.Fatal(err)
	}
	if !router.Allows("glm-5.3") {
		t.Fatal("glm-5.3 should be allowed")
	}
	if !router.Allows("deepseek-flash") {
		t.Fatal("deepseek-flash should be allowed")
	}
	if router.Allows("glm-free") {
		t.Fatal("deny should win")
	}
	if router.Allows("gpt-6") {
		t.Fatal("unlisted model should be denied")
	}
	_, err = router.Resolve("gpt-6", "")
	var notAllowed *NotAllowedError
	if !errors.As(err, &notAllowed) {
		t.Fatalf("Resolve error = %v, want NotAllowedError", err)
	}
	_, err = router.Resolve("glm-free", "")
	var denied *DeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("Resolve error = %v, want DeniedError", err)
	}
}

func TestBadPattern(t *testing.T) {
	if _, err := New(config.Routing{
		DefaultUpstream: "opencode",
		AllowModels:     []string{"["},
	}, []string{"opencode"}); err == nil {
		t.Fatal("invalid pattern accepted")
	}
}
