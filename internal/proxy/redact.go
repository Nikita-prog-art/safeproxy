package proxy

import "regexp"

// userinfoURL matches scheme://user:pass@ in an error or log message.
var userinfoURL = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]+@`)

// redactUserinfo removes credentials from URLs before they reach a log line.
// The explicit proxy URL is allowed to carry Proxy-Authorization credentials;
// a malformed or unreachable proxy must not cause those to be printed.
func redactUserinfo(text string) string {
	return userinfoURL.ReplaceAllString(text, `${1}<redacted>@`)
}
