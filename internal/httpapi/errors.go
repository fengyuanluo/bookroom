package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/kosync"
	"bookroom/internal/legadoworker"
)

// family is the wire dialect of a route.
type family int

const (
	native family = iota
	readestSync
	readestReplica
	gotrue
	kosyncFam
	opdsFam
	proxyFam
)

func familyOf(path string) family {
	switch {
	case strings.HasPrefix(path, "/api/sync/replica"):
		return readestReplica
	case path == "/api/sync" || path == "/api/sync/vocabulary" || strings.HasPrefix(path, "/api/storage"):
		return readestSync
	case strings.HasPrefix(path, "/auth/v1/"):
		return gotrue
	case strings.HasPrefix(path, "/kosync/"):
		return kosyncFam
	case path == "/opds" || strings.HasPrefix(path, "/opds/"):
		return opdsFam
	case strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/api/v1/"):
		return proxyFam
	}
	return native
}

// renderError writes err in the dialect of the route. Unexpected errors are logged and hidden.
// Every detail passes sanitizeErrorDetail first (F-51): this is the single error exit, so no
// handler can leak SQL, file paths, resolved IPs or upstream URLs by formatting err.Error().
func (s *Server) renderError(c *gin.Context, err error) {
	if c.Writer.Written() {
		if s.Log != nil {
			s.Log.Warn("error after response started", "path", canonicalPath(c), "err", err)
		}
		return
	}
	var mbe *http.MaxBytesError
	var ae *apperr.Error
	if bodyBudgetExceeded(c) || errors.Is(err, errBodyBudgetExceeded) {
		ae = bodyBudgetError()
	} else if errors.As(err, &mbe) {
		ae = apperr.TooLarge("request body too large")
	} else if errors.Is(err, legadoworker.ErrWorkerBusy) {
		ae = apperr.New(http.StatusTooManyRequests, "worker-busy", "legado worker at capacity, retry later")
		ae.Header = http.Header{"Retry-After": {"5"}}
	} else if errors.Is(err, legadoworker.ErrRequestTooLarge) || errors.Is(err, legadoworker.ErrResponseTooLarge) {
		ae = apperr.TooLarge("legado worker frame exceeds size limit")
	} else if errors.Is(err, legadoworker.ErrWorkerClosed) {
		ae = apperr.New(http.StatusServiceUnavailable, "worker-closed", "legado worker is shutting down")
	} else if parsed, ok := apperr.As(err); ok {
		ae = parsed
		if ae.Status >= 500 && s.Log != nil {
			s.Log.Error("request failed", "method", c.Request.Method, "path", canonicalPath(c), "err", err)
		}
	} else if errors.Is(err, context.Canceled) {
		if s.Log != nil {
			s.Log.Debug("request canceled by client", "method", c.Request.Method, "path", canonicalPath(c))
		}
		ae = apperr.New(499, "client-closed", "request canceled")
	} else {
		if s.Log != nil {
			s.Log.Error("request failed", "method", c.Request.Method, "path", canonicalPath(c), "err", err)
		}
		ae = apperr.New(http.StatusInternalServerError, "internal", "internal server error")
	}
	detail := sanitizeErrorDetail(ae.Detail, ae.Status)
	for k, vs := range ae.Header {
		for _, v := range vs {
			c.Writer.Header().Add(k, v)
		}
	}
	if ae.Body != nil {
		c.JSON(ae.Status, ae.Body)
		return
	}
	switch familyOf(canonicalPath(c)) {
	case readestSync:
		status := ae.Status
		if status == http.StatusUnauthorized {
			status = http.StatusForbidden // Readest answers 403 {"error": "Not authenticated"}
		}
		c.JSON(status, api.ReadestError{Error: detail})
	case proxyFam:
		c.JSON(ae.Status, api.ReadestError{Error: detail})
	case readestReplica:
		code := api.ReplicaErrorCode("SERVER")
		switch ae.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			code = "AUTH"
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
			code = "VALIDATION"
		}
		c.JSON(ae.Status, api.ReplicaError{Error: detail, Code: code})
	case gotrue:
		code := "server_error"
		switch ae.Status {
		case http.StatusBadRequest:
			code = "invalid_request"
		case http.StatusUnauthorized:
			code = "invalid_grant"
		case http.StatusTooManyRequests:
			code = "over_request_rate_limit"
		}
		c.JSON(ae.Status, api.GoTrueError{Error: code, ErrorDescription: detail, Msg: &detail, Code: &ae.Status})
	case kosyncFam:
		code := kosync.CodeInvalidRequest
		if ae.Status == http.StatusUnauthorized {
			code = kosync.CodeUnauthorized
		}
		c.JSON(ae.Status, api.KosyncError{Code: code, Message: detail})
	case opdsFam:
		if ae.Status == http.StatusUnauthorized {
			c.Header("WWW-Authenticate", `Basic realm="BookRoom", charset="UTF-8"`)
		}
		c.Data(ae.Status, "text/plain; charset=utf-8", []byte(detail))
	default:
		code := problemCode(ae)
		title := http.StatusText(ae.Status)
		if title == "" && ae.Status == 499 {
			title = "Client Closed Request"
		}
		prob := api.Problem{
			Type: "/problems/" + ae.Code, Title: title, Status: ae.Status,
			Code: &code, Detail: &detail, Instance: new(redactPath(c.Request.URL.Path)),
			Retryable: problemRetryable(ae),
		}
		if ra := ae.Header.Get("Retry-After"); ra != "" {
			if n, err := strconv.Atoi(ra); err == nil {
				prob.RetryAfterSeconds = &n
			}
		}
		if rid := c.Writer.Header().Get("X-Request-Id"); rid != "" {
			prob.TraceId = &rid
		} else if rid := c.GetHeader("X-Request-ID"); rid != "" {
			prob.TraceId = &rid
		}
		c.Header("Content-Type", "application/problem+json")
		c.JSON(ae.Status, prob)
	}
}

