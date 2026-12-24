// Package netutil provides zero-dependency stdlib SSRF IP/host validation,
// dial-time network control, URL sanitization, origin checks, and safe redirect policies
// shared across BookRoom and bookroom-search.
package netutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrBlocked indicates an SSRF policy blocked a host, URL, IP, or port.
	ErrBlocked = errors.New("netutil: target address not allowed")
	// ErrProhibitedIP indicates a resolved or literal IP falls inside a blocked network range.
	ErrProhibitedIP = fmt.Errorf("%w: prohibited ip", ErrBlocked)
	// ErrProhibitedPort indicates a port outside AllowedPorts was requested.
	ErrProhibitedPort = fmt.Errorf("%w: prohibited port", ErrBlocked)
	// ErrTooManyRedirects indicates a redirect chain exceeded MaxRedirects hops.
	ErrTooManyRedirects = errors.New("netutil: exceeded maximum redirects")
	// ErrCredentialedDowngrade indicates an https->http redirect carrying sensitive headers.
	ErrCredentialedDowngrade = errors.New("netutil: refusing credentialed https to http downgrade")
)

var (
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	cloudMetadataCIDRs = []string{
		"169.254.0.0/16",
		"fe80::/10",
		"100.100.100.200/32",
		"fd00:ec2::254/128",
	}
	cloudMetadataPrefixes = buildPrefixes(cloudMetadataCIDRs)
	specialV4Strings      = []string{
		"0.0.0.0/8",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"240.0.0.0/4",
	}
	specialV6Strings = []string{
		"::/128",
		"::/96",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"100::/64",
		"2001::/32",
		"2001:db8::/32",
		"2002::/16",
		"fec0::/10",
	}
	blockedSpecialPrefixes = buildSpecialPrefixes()
)

func buildPrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func buildSpecialPrefixes() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(specialV4Strings)+len(specialV6Strings))
	out = append(out, buildPrefixes(specialV4Strings)...)
	out = append(out, buildPrefixes(specialV6Strings)...)
	return out
}

func isCloudMetadataIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range cloudMetadataPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func isCloudMetadataHost(h string) bool {
	h = NormalizeHost(h)
	return h == "metadata.google.internal" ||
		strings.HasSuffix(h, ".metadata.google.internal") ||
		h == "metadata.goog" ||
		strings.HasSuffix(h, ".metadata.goog") ||
		h == "metadata.azure.internal"
}

