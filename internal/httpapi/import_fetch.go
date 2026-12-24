package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"bookroom/internal/apperr"
	"bookroom/internal/netutil"
)

const (
	importUserAgent       = "BookRoom (book importer)"
	defaultImportHeaderTO = 120 * time.Second
	defaultImportIdleTO   = 60 * time.Second
	maxImportRedirects    = 5
)

var (
	errImportTimeout  = errors.New("upstream read timed out")
	errImportTooLarge = errors.New("upstream response exceeds size limit")
)

type callerTokenCtxKey struct{}

func withCallerToken(ctx context.Context, token string) context.Context {
	token = strings.TrimSpace(token)
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, callerTokenCtxKey{}, token)
}

func callerTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(callerTokenCtxKey{}).(string)
	return v
}

func matchesCallerToken(ctx context.Context, headerVal string) bool {
	caller := callerTokenFromContext(ctx)
	if caller == "" {
		return false
	}
	v := strings.TrimSpace(headerVal)
	if v == "" {
		return false
	}
	if strings.EqualFold(v, caller) {
		return true
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(v), "bearer "); ok {
		return strings.TrimSpace(rest) == strings.ToLower(caller)
	}
	return false
}

// ImportFetcher opens SSRF-guarded GET streams for importing books and covers via /api/v1/books/import.
//
// Trust boundary (F-03): the fetcher holds two guards. User-supplied URLs
// (POST /api/v1/books/import, coverUrl) always use the untrusted guard, which
// has no trusted-host exception. The trusted guard is used only for a
// download URL produced by an IsTrusted source, and only while the target
// stays on that source's own获信 origin (scheme+host+port); any other hop
// falls back to the untrusted guard.
type ImportFetcher struct {
	guard         *netutil.Guard // untrusted: never carries trusted-host exceptions
	trustedGuard  *netutil.Guard // trusted: only for IsTrusted source downloads on their bound origin
	allowLoopback bool
	headerTimeout time.Duration
	idleTimeoutNs atomic.Int64
	// One client/transport per fetcher (guard-specific, so trusted and
	// untrusted pools stay separate) instead of a fresh transport per
	// request that could never reuse connections (F-39).
	client        *http.Client
	trustedClient *http.Client // trusted-guard pool, never shared with untrusted (F-03/F-39)
}

// SetIdleTimeout updates the stream idle read timeout safely.
func (f *ImportFetcher) SetIdleTimeout(d time.Duration) {
	f.idleTimeoutNs.Store(int64(d))
}

func (f *ImportFetcher) idleTimeout() time.Duration {
	return time.Duration(f.idleTimeoutNs.Load())
}

// ImportFetchOptions configures ImportFetcher.
type ImportFetchOptions struct {
	AllowLoopback bool // tests only
	TrustedHosts  []string
	HeaderTimeout time.Duration
	IdleTimeout   time.Duration
}