func problemRetryable(ae *apperr.Error) bool {
	switch ae.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// problemCode maps internal hyphenated apperr codes onto the OpenAPI ProblemCode enum (F-51), so
// the wire contract and the implementation cannot drift apart silently.
func problemCode(ae *apperr.Error) api.ProblemCode {
	switch ae.Code {
	case "bad-request":
		return api.ProblemCodeBadRequest
	case "invalid-request":
		return api.ProblemCodeValidationFailed
	case "not-found":
		return api.ProblemCodeNotFound
	case "too-large", "image-too-large":
		return api.ProblemCodeTooLarge
	case "unsupported-format":
		return api.ProblemCodeUnsupportedMediaType
	case "upstream":
		return api.ProblemCodeUpstreamError
	case "upstream-timeout", "client-closed":
		return api.ProblemCodeTimeout
	case "rate-limited":
		return api.ProblemCodeRateLimited
	case "method-not-allowed":
		// 405 has no dedicated ProblemCode in the v1 enum; map to the closest existing member.
		return api.ProblemCodeBadRequest
	case "internal":
		return api.ProblemCodeInternalError
	case "unavailable", "service-unavailable", "worker-closed":
		return api.ProblemCodeUpstreamError
	case "gone":
		return api.ProblemCodeNotFound
	case "legado_unavailable":
		return api.ProblemCodeSourceNotReady
	case "ssrf-blocked":
		return api.ProblemCodeSsrfBlocked
	case "too-many-sources":
		return api.ProblemCodeQuotaExhausted
	}
	if code := api.ProblemCode(ae.Code); code.Valid() {
		return code
	}
	switch ae.Status {
	case http.StatusBadRequest:
		return api.ProblemCodeBadRequest
	case http.StatusUnauthorized:
		return api.ProblemCodeUnauthorized
	case http.StatusForbidden:
		return api.ProblemCodeForbidden
	case http.StatusNotFound, http.StatusGone:
		return api.ProblemCodeNotFound
	case http.StatusConflict:
		return api.ProblemCodeConflict
	case http.StatusRequestEntityTooLarge:
		return api.ProblemCodeTooLarge
	case http.StatusUnsupportedMediaType:
		return api.ProblemCodeUnsupportedMediaType
	case http.StatusUnprocessableEntity:
		return api.ProblemCodeValidationFailed
	case http.StatusTooManyRequests:
		return api.ProblemCodeRateLimited
	case http.StatusBadGateway:
		return api.ProblemCodeUpstreamError
	case http.StatusServiceUnavailable:
		return api.ProblemCodeUpstreamError
	case http.StatusGatewayTimeout:
		return api.ProblemCodeTimeout
	default:
		return api.ProblemCodeInternalError
	}
}

var (
	errURLRe      = regexp.MustCompile(`https?://[^\s"'<>]+`)
	errIPPortRe   = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`)
	errIPv6Re     = regexp.MustCompile(`\[[0-9a-fA-F:]+(?:%[A-Za-z0-9._-]+)?\](?::\d+)?`)
	errBareIPv6Re = regexp.MustCompile(`(?i)(?:[0-9a-f]{0,4}:){2,7}(?:(?:\d{1,3}\.){3}\d{1,3}|[0-9a-f]{0,4})(?:%[A-Za-z0-9._-]+)?`)
	errAbsPathRe  = regexp.MustCompile(`(?:/[A-Za-z0-9._~!$&'()*+,;=:@%-]+){2,}`)
	errDialRe     = regexp.MustCompile(`(?i)\b(dial|connect|lookup|read|write) (tcp|udp)[^:]*:\s*`)
)

// sanitizeErrorDetail makes a detail safe to show clients: credentials and signed URLs are
// scrubbed, upstream URLs lose their path/query, IPs (IPv4 and bracketed/bare IPv6) and
// filesystem paths are masked, netutil/prohibited-ip and database internals collapse to a
// fixed generic message on all status codes, and the result is capped at 512 bytes.
func sanitizeErrorDetail(detail string, status int) string {
	detail = strings.TrimSpace(redactSensitiveText(detail))
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "sqlite:") || strings.Contains(lower, "sqlite3") ||
		strings.Contains(lower, "sqlite error") || strings.Contains(lower, "unique constraint") ||
		strings.Contains(lower, "foreign key constraint") || strings.Contains(lower, "no such table") ||
		strings.Contains(lower, "database is locked") || strings.Contains(lower, "sql:") {
		return genericDetail(status)
	}
	if strings.Contains(lower, "netutil:") || strings.Contains(lower, "prohibited ip") {
		if status >= 500 {
			return genericDetail(status)
		}
		return "target address not allowed"
	}
	if status >= 500 && (strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "goroutine ") ||
		strings.Contains(lower, "panic:")) {
		return genericDetail(status)
	}
	detail = errURLRe.ReplaceAllStringFunc(detail, func(u string) string {
		// Keep scheme+host for debuggability; drop path and query, which carry tokens.
		rest := strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
		host, _, _ := strings.Cut(rest, "/")
		host, _, _ = strings.Cut(host, "?")
		if i := strings.LastIndex(host, "@"); i >= 0 {
			host = host[i+1:] // strip userinfo credentials (B2-18)
		}
		hostname, _, _ := strings.Cut(host, ":")
		if host == "" || errIPPortRe.MatchString(host) || !strings.Contains(hostname, ".") {
			return "[upstream]" // internal single-label host:port stays hidden
		}
		scheme := "http"
		if strings.HasPrefix(u, "https://") {
			scheme = "https"
		}
		return scheme + "://" + host + "/[redacted]"
	})
	detail = errDialRe.ReplaceAllString(detail, "")
	detail = errIPv6Re.ReplaceAllString(detail, "[ip]")
	detail = errBareIPv6Re.ReplaceAllStringFunc(detail, func(cand string) string {
		if addr, err := netip.ParseAddr(cand); err == nil && addr.Is6() {
			return "[ip]"
		}
		return cand
	})
	detail = errIPPortRe.ReplaceAllString(detail, "[ip]")
	detail = errAbsPathRe.ReplaceAllStringFunc(detail, func(p string) string {
		// API route shapes are fine to show; filesystem paths are not.
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/problems/") ||
			strings.HasPrefix(p, "/opds") || strings.HasPrefix(p, "/kosync/") || strings.HasPrefix(p, "/auth/") {
			return redactPath(p)
		}
		return "[path]"
	})
	detail = strings.Join(strings.Fields(detail), " ")
	if detail == "" {
		return genericDetail(status)
	}
	return truncateErrorDetail(detail, maxErrorDetailBytes)
}

func genericDetail(status int) string {
	switch status {
	case http.StatusBadGateway:
		return "upstream request failed"
	case http.StatusGatewayTimeout:
		return "upstream request timed out"
	case http.StatusServiceUnavailable:
		return "service unavailable"
	default:
		if status >= 500 {
			return "internal server error"
		}
		return http.StatusText(status)
	}
}
