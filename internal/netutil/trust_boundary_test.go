package netutil_test

import (
	"context"
	"net"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/netutil"
)

// F-44: plain trusted host binds to scheme default port only.
func TestPlainTrustedHostPortAndSchemeBinding(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"bookroom-search"},
	})
	for raw, want := range map[string]bool{
		"http://bookroom-search/sources.json":  true,
		"https://bookroom-search/sources.json": true,
		"http://bookroom-search:8080/admin":    false,
		"http://bookroom-search:443/admin":     false,
		"https://bookroom-search:80/admin":     false,
		"http://other-internal/sources.json":   false,
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.Equal(t, want, g.IsTrustedURL(u), raw)
	}
	require.True(t, g.IsTrustedAddr("bookroom-search:80"))
	require.False(t, g.IsTrustedAddr("bookroom-search:8080"))
}

// F-44/B2-06: default policy denies sensitive non-HTTP ports; legitimate
// non-standard HTTP ports (8080/8443) stay reachable for book sources.
func TestDefaultAllowedPorts(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{})
	for _, raw := range []string{"http://example.com:22/", "http://example.com:3306/", "http://example.com:6379/"} {
		u, _ := url.Parse(raw)
		require.Error(t, g.ValidateURL(u), raw)
		require.True(t, netutil.IsBlocked(g.ValidateURL(u)), raw)
	}
	for _, raw := range []string{"http://example.com/", "https://example.com/", "https://example.com:443/", "http://example.com:8080/", "https://example.com:8443/"} {
		u, _ := url.Parse(raw)
		require.NoError(t, g.ValidateURL(u), raw)
	}
	anyPort := netutil.MustGuard(netutil.Policy{AllowAnyPort: true})
	u, _ := url.Parse("http://example.com:8080/")
	require.NoError(t, anyPort.ValidateURL(u))

	explicit := netutil.MustGuard(netutil.Policy{AllowedPorts: []uint16{8080}})
	require.NoError(t, explicit.ValidateURL(u))
	u80, _ := url.Parse("http://example.com/")
	require.Error(t, explicit.ValidateURL(u80))

	// Trusted host:port entry exempts exactly that port.
	trusted := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"bookroom-search:8080"},
	})
	tu, _ := url.Parse("http://bookroom-search:8080/sources.json")
	require.NoError(t, trusted.ValidateURL(tu))
}

// F-44: DialContext must not bypass IP checks for plain trusted host on
// non-default ports.
func TestDialContextPlainTrustedNonDefaultPortBlocked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	plain := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"127.0.0.1"},
	})
	conn, err := plain.DialContext(context.Background(), "tcp", ln.Addr().String())
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err, "plain trusted host must not dial arbitrary loopback port")

	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	exact := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"127.0.0.1:" + port},
	})
	conn, err = exact.DialContext(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

// F-44: scheme-consistent bindings — a plain trusted host is exempted only on its own
// scheme's default port (http:80 / https:443), never crossed.
func TestTrustedAddrSchemeConsistentPorts(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"bookroom-search"},
	})
	require.True(t, g.IsTrustedAddrForScheme("bookroom-search:80", "http"))
	require.True(t, g.IsTrustedAddrForScheme("bookroom-search:443", "https"))
	require.False(t, g.IsTrustedAddrForScheme("bookroom-search:443", "http"))
	require.False(t, g.IsTrustedAddrForScheme("bookroom-search:80", "https"))
	// Explicit host:port entries bind exactly that port on any scheme.
	gp := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"bookroom-search:8080"},
	})
	require.True(t, gp.IsTrustedAddrForScheme("bookroom-search:8080", "http"))
	require.True(t, gp.IsTrustedAddrForScheme("bookroom-search:8080", "https"))
	require.False(t, gp.IsTrustedAddrForScheme("bookroom-search:80", "http"))
}
