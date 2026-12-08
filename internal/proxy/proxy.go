// Package proxy forwards the Readest web build's cross-origin calls (OPDS catalogs, KOSync, BookOrbit,
// Grimmory, Hardcover, Notion), mirroring Readest's Next.js proxy routes. Every connection goes through a
// dial-time SSRF guard (code.dny.dev/ssrf), so DNS rebinding cannot reach private networks; operators can
// allow LAN targets (a self-hosted Komga next door) or name trusted hosts.
package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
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
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"code.dny.dev/ssrf"

	"bookroom/internal/apperr"
)

// Blocked is returned for a target the policy forbids.
var Blocked = errors.New("proxy: target not allowed")

// ErrUpstreamTimeout is returned when an upstream read stalls beyond the idle timeout.
var ErrUpstreamTimeout = errors.New("proxy: upstream read timed out")

// ErrTooLarge is returned when an upstream response exceeds the configured byte limit.
var ErrTooLarge = errors.New("proxy: upstream response exceeds size limit")

const (
	defaultIdleTimeout         = 30 * time.Second
	defaultHeaderTimeout       = 30 * time.Second
	defaultImportHeaderTimeout = 120 * time.Second
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// Options configures a Proxy instance.
type Options struct {
	AllowPrivate       bool
	AllowInternalNames bool
	TrustedHosts       []string
}

// Proxy holds the guarded clients.
type Proxy struct {
	guarded            *http.Client // dial guard on, no automatic redirects
	trusted            *http.Client // dial guard blocks loopback/link-local/metadata (unless allowLoopback test mode)
	trustedHosts       map[string]bool
	trustedHostPorts   map[string]bool
	allowPrivate       bool
	allowInternalNames bool
	allowLoopback      bool

	IdleTimeout         time.Duration // per-read idle timeout for streamed bodies (defaults to 30s)
	ImportHeaderTimeout time.Duration // response header timeout per hop for book imports (defaults to 120s)
	HardcoverEndpoint   string        // https://api.hardcover.app/v1/graphql
	NotionBase          string        // https://api.notion.com/v1
}

// ValidateTrustedHost validates a single PROXY_TRUSTED_HOSTS entry, rejecting loopback, link-local,
// multicast, unspecified, CGNAT, and private IP literals as well as localhost names.
func ValidateTrustedHost(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("empty trusted host entry")
	}
	host := raw
	if strings.HasPrefix(raw, "[") {
		if h, port, err := net.SplitHostPort(raw); err == nil {
			if !validTrustedPort(port) {
				return fmt.Errorf("invalid port in trusted host %q", raw)
			}
			host = h
		} else if strings.HasSuffix(raw, "]") {
			host = raw[1 : len(raw)-1]
		} else {
			return fmt.Errorf("invalid bracketed host %q", raw)
		}
	} else if h, port, err := net.SplitHostPort(raw); err == nil {
		if !validTrustedPort(port) {
			return fmt.Errorf("invalid port in trusted host %q", raw)
		}
		host = h
	}
	h := normalizeHost(host)
	if h == "" {
		return fmt.Errorf("empty host in trusted host %q", raw)
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return fmt.Errorf("trusted host %q must not target localhost", raw)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsMulticast() || addr.IsUnspecified() || addr.IsPrivate() || cgnatPrefix.Contains(addr) {
			return fmt.Errorf("trusted host %q must not be a loopback, link-local, or private IP", raw)
		}
	}
	return nil
}

func validTrustedPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func buildSSRFGuard(allowPrivate bool) *ssrf.Guardian {
	opts := []ssrf.Option{ssrf.WithAnyPort()}
	if allowPrivate {
		opts = append(opts,
			ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
				netip.MustParsePrefix("192.168.0.0/16")),
			ssrf.WithAllowedV6Prefixes(netip.MustParsePrefix("fc00::/7")))
	}
	return ssrf.New(opts...)
}

// New builds the proxy. allowPrivate permits RFC 1918 / ULA IP targets (never loopback, link-local, or CGNAT).
func New(allowPrivate bool, trustedHosts []string) *Proxy {
	p, _ := newProxy(Options{AllowPrivate: allowPrivate, TrustedHosts: trustedHosts}, false, false)
	return p
}

// NewChecked builds the proxy from Options and fails if any TrustedHosts entry is unsafe.
func NewChecked(opts Options) (*Proxy, error) {
	return newProxy(opts, false, true)
}

// NewForTest builds a Proxy for httptest harnesses that listen on loopback (127.0.0.1:<ephemeral_port>).
// Production code must use New or NewChecked.
func NewForTest(allowPrivate bool, trustedHosts []string) *Proxy {
	p, _ := newProxy(Options{AllowPrivate: allowPrivate, TrustedHosts: trustedHosts}, true, false)
	return p
}

func newProxy(opts Options, allowLoopback, strict bool) (*Proxy, error) {
	guard := buildSSRFGuard(opts.AllowPrivate)
	trustedGuard := buildSSRFGuard(opts.AllowPrivate)
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	trustedTransport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, Control: trustedGuard.Safe}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: defaultHeaderTimeout,
		MaxIdleConnsPerHost:   4,
	}
	if allowLoopback {
		trustedTransport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}

	p := &Proxy{
		guarded: &http.Client{
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 10 * time.Second, Control: guard.Safe}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				MaxIdleConnsPerHost: 4,
			},
			CheckRedirect: noRedirect,
		},
		trusted:             &http.Client{CheckRedirect: noRedirect, Transport: trustedTransport},
		trustedHosts:        map[string]bool{},
		trustedHostPorts:    map[string]bool{},
		allowPrivate:        opts.AllowPrivate,
		allowInternalNames:  opts.AllowInternalNames,
		allowLoopback:       allowLoopback,
		IdleTimeout:         defaultIdleTimeout,
		ImportHeaderTimeout: defaultImportHeaderTimeout,
		HardcoverEndpoint:   "https://api.hardcover.app/v1/graphql",
		NotionBase:          "https://api.notion.com/v1",
	}
	for _, raw := range opts.TrustedHosts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !allowLoopback {
			if err := ValidateTrustedHost(raw); err != nil {
				if strict {
					return nil, err
				}
				continue
			}
		}
		if host, port, err := net.SplitHostPort(raw); err == nil && port != "" {
			if h := normalizeHost(host); h != "" {
				p.trustedHostPorts[h+":"+port] = true
			}
			continue
		}
		if h := normalizeHost(raw); h != "" {
			p.trustedHosts[h] = true
		}
	}
	return p, nil
}

func normalizeHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

func (p *Proxy) isTrusted(u *url.URL) bool {
	host := normalizeHost(u.Hostname())
	port := effectivePort(u)
	if port == "" {
		return false
	}
	if p.trustedHostPorts[host+":"+port] {
		return true
	}
	if p.trustedHosts[host] {
		if p.allowLoopback {
			return true
		}
		return port == "80" || port == "443"
	}
	return false
}

func (p *Proxy) idleTimeout() time.Duration {
	if p.IdleTimeout > 0 {
		return p.IdleTimeout
	}
	return defaultIdleTimeout
}

func (p *Proxy) importHeaderTimeout() time.Duration {
	if p.ImportHeaderTimeout > 0 {
		return p.ImportHeaderTimeout
	}
	return defaultImportHeaderTimeout
}

// blockedName mirrors Readest's isBlockedHost for names the dial guard cannot judge: localhost, mDNS and
// internal suffixes, and single-label hosts. IP literals are left to the dial guard.
func (p *Proxy) blockedName(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return true
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if p.allowInternalNames {
		return false
	}
	return strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".lan") || !strings.Contains(h, ".")
}

// clientFor validates a target URL and picks the client.
func (p *Proxy) clientFor(u *url.URL) (*http.Client, error) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: only http(s) URLs are supported", Blocked)
	}
	if p.isTrusted(u) {
		return p.trusted, nil
	}
	if p.blockedName(u.Hostname()) {
		return nil, fmt.Errorf("%w: this URL is not allowed", Blocked)
	}
	return p.guarded, nil
}

// sanitizeURL strips query parameters, fragments, and userinfo before logging or returning URLs in errors.
func sanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid-url]"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.ForceQuery = false
	return u.String()
}

// sanitizeErr strips URL query strings and userinfo from any wrapped *url.Error.
func sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: sanitizeURL(ue.URL), Err: ue.Err}
	}
	return err
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUpstreamTimeout) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// do sends one request, translating guard rejections into Blocked.
func (p *Proxy) do(ctx context.Context, method, target string, header http.Header, body []byte) (*http.Response, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL", Blocked)
	}
	c, err := p.clientFor(u)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	req.Header = header.Clone()
	resp, err := c.Do(req)
	if err != nil && (errors.Is(err, ssrf.ErrProhibitedIP) || errors.Is(err, ssrf.ErrProhibitedNetwork) || errors.Is(err, ssrf.ErrProhibitedPort) || errors.Is(err, ssrf.ErrInvalidHostPort)) {
		return nil, fmt.Errorf("%w: requests to private/internal addresses are not allowed", Blocked)
	}
	return resp, sanitizeErr(err)
}

func (p *Proxy) doWithHeaderTimeout(ctx context.Context, cancel context.CancelFunc, method, target string, header http.Header, body []byte, timeout time.Duration) (*http.Response, bool, error) {
	if timeout <= 0 {
		resp, err := p.do(ctx, method, target, header, body)
		return resp, false, err
	}
	var state atomic.Int32 // 0=active, 1=done, 2=timedOut
	timer := time.AfterFunc(timeout, func() {
		if state.CompareAndSwap(0, 2) {
			cancel()
		}
	})
	resp, err := p.do(ctx, method, target, header, body)
	won := state.CompareAndSwap(0, 1)
	timer.Stop()
	if !won {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, true, ErrUpstreamTimeout
	}
	return resp, false, err
}

// Response is an upstream answer to stream back.
type Response struct {
	Status   int
	Header   http.Header
	Body     io.ReadCloser
	FinalURL string
	Stream   bool
}

// Fail builds a proxy-style JSON error.
func Fail(status int, msg string, details ...string) *apperr.Error {
	body := map[string]string{"error": msg}
	if len(details) > 0 {
		body["details"] = details[0]
	}
	return apperr.WithBody(status, body)
}

func failFor(err error) *apperr.Error {
	if errors.Is(err, Blocked) {
		return Fail(http.StatusBadRequest, strings.TrimPrefix(err.Error(), Blocked.Error()+": "))
	}
	if isTimeoutErr(err) {
		return Fail(http.StatusGatewayTimeout, "Request timeout - the upstream server took too long to respond")
	}
	ae := Fail(http.StatusInternalServerError, "Proxy request failed")
	ae.Err = sanitizeErr(err)
	return ae
}

// ── OPDS ──

const (
	opdsUserAgent           = "BookRoom (OPDS proxy; Readest compatible)"
	defaultOPDSHeaderTimout = 20 * time.Second
	maxOPDSXMLBytes         = 32 << 20
)

type callerTokenKey struct{}

// WithCallerToken attaches the caller's BookRoom access token to ctx so proxy callers can reject
// accidental forwarding of BookRoom's own bearer token to external upstreams.
func WithCallerToken(ctx context.Context, token string) context.Context {
	token = strings.TrimSpace(token)
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, callerTokenKey{}, token)
}

// CallerTokenFromContext extracts the caller's BookRoom access token from ctx, if present.
func CallerTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(callerTokenKey{}).(string)
	return v
}

