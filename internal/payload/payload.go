// Package payload inspects the small part of an inference request the proxy
// needs (model, cache key, first messages) and can rewrite the model field
// without disturbing the rest of the JSON.
package payload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Message is one Chat Completions message.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// Probe is the subset of a Chat Completions or Responses request the proxy
// uses for routing and session affinity.
type Probe struct {
	Model          string          `json:"model"`
	Stream         bool            `json:"stream"`
	PromptCacheKey string          `json:"prompt_cache_key"`
	Instructions   string          `json:"instructions"`
	Input          json.RawMessage `json:"input"`
	Messages       []Message       `json:"messages"`
	Prompt         json.RawMessage `json:"prompt"`
	// RawPrefix is the first few KiB of a large request body. It is hashed
	// for session affinity instead of parsing potentially huge messages.
	RawPrefix []byte `json:"-"`
}

// Read decodes the probe fields from a request body. Callers should prefer
// ReadSized when the body length is known, so a multi-megabyte payload is not
// copied into RawMessage fields just to decide a session id.
func Read(r io.Reader) (Probe, error) {
	var probe Probe
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(&probe); err != nil {
		return Probe{}, fmt.Errorf("request body is not valid JSON: %w", err)
	}
	return probe, nil
}

const (
	semanticProbeLimit = 1 << 20
	rawPrefixLimit     = 32 << 10
)

// ReadSized chooses the safe probe strategy for a body of size bytes. Large
// bodies are scanned by a decoder that ignores messages/input (so they are
// skipped, not allocated), while their prefix is hashed for affinity.
func ReadSized(r io.Reader, size int64) (Probe, error) {
	if size >= 0 && size <= semanticProbeLimit {
		return Read(r)
	}
	prefix := make([]byte, rawPrefixLimit)
	n, err := io.ReadFull(r, prefix)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return Probe{}, fmt.Errorf("read request body: %w", err)
	}
	prefix = prefix[:n]

	var metadata struct {
		Model          string `json:"model"`
		Stream         bool   `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	decoder := json.NewDecoder(io.MultiReader(bytes.NewReader(prefix), r))
	if err := decoder.Decode(&metadata); err != nil {
		return Probe{}, fmt.Errorf("request body is not valid JSON: %w", err)
	}
	return Probe{
		Model:          metadata.Model,
		Stream:         metadata.Stream,
		PromptCacheKey: metadata.PromptCacheKey,
		RawPrefix:      prefix,
	}, nil
}

const (
	maxSeedPart = 8 << 10
	maxSeed     = 24 << 10
)

// Seed returns a stable, bounded text fingerprint of the conversation's
// opening. It intentionally ignores later turns so the OpenCode session id
// stays constant while a conversation grows. It is never sent anywhere; it is
// only hashed.
func (p Probe) Seed() string {
	if len(p.RawPrefix) > 0 {
		sum := sha256.Sum256(p.RawPrefix)
		return "raw:" + hex.EncodeToString(sum[:])
	}
	var builder strings.Builder
	add := func(text string) {
		if text == "" || builder.Len() >= maxSeed {
			return
		}
		text = truncate(text, maxSeedPart)
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(text)
	}
	add(p.Instructions)

	if len(p.Messages) > 0 {
		for _, message := range p.Messages {
			role := strings.ToLower(message.Role)
			if role == "user" {
				add(role + ":" + TextOf(message.Content))
				break
			}
			if role == "system" || role == "developer" {
				add(role + ":" + TextOf(message.Content))
			}
		}
		return builder.String()
	}

	if len(p.Input) > 0 {
		if text := TextOf(p.Input); text != "" {
			add("input:" + text)
			return builder.String()
		}
		var items []struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(p.Input, &items); err == nil {
			for _, item := range items {
				role := strings.ToLower(item.Role)
				if role == "user" {
					add("user:" + TextOf(item.Content))
					break
				}
				if role == "system" || role == "developer" {
					add(role + ":" + TextOf(item.Content))
				}
			}
		}
		return builder.String()
	}

	if len(p.Prompt) > 0 {
		add("prompt:" + TextOf(p.Prompt))
	}
	return builder.String()
}

// TextOf extracts text from the common content shapes: a JSON string, a list
// of content parts, or a single part object. Non-text parts (images, files)
// contribute nothing.
func TextOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var builder strings.Builder
		for _, part := range parts {
			switch part.Type {
			case "text", "input_text", "output_text", "reasoning_text", "":
				if part.Text != "" {
					if builder.Len() > 0 {
						builder.WriteByte('\n')
					}
					builder.WriteString(part.Text)
				}
			}
		}
		return builder.String()
	}
	var object struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &object); err == nil {
		return object.Text
	}
	return ""
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit]
}

// RewriteModel replaces the top-level model field and returns the re-encoded
// body. It is used only when a provider prefix such as "deepseek/" must be
// stripped; the fast path forwards the original bytes untouched.
func RewriteModel(body []byte, model string) ([]byte, error) {
	var object map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return nil, fmt.Errorf("request body is not a JSON object: %w", err)
	}
	if object == nil {
		return nil, fmt.Errorf("request body is not a JSON object")
	}
	rawModel, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	object["model"] = rawModel
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("re-encode request body: %w", err)
	}
	return encoded, nil
}
