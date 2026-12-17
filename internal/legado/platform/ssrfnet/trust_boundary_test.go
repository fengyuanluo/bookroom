package ssrfnet_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/platform/ssrfnet"
)

// F-44: ssrfnet shares netutil trusted判定 — plain host any-port is gone.
func TestSSRFNetPlainTrustedHostPortBinding(t *testing.T) {
	g := ssrfnet.NewGuard(ssrfnet.Options{TrustedHosts: []string{"bookroom-search"}})
	_, err := g.ValidateURL("http://bookroom-search/sources.json")
	require.NoError(t, err)
	_, err = g.ValidateURL("http://bookroom-search:9090/admin")
	require.ErrorIs(t, err, ssrfnet.ErrBlocked)
	_, err = g.ValidateURL("http://example.com:8080/")
	require.NoError(t, err, "non-standard HTTP ports allowed by default (B2-06)")
	_, err = g.ValidateURL("http://example.com:22/")
	require.ErrorIs(t, err, ssrfnet.ErrBlocked, "sensitive ports denied")
}

// F-44: per-source bound origin — source A cannot reach trusted host B.
func TestSSRFNetBoundOrigin(t *testing.T) {
	g := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{"search-a:8080", "vault-b:8080"},
		BoundOrigin:  "http://search-a:8080/c/zlib",
	})
	_, err := g.ValidateURL("http://search-a:8080/c/zlib/search")
	require.NoError(t, err)
	_, err = g.ValidateURL("http://vault-b:8080/admin")
	require.ErrorIs(t, err, ssrfnet.ErrBlocked)
	// Public targets remain reachable through the same guard.
	_, err = g.ValidateURL("https://example.com/book")
	require.NoError(t, err)
}

// F-44: per-source bound origin also binds the scheme — a plain trusted host is not
// exempted on the other scheme's default port.
func TestSSRFNetBoundOriginSchemeBinding(t *testing.T) {
	g := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{"search-a:8080"},
		BoundOrigin:  "http://search-a:8080/c/zlib",
	})
	_, err := g.ValidateURL("http://search-a:8080/c/zlib/search")
	require.NoError(t, err)
	// Different scheme on the same host:port is not the bound origin.
	_, err = g.ValidateURL("https://search-a:8080/c/zlib/search")
	require.ErrorIs(t, err, ssrfnet.ErrBlocked)
}