func matchesCallerToken(ctx context.Context, headerVal string) bool {
	caller := CallerTokenFromContext(ctx)
	if caller == "" {
		return false
	}
	v := strings.TrimSpace(headerVal)
	if v == "" {
		return false
	}
	if len(v) > 7 && strings.EqualFold(v[:7], "Bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	return subtle.ConstantTimeCompare([]byte(v), []byte(caller)) == 1
}

// blockedOutboundHeader rejects hop-by-hop headers and client-IP/cookie spoofing headers.
func blockedOutboundHeader(ck string) bool {
	switch ck {
	case "",
		"Host", "Accept-Encoding", "Content-Length", "Transfer-Encoding", "Connection",
		"Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Upgrade",
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
		"Forwarded", "X-Real-Ip", "True-Client-Ip", "Cf-Connecting-Ip", "Cookie":
		return true
	}
	return false
}

// OPDSRequest is the query of /api/opds/proxy.
type OPDSRequest struct {
	URL, Auth, Stream, Headers string
	Head                       bool
	MaxBytes                   int64
}

// OPDS fetches a catalog resource, following up to five redirects and re-checking every hop.
func (p *Proxy) OPDS(ctx context.Context, r OPDSRequest) (*Response, error) {
	if r.URL == "" {
		return nil, Fail(http.StatusBadRequest, "Missing URL parameter. Usage: /api/opds/proxy?url=YOUR_OPDS_URL")
	}
	start, err := url.Parse(r.URL)
	if err != nil || start.Host == "" || start.User != nil {
		return nil, Fail(http.StatusBadRequest, "Invalid URL format")
	}
	if matchesCallerToken(ctx, r.Auth) {
		return nil, Fail(http.StatusBadRequest, "Upstream authorization must not match BookRoom access token")
	}
	header := http.Header{}
	header.Set("User-Agent", opdsUserAgent)
	header.Set("Accept", "application/atom+xml, application/xml, text/xml, application/json, */*")
	custom := map[string]string{}
	if r.Headers != "" {
		if err := json.Unmarshal([]byte(r.Headers), &custom); err != nil {
			return nil, Fail(http.StatusBadRequest, "Invalid headers JSON")
		}
	}
	var upstreamAuth string
	for k, v := range custom {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if blockedOutboundHeader(ck) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		if ck == "X-Upstream-Authorization" {
			if matchesCallerToken(ctx, v) {
				return nil, Fail(http.StatusBadRequest, "Upstream authorization must not match BookRoom access token")
			}
			upstreamAuth = v
			continue
		}
		if ck == "Authorization" && matchesCallerToken(ctx, v) {
			return nil, Fail(http.StatusBadRequest, "Upstream authorization must not match BookRoom access token")
		}
		header.Set(ck, v)
	}
	if upstreamAuth != "" && header.Get("Authorization") == "" {
		header.Set("Authorization", upstreamAuth)
	}
	if r.Auth != "" {
		header.Set("Authorization", r.Auth)
	}
	reqCtx, cancel := context.WithCancel(ctx)
	method := http.MethodGet
	if r.Head {
		method = http.MethodHead
	}
	current := start
	var resp *http.Response
	for hop := 0; ; hop++ {
		var timedOut bool
		resp, timedOut, err = p.doWithHeaderTimeout(reqCtx, cancel, method, current.String(), header, nil, defaultOPDSHeaderTimout)
		if timedOut || err != nil {
			cancel()
			return nil, failFor(err)
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			break
		}
		resp.Body.Close()
		if hop >= 5 {
			cancel()
			return nil, Fail(http.StatusBadRequest, "Too many redirects")
		}
		next, err := current.Parse(loc)
		if err != nil || next.User != nil {
			cancel()
			return nil, Fail(http.StatusBadRequest, "Invalid redirect")
		}
		if next.Scheme+"://"+next.Host != current.Scheme+"://"+current.Host {
			// Credentials and custom headers never follow a cross-origin redirect.
			header = http.Header{}
			header.Set("User-Agent", opdsUserAgent)
			header.Set("Accept", "application/atom+xml, application/xml, text/xml, application/json, */*")
		}
		current = next
	}
	out := &Response{Status: resp.StatusCode, Header: isolate(resp.Header)}
	// A 401 would make the browser show its own login prompt; Readest answers 403 instead.
	if resp.StatusCode == http.StatusUnauthorized {
		out.Status = http.StatusForbidden
	}
	isAttachment := strings.Contains(strings.ToLower(resp.Header.Get("Content-Disposition")), "attachment")
	isFile := r.Stream == "true" || isAttachment
	if resp.StatusCode >= 400 || isFile || r.Auth != "" || len(custom) > 0 {
		out.Header.Set("Cache-Control", "no-store")
	} else {
		out.Header.Set("Cache-Control", "public, max-age=300")
	}
	out.Header.Set("Vary", "Authorization")
	if r.Head {
		resp.Body.Close()
		cancel()
		out.Body = http.NoBody
		return out, nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isXMLFeed := strings.Contains(ct, "xml") && !strings.Contains(ct, "fictionbook")
	if !isAttachment && isXMLFeed && resp.StatusCode < 400 {
		xmlLimit := int64(maxOPDSXMLBytes)
		if r.MaxBytes > 0 && r.MaxBytes < xmlLimit {
			xmlLimit = r.MaxBytes
		}
		if resp.ContentLength > xmlLimit {
			resp.Body.Close()
			cancel()
			return nil, Fail(http.StatusRequestEntityTooLarge, "Upstream XML feed exceeds maximum size")
		}
		// Many catalogs emit bare '&'; escape them so browser XML parsers accept the feed.
		idleBody := &idleReadCloser{rc: resp.Body, cancel: cancel, timeout: p.idleTimeout()}
		data, err := io.ReadAll(io.LimitReader(idleBody, xmlLimit+1))
		resp.Body.Close()
		cancel()
		if err != nil {
			return nil, failFor(err)
		}
		if int64(len(data)) > xmlLimit {
			return nil, Fail(http.StatusRequestEntityTooLarge, "Upstream XML feed exceeds maximum size")
		}
		data = SanitizeXML(data)
		out.Body = io.NopCloser(bytes.NewReader(data))
		out.Header.Set("Content-Length", fmt.Sprint(len(data)))
		return out, nil
	}
	if r.MaxBytes > 0 && resp.ContentLength > r.MaxBytes {
		resp.Body.Close()
		cancel()
		return nil, Fail(http.StatusRequestEntityTooLarge, "Upstream response exceeds maximum size")
	}
	out.Body = wrapUpstreamBody(resp.Body, cancel, p.idleTimeout(), r.MaxBytes)
	out.Stream = r.Stream == "true"
	return out, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

var allowedHeaders = map[string]bool{
	"Content-Type": true, "Content-Length": true, "Content-Disposition": true, "Content-Range": true, "Accept-Ranges": true,
	"Etag": true, "Last-Modified": true, "X-Accel-Buffering": true,
}

var safeMIME = regexp.MustCompile(`^(?:image/(?:png|jpeg|gif|webp|avif|svg\+xml)|audio/[a-z0-9.+-]+|video/[a-z0-9.+-]+|text/(?:plain|xml|markdown|event-stream)|application/(?:[a-z0-9.+-]+\+(?:xml|json)|xml|json|pdf|epub\+zip|zip|octet-stream|x-ndjson|ndjson|vnd\.comicbook\+zip|x-cbz|x-mobipocket-ebook|vnd\.amazon\.(?:ebook|mobi8-ebook)|x-fictionbook\+xml|x-zip-compressed-fb2))$`)

// isolate keeps only safe upstream headers and neutralizes active content, as Readest's proxy does.
func isolate(h http.Header) http.Header {
	out := http.Header{}
	for k, v := range h {
		if allowedHeaders[http.CanonicalHeaderKey(k)] {
			out[http.CanonicalHeaderKey(k)] = v
		}
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(out.Get("Content-Type"), ";")[0]))
	if !safeMIME.MatchString(mime) {
		out.Set("Content-Type", "application/octet-stream")
	}
	out.Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	out.Set("X-Content-Type-Options", "nosniff")
	return out
}

var entityRe = regexp.MustCompile(`^&(?:amp|lt|gt|quot|apos|#[0-9]+|#x[0-9a-fA-F]+);`)

// SanitizeXML escapes '&' that does not start an entity, outside CDATA sections.
func SanitizeXML(b []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(b))
	inCDATA := false
	for i := 0; i < len(b); i++ {
		switch {
		case !inCDATA && bytes.HasPrefix(b[i:], []byte("<![CDATA[")):
			inCDATA = true
		case inCDATA && bytes.HasPrefix(b[i:], []byte("]]>")):
			inCDATA = false
		case !inCDATA && b[i] == '&' && !entityRe.Match(b[i:min(len(b), i+12)]):
			out.WriteString("&amp;")
			continue
		}
		out.WriteByte(b[i])
	}
	return out.Bytes()
}

// ── JSON forwarders (KOSync, BookOrbit, Grimmory) ──

var kosyncEndpoints = []*regexp.Regexp{
	regexp.MustCompile(`^/users/create$`), regexp.MustCompile(`^/users/auth$`),
	regexp.MustCompile(`^/syncs/progress(?:/[a-fA-F0-9]{32})?$`),
}

var bookorbitEndpoints = []*regexp.Regexp{
	regexp.MustCompile(`^/users/auth$`), regexp.MustCompile(`^/plugin/version$`), regexp.MustCompile(`^/plugin/match-check$`),
	regexp.MustCompile(`^/plugin/annotations/exchange(-ack)?$`), regexp.MustCompile(`^/plugin/bookmarks/exchange(-ack)?$`),
	regexp.MustCompile(`^/plugin/page-stats$`), regexp.MustCompile(`^/plugin/book-states$`),
}

type methodPath struct {
	method string
	path   *regexp.Regexp
}

var grimmoryPaths = []methodPath{
	{"POST", regexp.MustCompile(`^/api/v1/auth/login$`)},
	{"GET", regexp.MustCompile(`^/api/v1/version$`)},
	{"GET", regexp.MustCompile(`^/api/v1/books$`)},
	{"GET", regexp.MustCompile(`^/api/v1/books/\d+$`)},
	{"GET", regexp.MustCompile(`^/api/v1/books/\d+/content(\?bookType=[A-Za-z0-9_]+)?$`)},
	{"POST", regexp.MustCompile(`^/api/v1/books/(progress|status)$`)},
	{"GET", regexp.MustCompile(`^/api/v1/(annotations|bookmarks)/book/\d+$`)},
	{"POST", regexp.MustCompile(`^/api/v1/(annotations|bookmarks)$`)},
	{"PUT", regexp.MustCompile(`^/api/v1/(annotations|bookmarks)/\d+$`)},
	{"DELETE", regexp.MustCompile(`^/api/v1/(annotations|bookmarks)/\d+$`)},
	{"GET", regexp.MustCompile(`^/api/v1/reading-sessions/book/\d+\?page=\d+&size=\d+$`)},
	{"POST", regexp.MustCompile(`^/api/v1/reading-sessions$`)},
}

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// baseURL validates a serverUrl: http(s), no credentials, no query or fragment.
func baseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, Fail(http.StatusBadRequest, "Invalid serverUrl")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, Fail(http.StatusBadRequest, "Only http and https URLs are allowed")
	}
	if u.User != nil || strings.ContainsAny(raw, "?#") {
		return nil, Fail(http.StatusBadRequest, "Invalid serverUrl")
	}
	return u, nil
}