// NewImportFetcher constructs an SSRF-guarded ImportFetcher backed by internal/netutil.
func NewImportFetcher(opts ImportFetchOptions) *ImportFetcher {
	untrustedPolicy := netutil.Policy{
		AllowLoopback: opts.AllowLoopback,
		DialTimeout:   15 * time.Second,
	}
	if !opts.AllowLoopback {
		// Enforce standard HTTP/HTTPS ports across initial hop and redirects for untrusted fetches (S7-12).
		untrustedPolicy.AllowedPorts = []uint16{80, 443}
	}
	g := netutil.MustGuard(untrustedPolicy)
	trusted := netutil.MustGuard(netutil.Policy{
		AllowLoopback:        opts.AllowLoopback,
		AllowTrustedInternal: len(opts.TrustedHosts) > 0,
		TrustedHosts:         opts.TrustedHosts,
		DialTimeout:          15 * time.Second,
	})
	ht := opts.HeaderTimeout
	if ht <= 0 {
		ht = defaultImportHeaderTO
	}
	it := opts.IdleTimeout
	if it <= 0 {
		it = defaultImportIdleTO
	}
	f := &ImportFetcher{guard: g, trustedGuard: trusted, allowLoopback: opts.AllowLoopback, headerTimeout: ht}
	f.idleTimeoutNs.Store(int64(it))
	f.client = &http.Client{
		Transport: &http.Transport{
			DialContext:         g.DialContext,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 4,
			MaxConnsPerHost:     8,
			IdleConnTimeout:     60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	f.trustedClient = &http.Client{
		Transport: &http.Transport{
			DialContext:         trusted.DialContext,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 4,
			MaxConnsPerHost:     8,
			IdleConnTimeout:     60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return f
}

type importFetchRequest struct {
	URL      string
	Headers  map[string]string
	MaxBytes int64
	Accept   string
	// TrustedSourceOrigin, when set, is the BookSourceURL of an IsTrusted
	// source that produced URL server-side. Only targets on this exact origin
	// may use the trusted guard; everything else is untrusted. Never set this
	// from client input.
	TrustedSourceOrigin string
	// SourceOrigin, when set, is the BookSourceURL of any (trusted or untrusted)
	// book source whose headers are attached; headers are stripped whenever URL
	// does not match SourceOrigin (S7-11).
	SourceOrigin string
	// AllowedPorts, when non-empty, restricts every hop (initial + redirects)
	// to those effective ports (S7-12).
	AllowedPorts []uint16
}

// guardFor returns the guard allowed for target under this request's trust
// binding. A trusted binding applies only on the bound origin and only when
// that origin itself matches the operator trusted-host allowlist.
func (f *ImportFetcher) guardFor(r importFetchRequest, target *url.URL) *netutil.Guard {
	if f.trustedGuard == nil || strings.TrimSpace(r.TrustedSourceOrigin) == "" {
		return f.guard
	}
	origin, err := url.Parse(strings.TrimSpace(r.TrustedSourceOrigin))
	if err != nil || origin.Host == "" {
		return f.guard
	}
	if !netutil.SameOrigin(origin, target) {
		return f.guard
	}
	if !f.allowLoopback && !f.trustedGuard.IsTrustedURL(target) {
		return f.guard
	}
	return f.trustedGuard
}

type importFetchResponse struct {
	Status   int
	Header   http.Header
	Body     io.ReadCloser
	FinalURL string
}

func (f *ImportFetcher) FetchBookStream(ctx context.Context, r importFetchRequest) (*importFetchResponse, error) {
	start, err := url.Parse(strings.TrimSpace(r.URL))
	if err != nil || start.Host == "" || start.User != nil {
		return nil, apperr.BadRequest("invalid url")
	}
	if start.Scheme != "http" && start.Scheme != "https" {
		return nil, apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", "only http(s) URLs are supported")
	}
	reqHeaders := r.Headers
	originRaw := strings.TrimSpace(r.TrustedSourceOrigin)
	if originRaw == "" {
		originRaw = strings.TrimSpace(r.SourceOrigin)
	}
	if originRaw != "" {
		// Source headers (may carry credentials for the source origin) must not
		// leak to a download host on a different origin or over an https->http downgrade (S7-11).
		if origin, oerr := url.Parse(originRaw); oerr != nil || !netutil.SameOrigin(origin, start) {
			reqHeaders = nil
		}
	}
	header, err := buildImportHeaders(ctx, reqHeaders, r.Accept)
	if err != nil {
		return nil, err
	}
	// When no trusted origin or explicit authenticated caller binding exists, never send
	// credentials in cleartext over plain HTTP (S7-11).
	if strings.TrimSpace(r.TrustedSourceOrigin) == "" && strings.EqualFold(start.Scheme, "http") {
		if strings.TrimSpace(r.SourceOrigin) != "" || callerTokenFromContext(ctx) == "" {
			stripSensitiveImportHeaders(header)
		}
	}
	hadCreds := netutil.HasSensitiveHeaders(header) || len(reqHeaders) > 0

	reqCtx, cancel := context.WithCancel(ctx)
	curURL := start
	curHdr := header
	var resp *http.Response

	for hop := 0; ; hop++ {
		if err := checkImportAllowedPorts(curURL, r.AllowedPorts); err != nil {
			cancel()
			return nil, mapImportNetErr(err)
		}
		hopGuard := f.guardFor(r, curURL)
		if err := hopGuard.ValidateURL(curURL); err != nil {
			cancel()
			return nil, mapImportNetErr(err)
		}
		var timedOut atomic.Bool
		var state atomic.Int32
		timer := time.AfterFunc(f.headerTimeout, func() {
			if state.CompareAndSwap(0, 2) {
				timedOut.Store(true)
				cancel()
			}
		})
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, curURL.String(), nil)
		if reqErr != nil {
			timer.Stop()
			cancel()
			return nil, apperr.BadRequest("invalid url")
		}
		req.Header = curHdr.Clone()
		// Reuse the guard-specific pooled client (F-39); trusted and
		// untrusted pools must never mix (F-03). Struct-literal fetchers
		// in tests fall back to a per-hop client on the hop guard.
		client := f.client
		if hopGuard == f.trustedGuard {
			client = f.trustedClient
		}
		if client == nil {
			client = &http.Client{
				Transport: &http.Transport{
					DialContext:       hopGuard.DialContext,
					ForceAttemptHTTP2: true,
				},
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
		}
		rresp, doErr := client.Do(req)
		won := state.CompareAndSwap(0, 1)
		timer.Stop()
		if !won || timedOut.Load() {
			if rresp != nil {
				rresp.Body.Close()
			}
			cancel()
			return nil, apperr.New(http.StatusGatewayTimeout, "upstream-timeout", "upstream server timed out")
		}
		if doErr != nil {
			cancel()
			return nil, mapImportNetErr(doErr)
		}
		loc := rresp.Header.Get("Location")
		if rresp.StatusCode < 300 || rresp.StatusCode >= 400 || loc == "" {
			resp = rresp
			break
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(rresp.Body, 64<<10))
		rresp.Body.Close()
		if hop >= maxImportRedirects {
			cancel()
			return nil, apperr.Upstream("upstream exceeded maximum redirects", nil)
		}
		next, perr := curURL.Parse(loc)
		if perr != nil || next.User != nil || next.Host == "" {
			cancel()
			return nil, apperr.Upstream("upstream returned an invalid redirect", nil)
		}
		if next.Scheme != "http" && next.Scheme != "https" {
			cancel()
			return nil, apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", "redirect scheme not allowed")
		}
		if hadCreds && strings.EqualFold(curURL.Scheme, "https") && strings.EqualFold(next.Scheme, "http") {
			cancel()
			return nil, apperr.Upstream("refusing credentialed https to http redirect", nil)
		}
		if !netutil.SameOrigin(curURL, next) {
			accept := curHdr.Get("Accept")
			nextHdr := http.Header{}
			nextHdr.Set("User-Agent", importUserAgent)
			if accept != "" {
				nextHdr.Set("Accept", accept)
			}
			curHdr = nextHdr
			hadCreds = false
		}
		curURL = next
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		uerr := importUpstreamStatusErr(resp)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		return nil, uerr
	}
	if r.MaxBytes > 0 && resp.ContentLength > r.MaxBytes {
		resp.Body.Close()
		cancel()
		return nil, apperr.TooLarge(fmt.Sprintf("upstream file exceeds %d bytes", r.MaxBytes))
	}
	return &importFetchResponse{
		Status:   resp.StatusCode,
		Header:   resp.Header.Clone(),
		Body:     wrapImportBody(resp.Body, cancel, f.idleTimeout(), r.MaxBytes),
		FinalURL: netutil.SanitizeURL(curURL.String()),
	}, nil
}

func stripSensitiveImportHeaders(h http.Header) {
	for k := range h {
		ck := http.CanonicalHeaderKey(k)
		switch ck {
		case "User-Agent", "Accept", "Accept-Language", "Accept-Encoding":
			continue
		}
		h.Del(k)
	}
}

func checkImportAllowedPorts(u *url.URL, allowed []uint16) error {
	if len(allowed) == 0 || u == nil {
		return nil
	}
	portStr := netutil.EffectivePort(u)
	for _, p := range allowed {
		if portStr == fmt.Sprintf("%d", p) {
			return nil
		}
	}
	return fmt.Errorf("%w: port %s not allowed", netutil.ErrBlocked, portStr)
}

func buildImportHeaders(ctx context.Context, src map[string]string, accept string) (http.Header, error) {
	h := http.Header{}
	blocked := map[string]bool{
		"Host": true, "Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
		"Proxy-Authorization": true, "Te": true, "Trailers": true, "Transfer-Encoding": true,
		"Upgrade": true, "Content-Length": true,
	}
	var upstreamAuth string
	for k, v := range src {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if blocked[ck] || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		if ck == "X-Upstream-Authorization" {
			if matchesCallerToken(ctx, v) {
				return nil, apperr.BadRequest("refusing to forward BookRoom access token to external upstream")
			}
			upstreamAuth = v
			continue
		}
		if ck == "Authorization" && matchesCallerToken(ctx, v) {
			return nil, apperr.BadRequest("refusing to forward BookRoom access token to external upstream")
		}
		h.Set(ck, v)
	}
	if upstreamAuth != "" && h.Get("Authorization") == "" {
		h.Set("Authorization", upstreamAuth)
	}
	h.Set("User-Agent", importUserAgent)
	if h.Get("Accept") == "" {
		if accept != "" {
			h.Set("Accept", accept)
		} else {
			h.Set("Accept", "*/*")
		}
	}
	return h, nil
}

func mapImportNetErr(err error) *apperr.Error {
	if netutil.IsBlocked(err) {
		return apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", err.Error())
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errImportTimeout) || (errors.As(err, &ne) && ne.Timeout()) {
		return apperr.New(http.StatusGatewayTimeout, "upstream-timeout", "upstream server timed out")
	}
	return apperr.Upstream("failed to reach upstream server", nil)
}

var importDetailURLRe = regexp.MustCompile(`https?://[^\s"'<>]+`)

var upstreamProblemCodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// importUpstreamStatusErr maps a non-2xx upstream response to an apperr, preserving the upstream
// RFC 9457 problem code (e.g. auth_required, no_available_credential) instead of collapsing it.
func importUpstreamStatusErr(resp *http.Response) *apperr.Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var code string
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		code = "auth_required"
	case http.StatusForbidden:
		code = "permission_denied"
	case http.StatusNotFound:
		code = "not-found"
	case http.StatusConflict:
		code = "conflict"
	case http.StatusGone:
		code = "gone"
	case http.StatusUnsupportedMediaType:
		code = "unsupported-format"
	case http.StatusUnprocessableEntity:
		code = "upstream-unprocessable"
	case http.StatusTooManyRequests:
		code = "rate-limited"
	case http.StatusServiceUnavailable:
		code = "service-unavailable"
	}
	detail := extractImportErrorDetail(resp, body)
	if len(body) > 0 {
		var obj map[string]any
		if json.Unmarshal(body, &obj) == nil {
			if s, ok := obj["code"].(string); ok {
				if sc := strings.ToLower(strings.TrimSpace(s)); upstreamProblemCodeRe.MatchString(sc) {
					code = sc
				}
			}
		}
	}
	if code == "" {
		ae := apperr.Upstream(fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode), nil)
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" && !strings.ContainsAny(ra, "\r\n") && len(ra) <= 64 {
			ae.Header = http.Header{"Retry-After": {ra}}
		}
		return ae
	}
	ae := apperr.New(resp.StatusCode, code, detail)
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" && !strings.ContainsAny(ra, "\r\n") && len(ra) <= 64 {
		ae.Header = http.Header{"Retry-After": {ra}}
	}
	return ae
}

