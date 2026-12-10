// Package redact strips credentials, cookies, tokens, and URL secrets from logs and error outputs.
package redact

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const Placeholder = "[REDACTED]"

var sensitiveHeaders = map[string]bool{
	"Authorization":            true,
	"Proxy-Authorization":      true,
	"X-Admin-Key":              true,
	"X-Api-Key":                true,
	"X-Auth-Key":               true,
	"X-Auth-Token":             true,
	"X-Upstream-Authorization": true,
	"Cookie":                   true,
	"Set-Cookie":               true,
}

var (
	bearerRe      = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]+`)
	headerTokenRe = regexp.MustCompile(`(?i)\b(X-Admin-Key|X-Api-Key|X-Auth-Key|X-Auth-Token|X-Upstream-Authorization|Proxy-Authorization|Authorization)\s*[:=]\s*(?:(?:Bearer|Basic)\s+)?([^\s,;'"\)\]]+)`)
	cookieHdrRe   = regexp.MustCompile(`(?i)\b(Set-Cookie|Cookie)\s*:\s*([^\r\n]+)`)
	secretKVRe    = regexp.MustCompile(`(?i)\b(remix_userkey|session_b64|gotd_session_b64|cookie_raw)\s*[:=]\s*([^\s&,;"'\}\)\]]+)`)
	jsonSecretRe  = regexp.MustCompile(`(?i)("(?:remix_userkey|session_b64|gotd_session_b64|cookie_raw|cookies|password|secret|token|access_token|refresh_token|api_key|admin_api_key)"\s*:\s*")([^"]+)(")`)
	sealedKeyRe   = regexp.MustCompile(`v1:[A-Za-z0-9_-]{1,32}:[A-Za-z0-9_-]{16,}`)
	userInfoRe    = regexp.MustCompile(`(https?|socks5h?)://([^/\s:@]+):([^/\s@]+)@`)
	queryParamRe  = regexp.MustCompile(`(?i)([?&](?:token|access_token|refresh_token|api_key|apikey|key|secret|password|passwd|cookie|session|auth|remix_userkey|session_b64|gotd_session_b64)=)([^&\s]+)`)
)

// Headers returns a shallow copy of h with sensitive credential/cookie headers masked.
func Headers(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, vals := range h {
		ck := http.CanonicalHeaderKey(k)
		if sensitiveHeaders[ck] || isSensitiveHeaderName(ck) {
			out[ck] = Placeholder
			continue
		}
		out[ck] = String(strings.Join(vals, ", "))
	}
	return out
}

func isSensitiveHeaderName(canonical string) bool {
	lower := strings.ToLower(canonical)
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "cookie") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "authorization")
}

// String masks tokens, sealed secrets, proxy credentials, inline headers, and sensitive query parameters in free text.
func String(s string) string {
	if s == "" {
		return ""
	}
	s = cookieHdrRe.ReplaceAllString(s, "$1: "+Placeholder)
	s = bearerRe.ReplaceAllString(s, "$1 "+Placeholder)
	s = headerTokenRe.ReplaceAllString(s, "$1: "+Placeholder)
	s = jsonSecretRe.ReplaceAllString(s, "$1"+Placeholder+"$3")
	s = secretKVRe.ReplaceAllString(s, "$1="+Placeholder)
	s = sealedKeyRe.ReplaceAllString(s, "v1:"+Placeholder)
	s = userInfoRe.ReplaceAllString(s, "$1://"+Placeholder+"@")
	s = queryParamRe.ReplaceAllString(s, "$1"+Placeholder)
	return s
}

// URL strips userinfo, query parameters, and fragments from raw URLs for safe logging and error messages.
func URL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return "[invalid-url]"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.ForceQuery = false
	return u.String()
}

// MaskSecret returns an empty string for empty secrets or a uniform placeholder for non-empty secrets.
func MaskSecret(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return Placeholder
}