func isSpecialPrefix(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range blockedSpecialPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func isInternalHostname(h string) bool {
	return strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") ||
		!strings.Contains(h, ".")
}

// IsBlocked reports whether err is (or wraps) an SSRF block or redirect downgrade sentinel.
func IsBlocked(err error) bool {
	return errors.Is(err, ErrBlocked) ||
		errors.Is(err, ErrTooManyRedirects) ||
		errors.Is(err, ErrCredentialedDowngrade)
}

// Policy configures SSRF hostname/IP checks and dialer behavior.
type Policy struct {
	AllowPrivate         bool          // permit RFC 1918 (10/8, 172.16/12, 192.168/16) and ULA (fc00::/7)
	AllowCGNAT           bool          // permit RFC 6598 (100.64.0.0/10)
	AllowInternalNames   bool          // permit single-label hosts and .local/.internal/.lan suffixes (never localhost)
	AllowLoopback        bool          // permit 127.0.0.0/8, ::1, and localhost (tests only)
	AllowTrustedInternal bool          // permit explicit operator-whitelisted loopback/private entries in TrustedHosts ONLY
	TrustedHosts         []string      // optional explicit host or host:port exceptions
	StrictTrustedHosts   bool          // return an error on invalid/unsafe TrustedHosts entries when !AllowLoopback
	AllowedPorts         []uint16      // optional allowlist; empty denies well-known non-HTTP sensitivePorts and permits other ports (incl. 80/443/8080/8443)
	AllowAnyPort         bool          // explicit opt-in: permit any non-zero port (disables the default sensitivePorts denylist)
	DialTimeout          time.Duration // defaults to 10s when <= 0
}

// Guard enforces dial-time IP checks and hostname/URL policies.
type Guard struct {
	policy           Policy
	trustedHosts     map[string]bool
	trustedHostPorts map[string]bool
	allowedPorts     map[uint16]bool
}

// NewGuard constructs a Guard from policy, validating TrustedHosts when StrictTrustedHosts is set.
func NewGuard(p Policy) (*Guard, error) {
	if p.DialTimeout <= 0 {
		p.DialTimeout = 10 * time.Second
	}
	g := &Guard{
		policy:           p,
		trustedHosts:     make(map[string]bool),
		trustedHostPorts: make(map[string]bool),
	}
	if len(p.AllowedPorts) > 0 {
		g.allowedPorts = make(map[uint16]bool, len(p.AllowedPorts))
		for _, port := range p.AllowedPorts {
			if port != 0 {
				g.allowedPorts[port] = true
			}
		}
	}
	for _, raw := range p.TrustedHosts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !p.AllowLoopback {
			var verr error
			if p.AllowTrustedInternal {
				verr = validateTrustedInternalHost(raw)
			} else {
				verr = ValidateTrustedHost(raw)
			}
			if verr != nil {
				if p.StrictTrustedHosts {
					return nil, verr
				}
				continue
			}
		}
		if host, port, err := net.SplitHostPort(raw); err == nil && port != "" {
			if h := NormalizeHost(host); h != "" {
				g.trustedHostPorts[h+":"+port] = true
			}
			continue
		}
		if h := NormalizeHost(raw); h != "" {
			g.trustedHosts[h] = true
		}
	}
	return g, nil
}

// MustGuard builds a Guard, panicking only if StrictTrustedHosts fails.
func MustGuard(p Policy) *Guard {
	g, err := NewGuard(p)
	if err != nil {
		panic(err)
	}
	return g
}

func parseTrustedHostEntry(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty trusted host entry")
	}
	host := raw
	if strings.HasPrefix(raw, "[") {
		if h, port, err := net.SplitHostPort(raw); err == nil {
			if !validPortStr(port) {
				return "", fmt.Errorf("invalid port in trusted host %q", raw)
			}
			host = h
		} else if strings.HasSuffix(raw, "]") {
			host = raw[1 : len(raw)-1]
		} else {
			return "", fmt.Errorf("invalid bracketed host %q", raw)
		}
	} else if h, port, err := net.SplitHostPort(raw); err == nil {
		if !validPortStr(port) {
			return "", fmt.Errorf("invalid port in trusted host %q", raw)
		}
		host = h
	}
	h := NormalizeHost(host)
	if h == "" {
		return "", fmt.Errorf("empty host in trusted host %q", raw)
	}
	return h, nil
}

// validateTrustedInternalHost allows operator-whitelisted loopback/private/internal hosts
// under AllowTrustedInternal while still unconditionally rejecting cloud metadata targets,
// link-local, unspecified, and multicast addresses.
func validateTrustedInternalHost(raw string) error {
	h, err := parseTrustedHostEntry(raw)
	if err != nil {
		return err
	}
	if isCloudMetadataHost(h) {
		return fmt.Errorf("trusted host %q must not target cloud metadata", raw)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if isCloudMetadataIP(addr) || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsMulticast() || addr.IsUnspecified() {
			return fmt.Errorf("trusted host %q must not be a cloud metadata, link-local, multicast, or unspecified IP", raw)
		}
	}
	return nil
}