func extractImportErrorDetail(resp *http.Response, body []byte) string {
	fallback := fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode)
	var candidate string
	var obj map[string]any
	if len(body) > 0 && json.Unmarshal(body, &obj) == nil {
		for _, k := range []string{"detail", "message", "error", "title"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				candidate = s
				break
			}
		}
	} else if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); strings.EqualFold(mt, "text/plain") {
		candidate = string(body)
	}
	s := strings.TrimSpace(candidate)
	if s == "" || strings.HasPrefix(strings.ToLower(s), "<!doctype html") || strings.HasPrefix(strings.ToLower(s), "<html") {
		return fallback
	}
	s = importDetailURLRe.ReplaceAllStringFunc(s, func(m string) string {
		trimmed := strings.TrimRight(m, ".,);:")
		suffix := m[len(trimmed):]
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return "[redacted-url]" + suffix
		}
		host := netutil.NormalizeHost(u.Hostname())
		isInternal := host == "localhost" || strings.HasSuffix(host, ".localhost") ||
			strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
			strings.HasSuffix(host, ".lan") || !strings.Contains(host, ".")
		if addr, err := netip.ParseAddr(host); err == nil {
			addr = addr.Unmap()
			isInternal = addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified()
		}
		if isInternal {
			return "[redacted-url]" + suffix
		}
		return netutil.SanitizeURL(trimmed) + suffix
	})
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		n := 300
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

type boundedImportBody struct {
	rc          io.ReadCloser
	cancel      context.CancelFunc
	idleTimeout time.Duration
	maxBytes    int64
	readBytes   int64
	timedOut    atomic.Bool
}

func wrapImportBody(rc io.ReadCloser, cancel context.CancelFunc, idle time.Duration, maxBytes int64) io.ReadCloser {
	return &boundedImportBody{rc: rc, cancel: cancel, idleTimeout: idle, maxBytes: maxBytes}
}

func (b *boundedImportBody) Read(p []byte) (int, error) {
	var timer *time.Timer
	if b.idleTimeout > 0 {
		timer = time.AfterFunc(b.idleTimeout, func() {
			b.timedOut.Store(true)
			b.cancel()
		})
	}
	n, err := b.rc.Read(p)
	if timer != nil {
		timer.Stop()
	}
	if b.timedOut.Load() {
		return 0, errImportTimeout
	}
	if n > 0 {
		b.readBytes += int64(n)
		if b.maxBytes > 0 && b.readBytes > b.maxBytes {
			return 0, errImportTooLarge
		}
	}
	return n, err
}

func (b *boundedImportBody) Close() error {
	b.cancel()
	return b.rc.Close()
}
