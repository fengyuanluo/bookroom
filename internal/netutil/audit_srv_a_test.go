package netutil_test

import (
	"net/netip"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/netutil"
)

func TestAuditSrvA_S1_08_ValidateTrustedHostAndAllowTrustedInternal(t *testing.T) {
	specialAndInternal := []string{
		"0.0.0.1",
		"64:ff9b::7f00:1",
		"2002:7f00:1::",
		"198.18.0.1",
		"::127.0.0.1",
		"100.100.100.200",
		"fd00:ec2::254",
		"metadata.google.internal",
		"metadata.internal",
		"service.local",
		"intranet.lan",
		"internal-svc",
	}
	for _, host := range specialAndInternal {
		require.Error(t, netutil.ValidateTrustedHost(host), "ValidateTrustedHost(%q) must reject", host)
	}
	require.NoError(t, netutil.ValidateTrustedHost("example.com"))
	require.NoError(t, netutil.ValidateTrustedHost("api.example.com:8443"))
	require.NoError(t, netutil.ValidateTrustedHost("93.184.216.34"))

	// Even with AllowTrustedInternal=true, cloud metadata / link-local / unspecified / multicast are rejected.
	for _, bad := range []string{
		"169.254.169.254",
		"0.0.0.0",
		"100.100.100.200",
		"[fd00:ec2::254]:80",
		"[fe80::1]:80",
		"224.0.0.1",
		"metadata.google.internal",
	} {
		_, err := netutil.NewGuard(netutil.Policy{
			AllowTrustedInternal: true,
			StrictTrustedHosts:   true,
			TrustedHosts:         []string{bad},
		})
		require.Error(t, err, "AllowTrustedInternal must still reject %q", bad)
	}

	// Legitimate internal/loopback operator hosts still work under AllowTrustedInternal.
	g, err := netutil.NewGuard(netutil.Policy{
		AllowTrustedInternal: true,
		StrictTrustedHosts:   true,
		TrustedHosts:         []string{"bookroom-search:8080", "127.0.0.1:8091", "10.0.0.5:8080"},
	})
	require.NoError(t, err)
	require.NotNil(t, g)
}

func TestAuditSrvA_S1_09_CheckIPSpecialPrefixesAndLoopbackV6(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{})
	for _, raw := range []string{
		"::127.0.0.1",
		"::169.254.169.254",
		"::10.0.0.1",
		"64:ff9b:1::7f00:1",
		"192.88.99.1",
	} {
		err := g.CheckIP(netip.MustParseAddr(raw))
		require.ErrorIs(t, err, netutil.ErrProhibitedIP, "CheckIP(%s)", raw)
	}

	// AllowLoopback must still permit ::1 even though ::/96 is in blockedSpecialPrefixes.
	gLoop := netutil.MustGuard(netutil.Policy{AllowLoopback: true})
	require.NoError(t, gLoop.CheckIP(netip.MustParseAddr("::1")))
	require.ErrorIs(t, gLoop.CheckIP(netip.MustParseAddr("::127.0.0.1")), netutil.ErrProhibitedIP)
}

func TestAuditSrvA_S8_01_CloudMetadataAlwaysBlocked(t *testing.T) {
	g := netutil.MustGuard(netutil.Policy{
		AllowPrivate:         true,
		AllowCGNAT:           true,
		AllowInternalNames:   true,
		AllowTrustedInternal: true,
	})
	for _, rawIP := range []string{
		"100.100.100.200",
		"::ffff:100.100.100.200",
		"fd00:ec2::254",
		"169.254.169.254",
		"fe80::1",
	} {
		addr := netip.MustParseAddr(rawIP)
		require.ErrorIs(t, g.CheckIP(addr), netutil.ErrProhibitedIP, "CheckIP(%s)", rawIP)
		ep := netip.AddrPortFrom(addr, 80).String()
		require.ErrorIs(t, g.DialControl("tcp", ep, nil), netutil.ErrProhibitedIP, "DialControl(%s)", ep)
	}
	for _, rawURL := range []string{
		"http://100.100.100.200/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		u, err := url.Parse(rawURL)
		require.NoError(t, err)
		require.Error(t, g.ValidateURL(u), "ValidateURL(%s)", rawURL)
	}
}