// ValidateTrustedHost verifies a configured trusted-host entry (`host` or `host:port`) is
// well-formed and does not name localhost, cloud metadata, internal suffixes, or loopback,
// link-local, multicast, unspecified, private, CGNAT, or special-use IPs.
func ValidateTrustedHost(raw string) error {
	h, err := parseTrustedHostEntry(raw)
	if err != nil {
		return err
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return fmt.Errorf("trusted host %q must not target localhost", raw)
	}
	if isCloudMetadataHost(h) {
		return fmt.Errorf("trusted host %q must not target cloud metadata", raw)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if isCloudMetadataIP(addr) || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsMulticast() || addr.IsUnspecified() || addr.IsPrivate() || cgnatPrefix.Contains(addr) ||
			isSpecialPrefix(addr) {
			return fmt.Errorf("trusted host %q must not be a loopback, link-local, special-use, or private IP", raw)
		}
		return nil
	}
	if isInternalHostname(h) {
		return fmt.Errorf("trusted host %q must not target an internal hostname", raw)
	}
	return nil
}

func validPortStr(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// NormalizeHost lowercases a hostname, trims whitespace and trailing dot, and strips IPv6 brackets.
func NormalizeHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

// EffectivePort returns the explicit URL port, or "80"/"443" for http/https.
func EffectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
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

// SameOrigin reports whether two URLs share scheme, normalized host, and effective port.
func SameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		NormalizeHost(a.Hostname()) == NormalizeHost(b.Hostname()) &&
		EffectivePort(a) == EffectivePort(b)
}

// ValidHTTPURL verifies u is a non-empty http/https URL without userinfo.
func ValidHTTPURL(u *url.URL) error {
	if u == nil || u.Host == "" {
		return fmt.Errorf("%w: empty host", ErrBlocked)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrBlocked, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: userinfo in URL is forbidden", ErrBlocked)
	}
	if port := u.Port(); port != "" && !validPortStr(port) {
		return fmt.Errorf("%w: invalid port %q", ErrProhibitedPort, port)
	}
	return nil
}

// SanitizeURL strips userinfo, query strings, and fragments before returning/logging a URL.
func SanitizeURL(raw string) string {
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

// IsTrustedURL reports whether u matches a configured TrustedHosts entry
// (plain host entries restrict to ports 80/443 unless AllowLoopback is set).
func (g *Guard) IsTrustedURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := NormalizeHost(u.Hostname())
	port := EffectivePort(u)
	if port == "" {
		return false
	}
	if g.trustedHostPorts[host+":"+port] {
		return true
	}
	if g.trustedHosts[host] {
		if g.policy.AllowLoopback {
			return true
		}
		// Plain-host entries bind to the scheme's default port only:
		// http://host:443 and https://host:80 are not trusted.
		scheme := strings.ToLower(u.Scheme)
		return (scheme == "http" && port == "80") || (scheme == "https" && port == "443")
	}
	return false
}

// IsTrustedAddr reports whether a `host:port` or host address matches TrustedHosts.
func (g *Guard) IsTrustedAddr(addr string) bool {
	return g.IsTrustedAddrForScheme(addr, "")
}

// IsTrustedAddrForScheme is IsTrustedAddr with scheme-consistent port binding for
// plain-host entries: http only exempts port 80, https only exempts port 443.
// An empty scheme keeps the historic port 80/443 acceptance (callers that cannot
// know the scheme); explicit http/https callers get strict binding so
// https://trusted:80 or http://trusted:443 cannot bypass dial-time IP checks.
func (g *Guard) IsTrustedAddrForScheme(addr, scheme string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme == "" && g.trustedHosts[NormalizeHost(addr)]
	}
	h := NormalizeHost(host)
	if g.trustedHostPorts[h+":"+port] {
		return true
	}
	if g.trustedHosts[h] {
		if g.policy.AllowLoopback {
			return true
		}
		switch strings.ToLower(scheme) {
		case "http":
			return port == "80"
		case "https":
			return port == "443"
		case "":
			return port == "80" || port == "443"
		default:
			return false
		}
	}
	return false
}

