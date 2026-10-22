package proxy

import (
	"net/http"
	"strings"
)

var hopByHop = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"proxy-connection":    true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// blockedRequestHeaders are never forwarded from the agent. Credentials and
// transport framing are set by the proxy; client-selected identity headers
// could otherwise override the server-controlled routing.
var blockedRequestHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"host":                true,
	"content-length":      true,
	"x-api-key":           true,
	"api-key":             true,
	"x-opencode-client":   true,
	"x-opencode-org-id":   true,
	"x-opencode-session":  true,
	"n-session":           true,
	"n-client":            true,
	"x-forwarded-for":     true,
	"x-forwarded-host":    true,
	"x-forwarded-proto":   true,
	"x-real-ip":           true,
	"forwarded":           true,
	"openai-organization": true,
	"openai-project":      true,
	"x-request-id":        true,
}

func skipRequestHeader(name string) bool {
	lower := strings.ToLower(name)
	return hopByHop[lower] || blockedRequestHeaders[lower] || strings.HasPrefix(lower, "x-safeproxy-")
}

// copyRequestHeaders copies end-to-end client headers.
func copyRequestHeaders(dst, src http.Header) {
	for name, values := range src {
		if skipRequestHeader(name) {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for name, values := range src {
		lower := strings.ToLower(name)
		if hopByHop[lower] || lower == "content-length" || lower == "x-request-id" {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func joinPath(basePath, endpoint string) string {
	basePath = strings.TrimRight(basePath, "/")
	if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}
	return basePath + endpoint
}

func joinQuery(baseQuery, requestQuery string) string {
	switch {
	case baseQuery == "":
		return requestQuery
	case requestQuery == "":
		return baseQuery
	default:
		return baseQuery + "&" + requestQuery
	}
}

func bearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) >= 7 && strings.EqualFold(header[:7], "bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}