func headerFrom(ctx context.Context, m *map[string]string) (http.Header, error) {
	h := http.Header{}
	if m == nil {
		return h, nil
	}
	var upstreamAuth string
	for k, v := range *m {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if blockedOutboundHeader(ck) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		if ck == "X-Upstream-Authorization" {
			if matchesCallerToken(ctx, v) {
				return nil, Fail(http.StatusBadRequest, "Upstream authorization must not match BookRoom access token")
			}
			upstreamAuth = v
			continue
		}
		if ck == "Authorization" && matchesCallerToken(ctx, v) {
			return nil, Fail(http.StatusBadRequest, "Upstream authorization must not match BookRoom access token")
		}
		h.Set(ck, v)
	}
	if upstreamAuth != "" && h.Get("Authorization") == "" {
		h.Set("Authorization", upstreamAuth)
	}
	return h, nil
}

func bodyBytes(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	return raw
}

// Kosync forwards a KOSync call, following same-origin redirects and http→https upgrades.
func (p *Proxy) Kosync(ctx context.Context, serverURL, endpoint, method string, headers *map[string]string, body json.RawMessage) (*Response, error) {
	if serverURL == "" || endpoint == "" {
		return nil, Fail(http.StatusBadRequest, "serverUrl and endpoint are required")
	}
	if !matchAny(kosyncEndpoints, endpoint) {
		return nil, Fail(http.StatusBadRequest, "Invalid endpoint")
	}
	base, err := baseURL(serverURL)
	if err != nil {
		return nil, err
	}
	target := *base
	target.Path = strings.TrimRight(base.Path, "/") + endpoint
	h, err := headerFrom(ctx, headers)
	if err != nil {
		return nil, err
	}
	h.Set("Accept", "application/vnd.koreader.v1+json")
	h.Set("Content-Type", "application/json")
	data := bodyBytes(body)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	current := &target
	for hop := 0; ; hop++ {
		resp, err := p.do(ctx, method, current.String(), h, data)
		if err != nil {
			cancel()
			return nil, failFor(err)
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			return jsonResponse(resp, cancel)
		}
		resp.Body.Close()
		next, err := current.Parse(loc)
		if err != nil {
			cancel()
			return nil, Fail(http.StatusInternalServerError, "Proxy request failed", "invalid redirect")
		}
		upgrade := current.Scheme == "http" && next.Scheme == "https" && current.Hostname() == next.Hostname() && next.Port() == ""
		if hop >= 5 || next.User != nil || (next.Scheme+"://"+next.Host != current.Scheme+"://"+current.Host && !upgrade) {
			cancel()
			return nil, Fail(http.StatusInternalServerError, "Proxy request failed", "Redirect destination is not allowed")
		}
		if resp.StatusCode == http.StatusSeeOther || (resp.StatusCode <= 302 && method == http.MethodPost) {
			method, data = http.MethodGet, nil
		}
		current = next
	}
}

