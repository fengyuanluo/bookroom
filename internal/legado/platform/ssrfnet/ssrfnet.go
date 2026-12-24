// Package ssrfnet provides dial-time SSRF protection, next-hop redirect enforcement,
// cross-origin credential stripping, and sanitized URL/error formatting.
package ssrfnet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"bookroom/internal/netutil"
	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"

	"bookroom/internal/legado/platform/redact"
)

var (
	ErrBlocked               = errors.New("ssrfnet: target address not allowed")
	ErrTooManyRedirects      = errors.New("ssrfnet: exceeded maximum redirects")
	ErrCredentialedDowngrade = errors.New("ssrfnet: refusing credentialed https to http downgrade")
)

const defaultMaxRedirects = 5

// Options configures SSRF validation and HTTP transport timeouts.
type Options struct {
	AllowPrivate          bool
	AllowLoopback         bool // tests only; MUST remain false in production
	TrustedHosts          []string
	MaxRedirects          int
	DisableRedirects      bool
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	BoundOrigin           string   // when set, trusted-host exception applies only on this origin (per-source binding, F-44)
	AllowedPorts          []uint16 // explicit port allowlist; empty defaults to {80,443} in netutil
	AllowAnyPort          bool     // explicit opt-in to any port
	ProxyURL              string
	GuardProxyHop         bool // enforce dial-time netutil.Guard on proxy hop itself (for untrusted source proxies, S6-05)
	TLSClientConfig       *tls.Config
	ConfigureTransport    func(*http.Transport)
	LookupIP              func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Guard validates target URLs and produces SSRF-hardened *http.Client instances.
type Guard struct {
	opts     Options
	netGuard *netutil.Guard
}

// NewGuard constructs a Guard with dial-time IP protection and trusted-host exceptions.
func NewGuard(opts Options) *Guard {
	if opts.MaxRedirects < 0 {
		opts.DisableRedirects = true
		opts.MaxRedirects = 0
	} else if opts.MaxRedirects == 0 && !opts.DisableRedirects {
		opts.MaxRedirects = defaultMaxRedirects
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 10 * time.Second
	}
	if opts.ResponseHeaderTimeout <= 0 {
		opts.ResponseHeaderTimeout = 30 * time.Second
	}

	// Trusted-host判定与 netutil 共用同一实现（scheme+host+port）：plain host
	// 仅默认端口，host:port 精确匹配；禁止在此维护第二套更宽松的判定。
	return &Guard{
		opts: opts,
		netGuard: netutil.MustGuard(netutil.Policy{
			AllowPrivate:         opts.AllowPrivate,
			AllowCGNAT:           opts.AllowPrivate,
			AllowInternalNames:   opts.AllowPrivate,
			AllowLoopback:        opts.AllowLoopback,
			AllowTrustedInternal: len(opts.TrustedHosts) > 0,
			TrustedHosts:         opts.TrustedHosts,
			AllowedPorts:         opts.AllowedPorts,
			AllowAnyPort:         opts.AllowAnyPort,
			DialTimeout:          opts.DialTimeout,
		}),
	}
}

// ValidateURL validates an http(s) URL before issuing a request.
func (g *Guard) ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid url", ErrBlocked)
	}
	if err := g.ValidateParsedURL(u); err != nil {
		return nil, err
	}
	return u, nil
}

// ValidateParsedURL checks scheme, userinfo, and hostname/literal-IP rules on u.
func (g *Guard) ValidateParsedURL(u *url.URL) error {
	if err := netutil.ValidHTTPURL(u); err != nil {
		return wrapBlocked(err)
	}
	if g.isTrusted(u) {
		return nil
	}
	if g.opts.BoundOrigin != "" && len(g.opts.TrustedHosts) > 0 && g.netGuard.IsTrustedURL(u) {
		// Trusted host, but not this source's获信 origin: source A must not
		// reach trusted host B (F-44). Block rather than fall through to the
		// netGuard trusted exception.
		return wrapBlocked(netutil.ErrBlocked)
	}
	return wrapBlocked(g.netGuard.ValidateURL(u))
}