// IsBlockedHostname rejects empty hosts, localhost (unless AllowLoopback), and single-label or
// internal-suffix hostnames when AllowInternalNames is false. IP literals return false so they are
// evaluated cleanly against CheckIP / DialControl.
func (g *Guard) IsBlockedHostname(host string) bool {
	h := NormalizeHost(host)
	if h == "" {
		return true
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return false
	}
	if isCloudMetadataHost(h) {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return !g.policy.AllowLoopback
	}
	if g.policy.AllowInternalNames {
		return false
	}
	return isInternalHostname(h)
}

// sensitivePorts are well-known non-HTTP services denied by default.
var sensitivePorts = map[uint16]bool{
	22: true, 23: true, 25: true, 53: true, 110: true, 143: true,
	465: true, 587: true, 993: true, 995: true, 2375: true, 3306: true,
	5432: true, 6379: true, 9200: true, 11211: true, 27017: true,
}

// CheckPort validates port against AllowedPorts. With no explicit allowlist,
// sensitive non-HTTP ports are denied and other ports (incl. 8080/8443) are
// allowed; callers that need stricter policy set AllowedPorts. AllowLoopback
// is reserved for test helpers and stays exempt, while AllowPrivate never exempts
// sensitive non-HTTP ports.
// Trusted host:port entries are exempted by callers via IsTrustedURL/IsTrustedAddr
// before dialing (DialControl only sees the resolved IP:port).
func (g *Guard) CheckPort(port uint16) error {
	if port == 0 {
		return fmt.Errorf("%w: port 0", ErrProhibitedPort)
	}
	if len(g.allowedPorts) > 0 {
		if !g.allowedPorts[port] {
			return fmt.Errorf("%w: port %d", ErrProhibitedPort, port)
		}
		return nil
	}
	if g.policy.AllowAnyPort || g.policy.AllowLoopback {
		return nil
	}
	// Default policy (audit2 B2-06): non-standard HTTP ports (8080/8443/...)
	// are legitimate for book sources and downloads, so only well-known
	// non-HTTP service ports are denied as a port-scan/SSRF oracle guard.
	// Callers needing stricter policy set AllowedPorts explicitly.
	if sensitivePorts[port] {
		return fmt.Errorf("%w: port %d", ErrProhibitedPort, port)
	}
	return nil
}

// CheckIP evaluates addr against SSRF policy ranges without external dependencies.
func (g *Guard) CheckIP(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid ip", ErrProhibitedIP)
	}
	addr = addr.Unmap()
	if isCloudMetadataIP(addr) {
		return fmt.Errorf("%w: cloud metadata %s", ErrProhibitedIP, addr)
	}
	if addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return fmt.Errorf("%w: %s", ErrProhibitedIP, addr)
	}
	if addr.IsLoopback() {
		if g.policy.AllowLoopback {
			return nil
		}
		return fmt.Errorf("%w: loopback %s", ErrProhibitedIP, addr)
	}
	if cgnatPrefix.Contains(addr) {
		if g.policy.AllowCGNAT {
			return nil
		}
		return fmt.Errorf("%w: cgnat %s", ErrProhibitedIP, addr)
	}
	if addr.IsPrivate() {
		if g.policy.AllowPrivate {
			return nil
		}
		return fmt.Errorf("%w: private %s", ErrProhibitedIP, addr)
	}
	for _, p := range blockedSpecialPrefixes {
		if p.Contains(addr) {
			return fmt.Errorf("%w: special-use %s", ErrProhibitedIP, addr)
		}
	}
	return nil
}

// DialControl implements net.Dialer.Control for dial-time SSRF protection after DNS resolution.
func (g *Guard) DialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid endpoint %q", ErrProhibitedIP, address)
	}
	if err := g.CheckPort(ap.Port()); err != nil {
		return err
	}
	return g.CheckIP(ap.Addr())
}