// BookOrbit forwards a BookOrbit KOReader-plugin call; redirects are refused.
func (p *Proxy) BookOrbit(ctx context.Context, serverURL, endpoint, method string, headers *map[string]string, body json.RawMessage) (*Response, error) {
	if serverURL == "" || endpoint == "" {
		return nil, Fail(http.StatusBadRequest, "serverUrl and endpoint are required")
	}
	if !matchAny(bookorbitEndpoints, endpoint) {
		return nil, Fail(http.StatusBadRequest, "Invalid endpoint")
	}
	base, err := baseURL(serverURL)
	if err != nil {
		return nil, err
	}
	target := *base
	target.Path = strings.TrimRight(base.Path, "/") + "/api/v1/koreader" + endpoint
	h, err := headerFrom(ctx, headers)
	if err != nil {
		return nil, err
	}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	resp, err := p.do(ctx, method, target.String(), h, bodyBytes(body))
	if err != nil {
		cancel()
		return nil, failFor(err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		cancel()
		return nil, Fail(http.StatusInternalServerError, "Proxy request failed", fmt.Sprintf("Redirects are not followed (status %d)", resp.StatusCode))
	}
	return jsonResponse(resp, cancel)
}

// Grimmory forwards an allow-listed Grimmory API call with a raw string body.
func (p *Proxy) Grimmory(ctx context.Context, serverURL, path, method string, headers *map[string]string, body *string) (*Response, error) {
	if serverURL == "" || path == "" || method == "" {
		return nil, Fail(http.StatusBadRequest, "serverUrl, path and method are required")
	}
	ok := false
	for _, mp := range grimmoryPaths {
		if mp.method == method && mp.path.MatchString(path) {
			ok = true
		}
	}
	if !ok {
		return nil, Fail(http.StatusBadRequest, "Invalid endpoint")
	}
	base, err := baseURL(serverURL)
	if err != nil {
		return nil, err
	}
	var data []byte
	if body != nil {
		data = []byte(*body)
	}
	h, err := headerFrom(ctx, headers)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	resp, err := p.do(ctx, method, base.Scheme+"://"+base.Host+strings.TrimRight(base.Path, "/")+path, h, data)
	if err != nil {
		cancel()
		return nil, failFor(err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		cancel()
		return nil, Fail(http.StatusInternalServerError, "Proxy request failed", fmt.Sprintf("Redirects are not followed (status %d)", resp.StatusCode))
	}
	out := isolate(resp.Header)
	hOut := http.Header{}
	for _, k := range []string{"Content-Type", "Content-Range", "Content-Security-Policy", "X-Content-Type-Options"} {
		if v := out.Get(k); v != "" {
			hOut.Set(k, v)
		}
	}
	return &Response{Status: resp.StatusCode, Header: hOut, Body: &cancelBody{resp.Body, cancel}}, nil
}

// jsonResponse passes a JSON (or isolated safe) body through with its status.
func jsonResponse(resp *http.Response, cancel context.CancelFunc) (*Response, error) {
	origCT := resp.Header.Get("Content-Type")
	out := isolate(resp.Header)
	if strings.TrimSpace(origCT) == "" {
		out.Set("Content-Type", "application/json")
	}
	out.Del("Set-Cookie")
	out.Del("Www-Authenticate")
	return &Response{Status: resp.StatusCode, Header: out, Body: &cancelBody{resp.Body, cancel}}, nil
}

// ── Hardcover ──

var hardcoverForwarded = []string{"Retry-After", "RateLimit", "RateLimit-Policy"}

// Hardcover forwards a GraphQL request with the user's Hardcover token.
func (p *Proxy) Hardcover(ctx context.Context, token string, body map[string]any) (*Response, error) {
	if token == "" {
		return nil, Fail(http.StatusUnauthorized, "Missing authorization header")
	}
	data, _ := json.Marshal(body)
	h := http.Header{"Content-Type": {"application/json"}, "Authorization": {token}}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.HardcoverEndpoint, bytes.NewReader(data))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header = h
	resp, err := p.trusted.Do(req)
	if err != nil {
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, Fail(http.StatusGatewayTimeout, "Request timeout - the upstream server took too long to respond")
		}
		return nil, Fail(http.StatusBadGateway, "Failed to reach Hardcover API")
	}
	out := http.Header{"Content-Type": {"application/json"}}
	for _, k := range hardcoverForwarded {
		if v := resp.Header.Get(k); v != "" {
			out.Set(k, v)
		}
	}
	return &Response{Status: resp.StatusCode, Header: out, Body: &cancelBody{resp.Body, cancel}}, nil
}

// ── Notion ──

// NotionVersion is the API version header Readest pins (services/constants.ts).
const NotionVersion = "2026-03-11"

var (
	notionID    = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	notionToken = regexp.MustCompile(`^Bearer\s+(?:secret_|ntn_)[a-zA-Z0-9_-]+$`)
)

// notionAllowed is Readest's operation allowlist for the Notion export.
func notionAllowed(method string, path []string) bool {
	id := func(i int) bool { return len(path) > i && notionID.MatchString(path[i]) }
	switch len(path) {
	case 1:
		return method == http.MethodPost && path[0] == "pages"
	case 2:
		switch method {
		case http.MethodGet:
			return (path[0] == "users" && path[1] == "me") ||
				((path[0] == "data_sources" || path[0] == "databases" || path[0] == "pages") && id(1))
		case http.MethodPatch:
			return path[0] == "pages" && id(1)
		case http.MethodDelete:
			return path[0] == "blocks" && id(1)
		}
	case 3:
		switch method {
		case http.MethodGet, http.MethodPatch:
			return path[0] == "blocks" && id(1) && path[2] == "children"
		case http.MethodPost:
			return path[0] == "data_sources" && id(1) && path[2] == "query"
		}
	}
	return false
}