// NewTransport builds an *http.Transport with dial-time SSRF protection (or configured proxy).
func (g *Guard) NewTransport() (*http.Transport, error) {
	tr := &http.Transport{
		// Explicitly disable implicit ProxyFromEnvironment lookups (P1-11).
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   g.opts.DialTimeout,
		ResponseHeaderTimeout: g.opts.ResponseHeaderTimeout,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
	}
	if g.opts.TLSClientConfig != nil {
		tr.TLSClientConfig = g.opts.TLSClientConfig.Clone()
	}
	applyHook := func() (*http.Transport, error) {
		if g.opts.ConfigureTransport != nil {
			g.opts.ConfigureTransport(tr)
		}
		return tr, nil
	}

	if proxyRaw := strings.TrimSpace(g.opts.ProxyURL); proxyRaw != "" {
		pu, err := url.Parse(proxyRaw)
		if err != nil || pu.Host == "" {
			return nil, fmt.Errorf("ssrfnet: invalid proxy url: %w", err)
		}
		switch strings.ToLower(pu.Scheme) {
		case "http", "https":
			// Validate target URL and DNS resolution before routing through HTTP/HTTPS proxies
			// without blocking operator-configured local/Docker proxy endpoints themselves.
			// DNS pinning for the proxy hop itself is enforced by WrapRoundTripper; this
			// callback remains as defense-in-depth for the actual request URL.
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if err := g.validateProxyTargetURL(req.Context(), req.URL); err != nil {
					return nil, err
				}
				return pu, nil
			}
			if g.opts.GuardProxyHop {
				safeDialer := g.netGuard.Dialer()
				tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, dialErr := safeDialer.DialContext(ctx, network, addr)
					if dialErr != nil {
						return nil, wrapBlocked(dialErr)
					}
					return conn, nil
				}
			}
			return applyHook()
		case "socks5", "socks5h":
			var baseDialer proxy.Dialer = &net.Dialer{Timeout: g.opts.DialTimeout}
			if g.opts.GuardProxyHop {
				baseDialer = g.netGuard.Dialer()
			}
			dialer, err := proxy.FromURL(pu, baseDialer)
			if err != nil {
				return nil, fmt.Errorf("ssrfnet: socks5 proxy: %w", err)
			}
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				pinnedAddr, err := g.validateProxyTargetAddr(ctx, addr)
				if err != nil {
					return nil, err
				}
				if cd, ok := dialer.(proxy.ContextDialer); ok {
					return cd.DialContext(ctx, network, pinnedAddr)
				}
				return dialer.Dial(network, pinnedAddr)
			}
			return applyHook()
		default:
			return nil, fmt.Errorf("ssrfnet: unsupported proxy scheme %q", pu.Scheme)
		}
	}

	plainDialer := &net.Dialer{Timeout: g.opts.DialTimeout}
	safeDialer := g.netGuard.Dialer()
	dial := func(scheme string) func(ctx context.Context, network, addr string) (net.Conn, error) {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			if g.isTrustedAddrForScheme(addr, scheme) {
				return plainDialer.DialContext(ctx, network, addr)
			}
			conn, err := safeDialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, wrapBlocked(err)
			}
			return conn, nil
		}
	}
	// Scheme-consistent trusted binding: plain HTTP dials via DialContext (http binding,
	// port 80 for plain-host entries), HTTPS dials via DialTLSContext (https binding,
	// port 443), so https://trusted:80 cannot bypass dial-time IP checks.
	tr.DialContext = dial("http")
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial("https")(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		tlsCfg := &tls.Config{
			ServerName: trustedServerName(addr),
			NextProtos: []string{"h2", "http/1.1"},
		}
		if g.opts.TLSClientConfig != nil {
			tlsCfg = g.opts.TLSClientConfig.Clone()
			if tlsCfg.ServerName == "" {
				tlsCfg.ServerName = trustedServerName(addr)
			}
			if len(tlsCfg.NextProtos) == 0 {
				tlsCfg.NextProtos = []string{"h2", "http/1.1"}
			}
		}
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	_ = http2.ConfigureTransport(tr)
	return applyHook()
}

