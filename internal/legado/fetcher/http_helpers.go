package fetcher

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/apperr"
	"bookroom/internal/legado/platform/ssrfnet"
)

const (
	// maxDataURIRawBytes caps data: URIs at 4 MiB prior to decoding.
	maxDataURIRawBytes = 4 << 20
	charsetSniffLimit  = 4096
)

var (
	legadoProxyPattern = regexp.MustCompile(`^(?i)([a-z0-9]+)://([^/@]+):(\d{1,5})@([^@]*)@(.*)$`)
	metaCharsetPattern = regexp.MustCompile(`(?is)<meta[^>]*?charset\s*=\s*["']?\s*([a-z0-9_.:\-]+)`)
)

// errResponseTooLarge is a typed sentinel for bounded body/decoding overflows.
var errResponseTooLarge = errors.New("response body too large")

type errRequestSent struct {
	underlying error
}

func (e *errRequestSent) Error() string {
	if e.underlying != nil {
		return e.underlying.Error()
	}
	return "request may have been sent"
}

func (e *errRequestSent) Unwrap() error { return e.underlying }

// retryable reports whether err may be replayed for req. Idempotent verbs (GET/HEAD) may retry
// transient upstream blips (keep-alive EOF/reset, 408, 429, 5xx) because replaying them cannot
// duplicate a side effect; mutable verbs stay strict once bytes may have been written.
func retryable(req domain.FetchRequest, err error) bool {
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	idempotent := method == http.MethodGet || method == http.MethodHead
	var sent *errRequestSent
	requestSent := errors.As(err, &sent)
	if !idempotent && requestSent {
		return false
	}
	if errors.Is(err, domain.ErrFetchBlocked) || errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, ssrfnet.ErrCredentialedDowngrade) {
		return false
	}
	if errors.Is(err, errResponseTooLarge) || errors.Is(err, ssrfnet.ErrTooManyRedirects) {
		return false
	}
	// A truncated/reset response body is a transient upstream keep-alive or proxy blip.
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return idempotent
	}
	ae := domain.ClassifyAppError(err)
	switch ae.Code {
	case apperr.CodeChallengeRequired, apperr.CodeUnsupportedBrowserCapability, apperr.CodeSSRFBlocked:
		return false
	}
	if ae.Code == apperr.CodeRateLimited || ae.Status == http.StatusRequestTimeout {
		return idempotent
	}
	if ae.Status >= 500 {
		return true
	}
	if ae.Status >= 400 && ae.Status < 500 {
		return false
	}
	return true
}

// transientStatus reports whether a non-2xx status returned with AllowNonSuccess is worth
// replaying. Only idempotent verbs qualify; 408/429/5xx are upstream blips.
func transientStatus(req domain.FetchRequest, status int) bool {
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func hasGzipMagic(body []byte) bool {
	return len(body) >= 2 && body[0] == 0x1f && body[1] == 0x8b
}

// validHeaderToken checks whether key is a valid RFC 7230 HTTP token.
func validHeaderToken(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", r):
		default:
			return false
		}
	}
	return true
}

func stripHeaderCRLF(value string) string {
	if !strings.ContainsAny(value, "\r\n") {
		return value
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, value)
}

func parseProxy(raw string) (*url.URL, error) {
	var proxyURL *url.URL
	if m := legadoProxyPattern.FindStringSubmatch(raw); m != nil {
		proxyURL = &url.URL{
			Scheme: strings.ToLower(m[1]),
			Host:   net.JoinHostPort(strings.Trim(m[2], "[]"), m[3]),
		}
		if m[4] != "" && m[5] != "" {
			proxyURL.User = url.UserPassword(m[4], m[5])
		}
	} else {
		parsed, err := url.Parse(raw)
		if err != nil {
			return nil, errors.New("invalid proxy: malformed url")
		}
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		proxyURL = parsed
	}
	switch proxyURL.Scheme {
	case "http", "https", "socks5", "socks5h":
	case "socks4":
		return nil, errors.New("invalid proxy: socks4 is not supported, use socks5")
	default:
		return nil, errors.New("invalid proxy: unsupported scheme")
	}
	if proxyURL.Hostname() == "" || proxyURL.Port() == "" {
		return nil, errors.New("invalid proxy: host and port are required")
	}
	return proxyURL, nil
}