// Notion forwards an allow-listed Notion API call with the user's integration token.
func (p *Proxy) Notion(ctx context.Context, method string, path []string, token string, query url.Values, body map[string]any) (*Response, error) {
	if !notionAllowed(method, path) {
		return nil, Fail(http.StatusNotFound, "Notion operation not found")
	}
	if !notionToken.MatchString(token) {
		return nil, Fail(http.StatusUnauthorized, "Invalid Notion token")
	}
	u := p.NotionBase + "/" + strings.Join(path, "/")
	if method == http.MethodGet && len(path) == 3 && len(query) > 0 {
		q := url.Values{}
		if ps := query.Get("page_size"); ps != "" {
			q.Set("page_size", ps)
		}
		if c := query.Get("start_cursor"); c != "" && len(c) <= 512 {
			q.Set("start_cursor", c)
		}
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
	}
	var rd io.Reader
	if body != nil && method != http.MethodGet && method != http.MethodDelete {
		data, _ := json.Marshal(body)
		if len(data) > 500*1024 {
			return nil, Fail(http.StatusRequestEntityTooLarge, "Request body too large")
		}
		rd = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Notion-Version", NotionVersion)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.trusted.Do(req)
	if err != nil {
		cancel()
		return nil, Fail(http.StatusBadGateway, "Failed to reach Notion API")
	}
	return &Response{Status: resp.StatusCode, Header: http.Header{"Content-Type": {"application/json"}}, Body: &cancelBody{resp.Body, cancel}}, nil
}

// ── Multi-source search & book import ──

const importUserAgent = "BookRoom (book importer; Readest compatible)"

// FetchRequest configures an SSRF-guarded upstream download (for POST /api/v1/books/import).
type FetchRequest struct {
	URL      string
	Headers  map[string]string
	MaxBytes int64
	Accept   string
}

// SearchSourceRequest configures an allow-listed Web CORS forward to an external BookRoom search source.
type SearchSourceRequest struct {
	ServerURL string
	Path      string
	Method    string
	Headers   *map[string]string
	Body      json.RawMessage
	MaxBytes  int64
}

const searchSourceIDSeg = `(?:[A-Za-z0-9._:-]|%[0-9A-Fa-f]{2})+`

var searchSourceGET = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/books$`),
	regexp.MustCompile(`^/api/v1/books/` + searchSourceIDSeg + `$`),
	regexp.MustCompile(`^/api/v1/books/` + searchSourceIDSeg + `/(cover|file|sources)$`),
	regexp.MustCompile(`^/api/v1/works/wk_[0-9a-f]{32}$`),
	regexp.MustCompile(`^/api/v1/sources$`),
	regexp.MustCompile(`^/api/v1/me$`),
	regexp.MustCompile(`^/api/v1/explore/catalog$`),
	regexp.MustCompile(`^/api/v1/explore/sources/` + searchSourceIDSeg + `/kinds$`),
	regexp.MustCompile(`^/api/v1/explore/books$`),
}

var searchSourceDownloadGET = regexp.MustCompile(`^/api/v1/books/` + searchSourceIDSeg + `/(cover|file)$`)

var searchSourcePOST = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/auth/(login|refresh|logout)$`),
	regexp.MustCompile(`^/api/v1/explore/sources/` + searchSourceIDSeg + `/action$`),
}