func trustedServerName(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// NewClient builds an *http.Client enforcing dial-time SSRF protection and safe CheckRedirect.
func (g *Guard) NewClient(timeout time.Duration) (*http.Client, error) {
	tr, err := g.NewTransport()
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     g.WrapRoundTripper(tr),
		Timeout:       timeout,
		CheckRedirect: g.CheckRedirect,
	}, nil
}

// WrapRoundTripper returns tr when no HTTP(S) proxy is configured, otherwise a
// round tripper that pins plain-HTTP targets to the validated resolved IP so the
// proxy cannot re-resolve DNS (eliminating DNS-rebinding TOCTOU). HTTPS targets
// traversed through an HTTP proxy cannot be IP-pinned without breaking TLS SNI
// verification, so non-trusted hostnames are rejected with ErrBlocked (explicit
// constraint: use direct/socks5, a trusted host, or a literal IP).
func (g *Guard) WrapRoundTripper(tr *http.Transport) http.RoundTripper {
	if g == nil || tr == nil {
		return tr
	}
	pu, err := url.Parse(strings.TrimSpace(g.opts.ProxyURL))
	if err != nil || pu == nil {
		return tr
	}
	switch strings.ToLower(pu.Scheme) {
	case "http", "https":
		return &pinnedProxyTransport{guard: g, base: tr}
	default:
		return tr
	}
}

type pinnedProxyTransport struct {
	guard *Guard
	base  *http.Transport
}

func (t *pinnedProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return t.base.RoundTrip(req)
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return t.base.RoundTrip(req)
	}
	if t.guard.isTrusted(req.URL) || net.ParseIP(req.URL.Hostname()) != nil {
		return t.base.RoundTrip(req)
	}
	if err := t.guard.ValidateParsedURL(req.URL); err != nil {
		return nil, err
	}
	if scheme == "https" {
		return nil, fmt.Errorf("%w: http proxy cannot pin DNS for https hostname %q; use direct/socks5 or a trusted host",
			ErrBlocked, req.URL.Hostname())
	}
	ips, err := t.guard.lookupAndValidateHost(req.Context(), req.URL.Hostname())
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: no resolved address for %q", ErrBlocked, req.URL.Hostname())
	}
	clone := req.Clone(req.Context())
	u := *req.URL
	port := u.Port()
	if port == "" {
		port = "80"
	}
	u.Host = net.JoinHostPort(ips[0].String(), port)
	if req.Host != "" {
		clone.Host = req.Host
	} else {
		clone.Host = req.URL.Host
	}
	clone.URL = &u
	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	if resp != nil {
		resp.Request = req
	}
	return resp, nil
}

func (t *pinnedProxyTransport) CloseIdleConnections() {
	if t.base != nil {
		t.base.CloseIdleConnections()
	}
}

// CheckRedirect validates the upcoming hop (`req.URL`), blocks credentialed https->http downgrades,
// and strips credentials and custom headers across origins.
func (g *Guard) CheckRedirect(req *http.Request, via []*http.Request) error {
	if g.opts.DisableRedirects {
		return http.ErrUseLastResponse
	}
	if len(via) > g.opts.MaxRedirects {
		return ErrTooManyRedirects
	}
	if err := g.ValidateParsedURL(req.URL); err != nil {
		return err
	}
	if len(via) == 0 {
		return nil
	}

	prev := via[len(via)-1]
	first := via[0]

	if strings.EqualFold(prev.URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
		if hasSensitiveHeaders(prev.Header) || hasSensitiveHeaders(req.Header) {
			return ErrCredentialedDowngrade
		}
	}

	if !SameOrigin(prev.URL, req.URL) || !SameOrigin(first.URL, req.URL) {
		hasBody := (req.Body != nil && req.Body != http.NoBody) ||
			(req.GetBody != nil && req.Body != http.NoBody) ||
			req.ContentLength > 0
		if hasBody {
			return fmt.Errorf("%w: refusing cross-origin redirect with request body", ErrBlocked)
		}
		stripCrossOriginHeaders(req.Header, req.Method)
	}
	return nil
}