// ValidateURL verifies scheme, userinfo, trusted-host exemptions, hostname policy, and literal IPs on u.
func (g *Guard) ValidateURL(u *url.URL) error {
	if err := ValidHTTPURL(u); err != nil {
		return err
	}
	host := NormalizeHost(u.Hostname())
	if isCloudMetadataHost(host) {
		return fmt.Errorf("%w: cloud metadata hostname %q is blocked", ErrBlocked, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil && isCloudMetadataIP(addr) {
		return fmt.Errorf("%w: cloud metadata %s", ErrProhibitedIP, addr.Unmap())
	}
	if g.IsTrustedURL(u) {
		return nil
	}
	if portStr := EffectivePort(u); portStr != "" {
		if portNum, err := strconv.Atoi(portStr); err == nil {
			if err := g.CheckPort(uint16(portNum)); err != nil {
				return err
			}
		}
	}
	if g.IsBlockedHostname(host) {
		return fmt.Errorf("%w: hostname %q is blocked", ErrBlocked, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return g.CheckIP(addr)
	}
	return nil
}

// LookupAndCheckHost resolves host (via custom lookup or net.DefaultResolver) and validates every returned IP.
func (g *Guard) LookupAndCheckHost(ctx context.Context, host string, lookup func(context.Context, string) ([]netip.Addr, error)) ([]netip.Addr, error) {
	h := NormalizeHost(host)
	if h == "" {
		return nil, fmt.Errorf("%w: empty host", ErrBlocked)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		if err := g.CheckIP(addr); err != nil {
			return nil, err
		}
		return []netip.Addr{addr}, nil
	}
	if g.IsBlockedHostname(h) {
		return nil, fmt.Errorf("%w: hostname %q is blocked", ErrBlocked, h)
	}
	if lookup == nil {
		lookup = func(c context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(c, "ip", name)
		}
	}
	ips, err := lookup(ctx, h)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: no resolved addresses for %q", ErrBlocked, h)
	}
	for _, ip := range ips {
		if err := g.CheckIP(ip); err != nil {
			return nil, err
		}
	}
	return ips, nil
}

// Dialer returns a *net.Dialer wired with DialControl and policy DialTimeout.
func (g *Guard) Dialer() *net.Dialer {
	return &net.Dialer{
		Timeout: g.policy.DialTimeout,
		Control: g.DialControl,
	}
}

// DialContext enforces strict SSRF checks on every connection except hosts explicitly
// whitelisted in TrustedHosts when AllowTrustedInternal is enabled.
func (g *Guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return g.dialContextForScheme(ctx, network, addr, "")
}

func trustedInternalDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid endpoint %q", ErrProhibitedIP, address)
	}
	addr := ap.Addr().Unmap()
	if isCloudMetadataIP(addr) || addr.IsUnspecified() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return fmt.Errorf("%w: %s", ErrProhibitedIP, addr)
	}
	return nil
}

// dialContextForScheme performs the trusted-host exemption for the given scheme
// ("" = scheme-agnostic). Plain-host entries only exempt their scheme's default
// port; host:port entries exempt exactly that port.
func (g *Guard) dialContextForScheme(ctx context.Context, network, addr, scheme string) (net.Conn, error) {
	if _, _, err := net.SplitHostPort(addr); err == nil && g.policy.AllowTrustedInternal && g.IsTrustedAddrForScheme(addr, scheme) {
		d := &net.Dialer{Timeout: g.policy.DialTimeout, Control: trustedInternalDialControl}
		return d.DialContext(ctx, network, addr)
	}
	return g.Dialer().DialContext(ctx, network, addr)
}