func validSearchSourcePath(method, raw string) (rawPath, rawQuery string, hasQuery bool, ok bool) {
	if raw == "" {
		return "", "", false, false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f || c == '#' || c == '\\' ||
			c == '"' || c == '<' || c == '>' || c == '`' || c == '{' || c == '}' || c == '|' || c == '^' {
			return "", "", false, false
		}
	}
	rawPath, rawQuery, hasQuery = strings.Cut(raw, "?")
	low := strings.ToLower(rawPath)
	if strings.Contains(low, "..") || strings.Contains(low, "%2f") || strings.Contains(low, "%2e") ||
		strings.Contains(low, "%5c") || strings.Contains(low, "%25") {
		return "", "", false, false
	}
	// Normalize a single trailing slash (e.g. /api/v1/books/ -> /api/v1/books) before segment validation.
	if len(rawPath) > 1 && strings.HasSuffix(rawPath, "/") {
		rawPath = rawPath[:len(rawPath)-1]
	}
	// Reject bare or percent-decoded ".", "..", empty inner segments, path separators, query/fragment delimiters, and control chars.
	segs := strings.Split(rawPath, "/")
	for idx, seg := range segs {
		if idx > 0 && seg == "" {
			return "", "", false, false
		}
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return "", "", false, false
		}
		if seg == "." || seg == ".." || dec == "." || dec == ".." {
			return "", "", false, false
		}
		for i := 0; i < len(dec); i++ {
			c := dec[i]
			if c < 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '#' || c == '?' {
				return "", "", false, false
			}
		}
	}
	switch method {
	case http.MethodPost:
		return rawPath, rawQuery, hasQuery, matchAny(searchSourcePOST, rawPath)
	case http.MethodGet:
		return rawPath, rawQuery, hasQuery, matchAny(searchSourceGET, rawPath)
	default:
		return "", "", false, false
	}
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		normalizeHost(a.Hostname()) == normalizeHost(b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func hasAuthHeaders(h http.Header) bool {
	return h.Get("Authorization") != "" ||
		h.Get("X-Upstream-Authorization") != "" ||
		h.Get("Cookie") != "" ||
		h.Get("X-Api-Key") != ""
}

func copyUpstreamHeaders(ctx context.Context, src map[string]string) (http.Header, error) {
	h := http.Header{}
	var upstreamAuth string
	for k, v := range src {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if blockedOutboundHeader(ck) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		if ck == "X-Upstream-Authorization" {
			if matchesCallerToken(ctx, v) {
				return nil, apperr.BadRequest("X-Upstream-Authorization must not match BookRoom access token")
			}
			upstreamAuth = v
			continue
		}
		if ck == "Authorization" && matchesCallerToken(ctx, v) {
			return nil, apperr.BadRequest("Authorization must not match BookRoom access token")
		}
		h.Set(ck, v)
	}
	if upstreamAuth != "" && h.Get("Authorization") == "" {
		h.Set("Authorization", upstreamAuth)
	}
	return h, nil
}

// FetchBookStream opens an SSRF-guarded GET stream for importing a book or cover from an external URL.
// It follows up to 5 redirects, strips credentials across origins, forbids credentialed https->http
// downgrades, and returns RFC 9457 apperr errors for SSRF (422), timeouts (504), upstream failures (502),
// and oversized responses (413).
func (p *Proxy) FetchBookStream(ctx context.Context, r FetchRequest) (*Response, error) {
	start, err := url.Parse(strings.TrimSpace(r.URL))
	if err != nil || start.Host == "" || start.User != nil {
		return nil, apperr.BadRequest("invalid url")
	}
	if start.Scheme != "http" && start.Scheme != "https" {
		return nil, apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", "only http(s) URLs are supported")
	}
	header, err := copyUpstreamHeaders(ctx, r.Headers)
	if err != nil {
		return nil, err
	}
	header.Set("User-Agent", importUserAgent)
	if header.Get("Accept") == "" {
		if r.Accept != "" {
			header.Set("Accept", r.Accept)
		} else {
			header.Set("Accept", "*/*")
		}
	}
	hadCreds := hasAuthHeaders(header) || len(r.Headers) > 0
	reqCtx, cancel := context.WithCancel(ctx)
	current := start
	var resp *http.Response
	for hop := 0; ; hop++ {
		var timedOut bool
		resp, timedOut, err = p.doWithHeaderTimeout(reqCtx, cancel, http.MethodGet, current.String(), header, nil, p.importHeaderTimeout())
		if timedOut || err != nil {
			cancel()
			return nil, importErrorFor(err)
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			break
		}
		resp.Body.Close()
		if hop >= 5 {
			cancel()
			return nil, apperr.Upstream("upstream exceeded maximum redirects", nil)
		}
		next, err := current.Parse(loc)
		if err != nil || next.Host == "" || next.User != nil {
			cancel()
			return nil, apperr.Upstream("upstream returned an invalid redirect", nil)
		}
		if next.Scheme != "http" && next.Scheme != "https" {
			cancel()
			return nil, apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", "redirect scheme not allowed")
		}
		if strings.EqualFold(current.Scheme, "https") && strings.EqualFold(next.Scheme, "http") && hadCreds {
			cancel()
			return nil, apperr.Upstream("refusing credentialed https to http redirect", nil)
		}
		if !sameOrigin(current, next) {
			accept := header.Get("Accept")
			header = http.Header{}
			header.Set("User-Agent", importUserAgent)
			if accept != "" {
				header.Set("Accept", accept)
			}
			hadCreds = false
		}
		current = next
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		uerr := upstreamStatusError(resp)
		resp.Body.Close()
		cancel()
		return nil, uerr
	}
	if r.MaxBytes > 0 && resp.ContentLength > r.MaxBytes {
		resp.Body.Close()
		cancel()
		return nil, apperr.TooLarge(fmt.Sprintf("upstream file exceeds %d bytes", r.MaxBytes))
	}
	return &Response{
		Status:   resp.StatusCode,
		Header:   resp.Header.Clone(),
		Body:     wrapUpstreamBody(resp.Body, cancel, p.idleTimeout(), r.MaxBytes),
		FinalURL: sanitizeURL(current.String()),
	}, nil
}

func upstreamStatusError(resp *http.Response) *apperr.Error {
	var code string
	switch resp.StatusCode {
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
	default:
		return apperr.Upstream(fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode), nil)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	detail := extractUpstreamDetail(resp, body)
	ae := apperr.New(resp.StatusCode, code, detail)
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" && !strings.ContainsAny(ra, "\r\n") && len(ra) <= 64 {
		ae.Header = http.Header{"Retry-After": {ra}}
	}
	return ae
}

var textURLRe = regexp.MustCompile(`https?://[^\s"'<>]+`)

func extractUpstreamDetail(resp *http.Response, body []byte) string {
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
	candidate = sanitizeDetailText(candidate)
	if candidate == "" {
		return fallback
	}
	return candidate
}

func sanitizeDetailText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "<!doctype html") || strings.HasPrefix(low, "<html") {
		return ""
	}
	s = textURLRe.ReplaceAllStringFunc(s, func(m string) string {
		trimmed := strings.TrimRight(m, ".,);:")
		suffix := m[len(trimmed):]
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return "[redacted-url]" + suffix
		}
		host := normalizeHost(u.Hostname())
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
		return sanitizeURL(trimmed) + suffix
	})
	s = strings.Join(strings.Fields(s), " ")
	const maxDetailLen = 300
	if len(s) > maxDetailLen {
		n := maxDetailLen
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return strings.TrimSpace(s)
}

func importErrorFor(err error) *apperr.Error {
	if errors.Is(err, Blocked) {
		return apperr.New(http.StatusUnprocessableEntity, "ssrf-blocked", strings.TrimPrefix(err.Error(), Blocked.Error()+": "))
	}
	if isTimeoutErr(err) {
		return apperr.New(http.StatusGatewayTimeout, "upstream-timeout", "upstream server timed out")
	}
	return apperr.Upstream("failed to reach upstream server", sanitizeErr(err))
}