func (g *Guard) validateProxyTargetURL(ctx context.Context, u *url.URL) error {
	if err := g.ValidateParsedURL(u); err != nil {
		return err
	}
	if g.isTrusted(u) {
		return nil
	}
	_, err := g.lookupAndValidateHost(ctx, u.Hostname())
	return err
}

func (g *Guard) validateProxyTargetAddr(ctx context.Context, addr string) (string, error) {
	if g.isTrustedAddr(addr) {
		return addr, nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%w: invalid target address", ErrBlocked)
	}
	ips, err := g.lookupAndValidateHost(ctx, host)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ips[0].String(), port), nil
}

// ValidateHost resolves host and checks every returned IP against the SSRF policy.
func (g *Guard) ValidateHost(ctx context.Context, host string) error {
	_, err := g.lookupAndValidateHost(ctx, host)
	return err
}

func (g *Guard) lookupAndValidateHost(ctx context.Context, host string) ([]netip.Addr, error) {
	ips, err := g.netGuard.LookupAndCheckHost(ctx, host, g.opts.LookupIP)
	if err != nil {
		return nil, wrapBlocked(err)
	}
	return ips, nil
}

// SameOrigin reports whether two URLs share scheme, normalized host, and effective port.
func SameOrigin(a, b *url.URL) bool {
	return netutil.SameOrigin(a, b)
}

func (g *Guard) isTrusted(u *url.URL) bool {
	if len(g.opts.TrustedHosts) == 0 || !g.netGuard.IsTrustedURL(u) {
		return false
	}
	if g.opts.BoundOrigin == "" {
		return true
	}
	origin, err := url.Parse(g.opts.BoundOrigin)
	return err == nil && netutil.SameOrigin(origin, u)
}

// isTrustedAddr reports trusted-host match without a scheme (socks proxy hop).
func (g *Guard) isTrustedAddr(addr string) bool { return g.isTrustedAddrForScheme(addr, "") }

// isTrustedAddrForScheme mirrors isTrusted with scheme-consistent port binding.
func (g *Guard) isTrustedAddrForScheme(addr, scheme string) bool {
	if len(g.opts.TrustedHosts) == 0 || !g.netGuard.IsTrustedAddrForScheme(addr, scheme) {
		return false
	}
	if g.opts.BoundOrigin == "" {
		return true
	}
	origin, err := url.Parse(g.opts.BoundOrigin)
	if err != nil || origin.Host == "" {
		return false
	}
	if scheme != "" && !strings.EqualFold(origin.Scheme, scheme) {
		return false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return netutil.NormalizeHost(host) == netutil.NormalizeHost(origin.Hostname()) &&
		port == netutil.EffectivePort(origin)
}

func wrapBlocked(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrBlocked) {
		return err
	}
	if netutil.IsBlocked(err) {
		return fmt.Errorf("%w: %w", ErrBlocked, err)
	}
	return err
}

func hasSensitiveHeaders(h http.Header) bool {
	for k, vals := range h {
		hasVal := false
		for _, v := range vals {
			if v != "" {
				hasVal = true
				break
			}
		}
		if !hasVal {
			continue
		}
		ck := http.CanonicalHeaderKey(k)
		switch ck {
		case "Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie":
			return true
		}
		if strings.HasPrefix(ck, "X-") {
			return true
		}
		lower := strings.ToLower(k)
		for _, sub := range []string{"token", "secret", "key", "session", "auth", "cookie", "pass", "credential"} {
			if strings.Contains(lower, sub) {
				return true
			}
		}
	}
	return false
}

func stripCrossOriginHeaders(h http.Header, method string) {
	for k := range h {
		ck := http.CanonicalHeaderKey(k)
		switch ck {
		case "User-Agent", "Accept", "Accept-Language", "Accept-Encoding":
			continue
		case "Range":
			if method == http.MethodGet || method == http.MethodHead {
				continue
			}
		}
		h.Del(k)
	}
}

// SanitizeURL strips userinfo, query parameters, and fragments from a URL string.
func SanitizeURL(raw string) string {
	return redact.URL(raw)
}

// SanitizeError removes query strings and userinfo from any wrapped *url.Error.
func SanitizeError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: redact.URL(ue.URL), Err: ue.Err}
	}
	return err
}