// NewHTTPClient returns an *http.Client using this Guard for both dial-time SSRF control
// and safe redirect validation. Plain-HTTP connections dial via DialContext (http
// binding) and HTTPS via DialTLSContext (https binding), so a plain trusted host cannot
// be reached on the other scheme's port.
func (g *Guard) NewHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return g.dialContextForScheme(ctx, network, addr, "http")
		},
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
	}
	// DialTLSContext (no custom TLS config) dials through the guarded dialer and then
	// performs the default TLS handshake; it lets us apply the https binding.
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := g.dialContextForScheme(ctx, network, addr, "https")
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(conn, &tls.Config{ServerName: serverNameFromAddr(addr)})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: RedirectPolicy{
			MaxRedirects:               10,
			BlockCredentialedDowngrade: true,
			ValidateURL:                g.ValidateURL,
		}.CheckFunc(),
	}
}

func serverNameFromAddr(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// TrustedDialer returns a *net.Dialer for already-validated TrustedHosts URLs
// (caller must have checked IsTrustedURL; DialControl cannot see the hostname).
// Without AllowTrustedInternal it falls back to full dial-time SSRF control.
func (g *Guard) TrustedDialer() *net.Dialer {
	d := &net.Dialer{Timeout: g.policy.DialTimeout}
	if !g.policy.AllowLoopback && !g.policy.AllowTrustedInternal {
		d.Control = g.DialControl
	} else if !g.policy.AllowLoopback {
		d.Control = trustedInternalDialControl
	}
	return d
}

// StripHeaders removes standard sensitive headers plus any extra caller-specified headers from h.
func StripHeaders(h http.Header, extra ...string) {
	if h == nil {
		return
	}
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("Cookie")
	h.Del("Referer")
	for _, k := range extra {
		if k != "" {
			h.Del(k)
		}
	}
}

// HasSensitiveHeaders reports whether h carries any non-empty sensitive or custom header.
func HasSensitiveHeaders(h http.Header, extra ...string) bool {
	check := func(key string) bool {
		for _, v := range h.Values(key) {
			if v != "" {
				return true
			}
		}
		return false
	}
	for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		if check(k) {
			return true
		}
	}
	for _, k := range extra {
		if k != "" && check(k) {
			return true
		}
	}
	return false
}

// RedirectPolicy configures safe http.Client redirect handling.
type RedirectPolicy struct {
	MaxRedirects               int
	DisableRedirects           bool
	BlockCredentialedDowngrade bool
	BlockCrossOriginBody       bool
	StripHeadersOnCrossOrigin  []string
	ValidateURL                func(*url.URL) error
}

// CheckFunc builds an http.Client.CheckRedirect enforcing the policy.
func (p RedirectPolicy) CheckFunc() func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if p.DisableRedirects {
			return http.ErrUseLastResponse
		}
		if p.MaxRedirects > 0 && len(via) > p.MaxRedirects {
			return ErrTooManyRedirects
		}
		if err := ValidHTTPURL(req.URL); err != nil {
			return err
		}
		if p.ValidateURL != nil {
			if err := p.ValidateURL(req.URL); err != nil {
				return err
			}
		}
		if len(via) == 0 {
			return nil
		}
		prev := via[len(via)-1]
		first := via[0]
		if p.BlockCredentialedDowngrade &&
			strings.EqualFold(prev.URL.Scheme, "https") &&
			strings.EqualFold(req.URL.Scheme, "http") {
			if HasSensitiveHeaders(prev.Header, p.StripHeadersOnCrossOrigin...) ||
				HasSensitiveHeaders(req.Header, p.StripHeadersOnCrossOrigin...) {
				return ErrCredentialedDowngrade
			}
		}
		if !SameOrigin(first.URL, req.URL) || !SameOrigin(prev.URL, req.URL) {
			if p.BlockCrossOriginBody && hasRedirectBody(req) {
				return fmt.Errorf("%w: refusing cross-origin redirect with request body", ErrBlocked)
			}
			StripHeaders(req.Header, p.StripHeadersOnCrossOrigin...)
		}
		return nil
	}
}

func hasRedirectBody(req *http.Request) bool {
	if req.ContentLength > 0 {
		return true
	}
	if req.Body != nil && req.Body != http.NoBody {
		return true
	}
	return req.GetBody != nil && req.Body != http.NoBody
}