// SearchSource forwards an allow-listed BookRoom API call to an external search source for the Web client.
// Unlike OPDS, it preserves upstream 401 and 206 responses, sets X-Proxy-Upstream-Status, and strips
// Set-Cookie and WWW-Authenticate.
func (p *Proxy) SearchSource(ctx context.Context, r SearchSourceRequest) (*Response, error) {
	if r.ServerURL == "" || r.Path == "" || r.Method == "" {
		return nil, Fail(http.StatusBadRequest, "serverUrl, path and method are required")
	}
	rawPath, rawQuery, hasQuery, ok := validSearchSourcePath(r.Method, r.Path)
	if !ok {
		return nil, Fail(http.StatusBadRequest, "Invalid endpoint")
	}
	base, err := baseURL(r.ServerURL)
	if err != nil {
		return nil, err
	}
	target := *base
	rawBase := strings.TrimRight(base.EscapedPath(), "/")
	decPath, _ := url.PathUnescape(rawPath)
	target.Path = strings.TrimRight(base.Path, "/") + decPath
	target.RawPath = rawBase + rawPath
	if hasQuery {
		target.RawQuery = rawQuery
	}

	var hdrMap map[string]string
	if r.Headers != nil {
		hdrMap = *r.Headers
	}
	header, err := copyUpstreamHeaders(ctx, hdrMap)
	if err != nil {
		return nil, Fail(http.StatusBadRequest, err.Error())
	}
	if r.Method == http.MethodPost && header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	if header.Get("Accept") == "" {
		header.Set("Accept", "application/json, */*")
	}
	data := bodyBytes(r.Body)
	hadCreds := hasAuthHeaders(header) || len(hdrMap) > 0 || (r.Method == http.MethodPost && len(data) > 0)
	isFileOrCoverGET := r.Method == http.MethodGet && searchSourceDownloadGET.MatchString(rawPath)

	reqCtx, cancel := context.WithCancel(ctx)
	method := r.Method
	current := &target
	var resp *http.Response
	for hop := 0; ; hop++ {
		var timedOut bool
		resp, timedOut, err = p.doWithHeaderTimeout(reqCtx, cancel, method, current.String(), header, data, defaultHeaderTimeout)
		if timedOut || err != nil {
			cancel()
			if errors.Is(err, Blocked) {
				return nil, Fail(http.StatusBadRequest, strings.TrimPrefix(err.Error(), Blocked.Error()+": "))
			}
			if timedOut || isTimeoutErr(err) {
				return nil, Fail(http.StatusGatewayTimeout, "Request timeout - the upstream server took too long to respond")
			}
			ae := Fail(http.StatusBadGateway, "Failed to reach search source")
			ae.Err = sanitizeErr(err)
			return nil, ae
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			break
		}
		resp.Body.Close()
		if method == http.MethodPost {
			cancel()
			return nil, Fail(http.StatusBadGateway, "Redirects are not allowed for POST requests")
		}
		if hop >= 5 {
			cancel()
			return nil, Fail(http.StatusBadGateway, "Too many redirects")
		}
		next, err := current.Parse(loc)
		if err != nil || next.Host == "" || next.User != nil {
			cancel()
			return nil, Fail(http.StatusBadGateway, "Invalid redirect")
		}
		if next.Scheme != "http" && next.Scheme != "https" {
			cancel()
			return nil, Fail(http.StatusBadRequest, "Only http and https URLs are allowed")
		}
		if strings.EqualFold(current.Scheme, "https") && strings.EqualFold(next.Scheme, "http") && hadCreds {
			cancel()
			return nil, Fail(http.StatusBadGateway, "Refusing https to http downgrade redirect with credentials")
		}
		nextPath := next.EscapedPath()
		if basePrefix := strings.TrimRight(base.EscapedPath(), "/"); basePrefix != "" && sameOrigin(base, next) {
			var trimmed bool
			nextPath, trimmed = strings.CutPrefix(nextPath, basePrefix)
			if !trimmed {
				cancel()
				return nil, Fail(http.StatusBadGateway, "Redirect destination is not allowed")
			}
		}
		if next.RawQuery != "" {
			nextPath += "?" + next.RawQuery
		}
		normNext, _, _, ok := validSearchSourcePath(http.MethodGet, nextPath)
		if !ok || (isFileOrCoverGET && !searchSourceDownloadGET.MatchString(normNext)) {
			cancel()
			return nil, Fail(http.StatusBadGateway, "Redirect destination is not allowed")
		}
		if !sameOrigin(current, next) {
			rng := header.Get("Range")
			accept := header.Get("Accept")
			header = http.Header{}
			if accept != "" {
				header.Set("Accept", accept)
			}
			if rng != "" && (method == http.MethodGet || resp.StatusCode == http.StatusSeeOther || resp.StatusCode <= 302) {
				header.Set("Range", rng)
			}
			hadCreds = false
			data = nil
		}
		if resp.StatusCode == http.StatusSeeOther || (resp.StatusCode <= 302 && method == http.MethodPost) {
			method, data = http.MethodGet, nil
		}
		current = next
	}
	if r.MaxBytes > 0 && resp.ContentLength > r.MaxBytes {
		resp.Body.Close()
		cancel()
		return nil, Fail(http.StatusRequestEntityTooLarge, "Upstream response exceeds maximum size")
	}
	out := isolate(resp.Header)
	out.Del("Www-Authenticate")
	out.Del("Set-Cookie")
	out.Set("X-Proxy-Upstream-Status", strconv.Itoa(resp.StatusCode))
	if resp.StatusCode >= 400 || hadCreds {
		out.Set("Cache-Control", "no-store")
	}
	mediaType, _, _ := mime.ParseMediaType(out.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	isStream := mediaType == "application/x-ndjson" || mediaType == "application/ndjson" || mediaType == "text/event-stream"
	if isStream {
		out.Set("X-Accel-Buffering", "no")
		out.Set("Cache-Control", "no-store, no-transform")
		out.Del("Content-Length")
	}
	return &Response{
		Status: resp.StatusCode,
		Header: out,
		Body:   wrapUpstreamBody(resp.Body, cancel, p.idleTimeout(), r.MaxBytes),
		Stream: isStream,
	}, nil
}

func wrapUpstreamBody(rc io.ReadCloser, cancel context.CancelFunc, idleTimeout time.Duration, maxBytes int64) io.ReadCloser {
	wrapped := io.ReadCloser(&idleReadCloser{
		rc:      rc,
		cancel:  cancel,
		timeout: idleTimeout,
	})
	if maxBytes > 0 {
		wrapped = &limitReadCloser{ReadCloser: wrapped, limit: maxBytes}
	}
	return &cancelBody{ReadCloser: wrapped, cancel: cancel}
}

type idleReadCloser struct {
	rc      io.ReadCloser
	cancel  context.CancelFunc
	timeout time.Duration
}

func (r *idleReadCloser) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.rc.Read(p)
	}
	var state atomic.Int32 // 0=active, 1=done, 2=timedOut
	timer := time.AfterFunc(r.timeout, func() {
		if state.CompareAndSwap(0, 2) {
			r.cancel()
		}
	})
	n, err := r.rc.Read(p)
	won := state.CompareAndSwap(0, 1)
	timer.Stop()
	if !won && err != nil && !errors.Is(err, io.EOF) {
		return n, ErrUpstreamTimeout
	}
	return n, err
}

func (r *idleReadCloser) Close() error {
	return r.rc.Close()
}

type limitReadCloser struct {
	io.ReadCloser
	limit int64
	read  int64
}

func (l *limitReadCloser) Read(p []byte) (int, error) {
	if l.limit <= 0 {
		return l.ReadCloser.Read(p)
	}
	if l.read >= l.limit {
		var probe [1]byte
		n, err := l.ReadCloser.Read(probe[:])
		if n > 0 {
			return 0, ErrTooLarge
		}
		return 0, err
	}
	rem := l.limit - l.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.ReadCloser.Read(p)
	l.read += int64(n)
	return n, err
}
