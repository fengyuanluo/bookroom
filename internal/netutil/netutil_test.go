package netutil_test

import (
	"net/http"
	"net/netip"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/netutil"
)

func TestGuardBlocksLoopbackPrivateCGNATAndInternalNames(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{})

	blockedURLs := []string{
		"http://127.0.0.1:8080/healthz",
		"http://localhost:8080/api",
		"http://[::1]:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"http://172.16.0.5/admin",
		"http://192.168.1.1/router",
		"http://100.64.0.1/cgnat",
		"http://bookroom-search:8080/sources.json",
		"http://service.internal/secret",
		"ftp://example.com/file.epub",
		"https://user:pass@example.com/secret",
	}
	for _, raw := range blockedURLs {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		err = g.ValidateURL(u)
		require.Error(t, err, "expected SSRF block for %s", raw)
		require.True(t, netutil.IsBlocked(err), "expected IsBlocked for %s, got %v", raw, err)
	}

	// Public HTTPS URL passes static validation.
	pub, _ := url.Parse("https://example.com/book/1")
	require.NoError(t, g.ValidateURL(pub))

	// Public IP passes CheckIP; private/loopback/link-local fail CheckIP.
	require.NoError(t, g.CheckIP(netip.MustParseAddr("93.184.216.34")))
	require.Error(t, g.CheckIP(netip.MustParseAddr("127.0.0.1")))
	require.Error(t, g.CheckIP(netip.MustParseAddr("10.202.0.5")))
	require.Error(t, g.CheckIP(netip.MustParseAddr("169.254.169.254")))
}

func TestGuardTrustedHostsAllowlistScoped(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         []string{"bookroom-search:8080"},
	})
	allowed, _ := url.Parse("http://bookroom-search:8080/c/uaa/search")
	require.NoError(t, g.ValidateURL(allowed))
	require.True(t, g.IsTrustedURL(allowed))

	// Wrong port on trusted host or different internal host MUST remain blocked.
	wrongPort, _ := url.Parse("http://bookroom-search:9090/admin")
	require.Error(t, g.ValidateURL(wrongPort))
	otherInternal, _ := url.Parse("http://vaultwarden:80/api")
	require.Error(t, g.ValidateURL(otherInternal))
}

func TestRedirectPolicyBlocksDowngradeAndStripsCrossOriginSecrets(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{})
	check := netutil.RedirectPolicy{
		MaxRedirects:               3,
		BlockCredentialedDowngrade: true,
		StripHeadersOnCrossOrigin:  []string{"X-Api-Key"},
		ValidateURL:                g.ValidateURL,
	}.CheckFunc()

	// HTTPS -> HTTP downgrade with Authorization header MUST be blocked.
	orig, _ := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
	orig.Header.Set("Authorization", "Bearer top-secret")
	orig.Header.Set("X-Api-Key", "k123")
	downgrade, _ := http.NewRequest(http.MethodGet, "http://example.com/next", nil)
	downgrade.Header = orig.Header.Clone()
	err := check(downgrade, []*http.Request{orig})
	require.ErrorIs(t, err, netutil.ErrCredentialedDowngrade)

	// Cross-origin HTTPS -> HTTPS redirect strips Authorization, Cookie, and X-Api-Key.
	cross, _ := http.NewRequest(http.MethodGet, "https://other.example.org/file", nil)
	cross.Header = orig.Header.Clone()
	cross.Header.Set("Cookie", "sid=secret")
	require.NoError(t, check(cross, []*http.Request{orig}))
	require.Empty(t, cross.Header.Get("Authorization"))
	require.Empty(t, cross.Header.Get("Cookie"))
	require.Empty(t, cross.Header.Get("X-Api-Key"))

	// Redirect to loopback MUST be blocked.
	toLoopback, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/secret", nil)
	require.True(t, netutil.IsBlocked(check(toLoopback, []*http.Request{orig})))
}
