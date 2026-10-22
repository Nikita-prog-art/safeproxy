package proxy

import (
	"strings"
	"testing"
)

func TestRedactUserinfo(t *testing.T) {
	input := `proxy "http://user:pass@proxy:3128" failed: socks5://name:secret@proxy:1080`
	got := redactUserinfo(input)
	if strings.Contains(got, "user:pass") || strings.Contains(got, "name:secret") {
		t.Fatalf("credentials not redacted: %s", got)
	}
	if !strings.Contains(got, "http://<redacted>@proxy:3128") {
		t.Fatalf("unexpected redaction: %s", got)
	}
	if plain := redactUserinfo("no urls here"); plain != "no urls here" {
		t.Fatalf("plain text changed: %q", plain)
	}
}