func decodeTextResponseBody(body []byte, contentType string, maxBodyBytes int64) ([]byte, error) {
	if strings.TrimSpace(contentType) == "" {
		contentType = "text/html; charset=" + sniffCharset(body)
	} else if !looksLikeTextContent(contentType) {
		return body, nil
	}
	label := charsetLabel(contentType)
	if label == "" {
		if label = sniffCharset(body); label == "" {
			return body, nil
		}
	}
	if strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "utf8") {
		trimmed := bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
		if int64(len(trimmed)) > maxBodyBytes {
			return nil, errResponseTooLarge
		}
		if utf8.Valid(trimmed) {
			return trimmed, nil
		}
	}
	decoded, err := io.ReadAll(io.LimitReader(
		transform.NewReader(bytes.NewReader(body), encodingFromLabel(label).NewDecoder()), maxBodyBytes+1))
	if err != nil {
		return body, err
	}
	if int64(len(decoded)) > maxBodyBytes {
		return nil, errResponseTooLarge
	}
	return decoded, nil
}

func charsetLabel(contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return params["charset"]
}

func encodingFromLabel(label string) encoding.Encoding {
	if e, _ := charset.Lookup(label); e != nil {
		return e
	}
	return encoding.Nop
}

func looksLikeTextContent(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(contentType, "text/") ||
		strings.HasPrefix(contentType, "application/json") ||
		strings.HasPrefix(contentType, "application/xml") ||
		strings.HasPrefix(contentType, "application/xhtml+xml") ||
		strings.HasPrefix(contentType, "application/javascript") ||
		strings.HasPrefix(contentType, "application/x-javascript")
}

func sniffCharset(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte{0xEF, 0xBB, 0xBF}):
		return "utf-8"
	case bytes.HasPrefix(body, []byte{0xFE, 0xFF}):
		return "utf-16be"
	case bytes.HasPrefix(body, []byte{0xFF, 0xFE}):
		return "utf-16le"
	}
	head := body
	if len(head) > charsetSniffLimit {
		head = head[:charsetSniffLimit]
	}
	m := metaCharsetPattern.FindSubmatch(head)
	if m == nil {
		return ""
	}
	label := strings.ToLower(string(m[1]))
	if enc, _ := charset.Lookup(label); enc == nil {
		return ""
	}
	return label
}

func mergeQuery(base url.Values, extra map[string]string) string {
	merged := make(url.Values, len(base)+len(extra))
	for key, values := range base {
		merged[key] = append([]string(nil), values...)
	}
	for key, value := range extra {
		merged.Set(key, value)
	}
	return merged.Encode()
}

func decodeDataURI(raw string) ([]byte, error) {
	if len(raw) > maxDataURIRawBytes {
		return nil, errors.New("data uri exceeds 4 MiB limit")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	data := parsed.Opaque
	if data == "" {
		data = strings.TrimPrefix(raw, "data:")
	}
	parts := strings.SplitN(data, ",", 2)
	if len(parts) != 2 {
		return nil, errors.New("invalid data uri")
	}
	meta, payload := parts[0], parts[1]
	if len(payload) > maxDataURIRawBytes {
		return nil, errors.New("data uri payload exceeds 4 MiB limit")
	}
	if strings.HasSuffix(strings.ToLower(meta), ";base64") {
		return base64.StdEncoding.DecodeString(payload)
	}
	decoded, err := url.QueryUnescape(payload)
	if err != nil {
		return nil, err
	}
	return []byte(decoded), nil
}
