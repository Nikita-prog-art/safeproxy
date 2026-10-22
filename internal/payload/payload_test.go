package payload

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProbeSeedStableAcrossGrowth(t *testing.T) {
	first := `{
		"model": "glm-5.3",
		"messages": [
			{"role": "system", "content": "You are a careful agent."},
			{"role": "user", "content": "Start the task."}
		]
	}`
	grown := `{
		"model": "glm-5.3",
		"messages": [
			{"role": "system", "content": "You are a careful agent."},
			{"role": "user", "content": "Start the task."},
			{"role": "assistant", "content": "Working on it."},
			{"role": "user", "content": "Continue."}
		]
	}`
	other := `{
		"model": "glm-5.3",
		"messages": [
			{"role": "user", "content": "A different conversation."}
		]
	}`
	a := mustProbe(t, first).Seed()
	b := mustProbe(t, grown).Seed()
	c := mustProbe(t, other).Seed()
	if a == "" || a != b {
		t.Fatalf("seed not stable: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("different conversations share a seed: %q", a)
	}
}

func TestProbeSeedResponses(t *testing.T) {
	probe := mustProbe(t, `{
		"model": "deepseek-flash",
		"instructions": "Be terse.",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Hello"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Hi"}]}
		]
	}`)
	seed := probe.Seed()
	if !strings.Contains(seed, "Be terse.") || !strings.Contains(seed, "Hello") {
		t.Fatalf("seed = %q", seed)
	}
	if strings.Contains(seed, "Hi") {
		t.Fatalf("seed should stop at the first user message: %q", seed)
	}
}

func TestReadSizedLargeBody(t *testing.T) {
	huge := strings.Repeat("x", 2<<20)
	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"` + huge + `"}]}`
	probe, err := ReadSized(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Model != "glm-5.3" {
		t.Fatalf("model = %q", probe.Model)
	}
	if len(probe.RawPrefix) == 0 {
		t.Fatal("large body did not retain a raw prefix")
	}
	first := probe.Seed()

	grown := `{"model":"glm-5.3","messages":[{"role":"user","content":"` + huge + `"},{"role":"assistant","content":"ok"}]}`
	probe, err = ReadSized(strings.NewReader(grown), int64(len(grown)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Seed() != first {
		t.Fatal("large-body seed changed when the conversation grew")
	}

	other := `{"model":"glm-5.3","messages":[{"role":"user","content":"different"}]}`
	probe, err = ReadSized(strings.NewReader(other), int64(len(other)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Seed() == first {
		t.Fatal("different large-body prefix produced the same seed")
	}
}

func TestReadSizedSmallBody(t *testing.T) {
	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`
	probe, err := ReadSized(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Model != "glm-5.3" || len(probe.RawPrefix) != 0 {
		t.Fatalf("probe = %+v", probe)
	}
	if probe.Seed() == "" {
		t.Fatal("empty seed")
	}
}

func TestTextOf(t *testing.T) {
	cases := map[string]string{
		`"hello"`: "hello",
		`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`: "a\nb",
		`[{"type":"input_image","image_url":"x"}]`:                "",
	}
	for input, want := range cases {
		if got := TextOf(json.RawMessage(input)); got != want {
			t.Fatalf("TextOf(%s) = %q, want %q", input, got, want)
		}
	}
}

func TestRewriteModel(t *testing.T) {
	body := []byte(`{"model":"deepseek/deepseek-flash","messages":[{"role":"user","content":"hi"}],"temperature":0.2,"max_tokens":10}`)
	rewritten, err := RewriteModel(body, "deepseek-flash")
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(rewritten, &object); err != nil {
		t.Fatal(err)
	}
	if object["model"] != "deepseek-flash" {
		t.Fatalf("model = %v", object["model"])
	}
	if object["temperature"] != 0.2 || object["max_tokens"] != float64(10) {
		t.Fatalf("other fields changed: %#v", object)
	}
	if _, err := RewriteModel([]byte(`[]`), "x"); err == nil {
		t.Fatal("array body accepted")
	}
}

func mustProbe(t *testing.T, body string) Probe {
	t.Helper()
	probe, err := Read(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return probe
}
