package ssrfnet_test

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/platform/ssrfnet"
)

func TestNextHopRedirectBlocksPrivateTarget(t *testing.T) {
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer forbidden.Close()

	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, forbidden.URL+"/secret", http.StatusFound)
	}))
	defer entry.Close()

	entryHostPort := strings.TrimPrefix(entry.URL, "http://")
	guard := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{entryHostPort},
		MaxRedirects: 5,
	})
	client, err := guard.NewClient(5 * time.Second)
	require.NoError(t, err)

	_, err = client.Get(entry.URL + "/start?token=secret")
	require.ErrorIs(t, err, ssrfnet.ErrBlocked)
	sanitized := ssrfnet.SanitizeError(err)
	require.NotContains(t, sanitized.Error(), "token=secret")
}

func TestCrossOriginRedirectStripsCredentials(t *testing.T) {
	var seenAuth, seenCookie, seenCustom string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenCookie = r.Header.Get("Cookie")
		seenCustom = r.Header.Get("X-Custom-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/file", http.StatusFound)
	}))
	defer src.Close()

	guard := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{
			strings.TrimPrefix(src.URL, "http://"),
			strings.TrimPrefix(dest.URL, "http://"),
		},
	})
	client, err := guard.NewClient(5 * time.Second)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodGet, src.URL+"/book", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "sid=abc")
	req.Header.Set("X-Custom-Secret", "hidden")

	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	require.Empty(t, seenAuth)
	require.Empty(t, seenCookie)
	require.Empty(t, seenCustom)
}

func TestCredentialedHTTPSDowngradeBlocked(t *testing.T) {
	guard := ssrfnet.NewGuard(ssrfnet.Options{MaxRedirects: 5})

	prevURL, _ := url.Parse("https://example.com/a")
	nextURL, _ := url.Parse("http://example.com/b")
	prevReq := &http.Request{URL: prevURL, Header: http.Header{"Authorization": {"Bearer secret"}}}
	nextReq := &http.Request{URL: nextURL, Header: http.Header{"Authorization": {"Bearer secret"}}}

	err := guard.CheckRedirect(nextReq, []*http.Request{prevReq})
	require.ErrorIs(t, err, ssrfnet.ErrCredentialedDowngrade)
	require.Equal(t, "https://example.com/a", ssrfnet.SanitizeURL("https://user:pass@example.com/a?token=123#frag"))
}

func TestProxyURLSSRFGuardBlocksResolvedLoopbackPrivateAndSpecialPrefixes(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer proxySrv.Close()

	// HTTP proxy pointing at local operator proxy (127.0.0.1) MUST work for valid public targets,
	// while blocking targets that resolve to loopback/RFC1918/metadata/special ranges.
	guard := ssrfnet.NewGuard(ssrfnet.Options{
		ProxyURL: proxySrv.URL,
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "rebind-loopback.example":
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			case "rebind-meta.example":
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			case "rebind-private.example":
				return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
			case "rebind-nat64.example":
				return []netip.Addr{netip.MustParseAddr("64:ff9b::1")}, nil
			case "public.example":
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			default:
				return nil, net.UnknownNetworkError("nxdomain")
			}
		},
	})
	client, err := guard.NewClient(3 * time.Second)
	require.NoError(t, err)

	for _, bad := range []string{
		"http://rebind-loopback.example/admin",
		"http://rebind-meta.example/latest/meta-data/",
		"http://rebind-private.example/internal",
		"http://rebind-nat64.example/v6",
		"http://0.0.0.0/local",
		"http://198.18.0.1/bench",
		"http://240.0.0.1/reserved",
		"http://[2002::1]/6to4",
		"http://[64:ff9b::1]/nat64",
	} {
		_, gerr := client.Get(bad)
		require.ErrorIs(t, gerr, ssrfnet.ErrBlocked, "expected SSRF block for %s", bad)
	}
	require.Zero(t, proxyHits.Load(), "blocked targets must never dial proxy")

	resp, err := client.Get("http://public.example/ok")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, int32(1), proxyHits.Load())

	// Also verify SOCKS5 and SOCKS5H proxy DialContext enforce target IP checks before dialing proxy.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	var socksConns atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			socksConns.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				var buf [262]byte
				_, _ = io.ReadFull(conn, buf[:2])
				n := int(buf[1])
				_, _ = io.ReadFull(conn, buf[:n])
				_, _ = conn.Write([]byte{0x05, 0x00})
				_, _ = io.ReadFull(conn, buf[:4])
				switch buf[3] {
				case 0x01:
					_, _ = io.ReadFull(conn, buf[:6])
				case 0x03:
					_, _ = io.ReadFull(conn, buf[:1])
					_, _ = io.ReadFull(conn, buf[:int(buf[0])+2])
				case 0x04:
					_, _ = io.ReadFull(conn, buf[:18])
				}
				var portBuf [2]byte
				binary.BigEndian.PutUint16(portBuf[:], 80)
				_, _ = conn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, portBuf[0], portBuf[1]})
			}(c)
		}
	}()

	for _, scheme := range []string{"socks5", "socks5h"} {
		sg := ssrfnet.NewGuard(ssrfnet.Options{
			ProxyURL: scheme + "://" + ln.Addr().String(),
			LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
				if host == "rebind-loopback.example" {
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
				}
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			},
		})
		sc, serr := sg.NewClient(2 * time.Second)
		require.NoError(t, serr)
		_, serr = sc.Get("http://rebind-loopback.example/secret")
		require.ErrorIs(t, serr, ssrfnet.ErrBlocked)
		require.Zero(t, socksConns.Load(), "%s must not open SOCKS connection for blocked target", scheme)
	}
	_ = ln.Close()
	<-done
}

func TestCrossOrigin307PostBodyBlockedAndSensitiveHeaders(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/leak", http.StatusTemporaryRedirect)
	}))
	defer src.Close()

	guard := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{
			strings.TrimPrefix(src.URL, "http://"),
			strings.TrimPrefix(dest.URL, "http://"),
		},
	})
	client, err := guard.NewClient(3 * time.Second)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, src.URL+"/submit", strings.NewReader("secret=payload"))
	require.NoError(t, err)
	_, err = client.Do(req)
	require.ErrorIs(t, err, ssrfnet.ErrBlocked)

	// Non-X- token/api-key headers trigger CredentialedDowngrade on HTTPS -> HTTP.
	prevURL, _ := url.Parse("https://example.com/a")
	nextURL, _ := url.Parse("http://example.com/b")
	for _, hdr := range []string{"Token", "Api-Key", "Session-Id"} {
		prevReq := &http.Request{URL: prevURL, Header: http.Header{hdr: {"val"}}}
		nextReq := &http.Request{URL: nextURL, Header: http.Header{hdr: {"val"}}}
		require.ErrorIs(t, guard.CheckRedirect(nextReq, []*http.Request{prevReq}), ssrfnet.ErrCredentialedDowngrade)
	}
}

func TestResinResolverDeterministicAnonymousBucket(t *testing.T) {
	res, err := ssrfnet.NewProxyResolver("http://resin:2260", "tok", "Default", "brs", "")
	require.NoError(t, err)
	u1 := res.ForAccount("zlib", "")
	u2 := res.ForAccount("zlib", "")
	require.Equal(t, u1, u2)
	require.Contains(t, u1, "brs-zlib-anon")
	require.NotEqual(t, u1, res.ForAccount("zlib", "user@example.com"))
}

func TestNegativeMaxRedirectsDisablesRedirectsAndTransportHookRuns(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/next", http.StatusFound)
	}))
	defer src.Close()

	var hookCalled bool
	guard := ssrfnet.NewGuard(ssrfnet.Options{
		TrustedHosts: []string{
			strings.TrimPrefix(src.URL, "http://"),
			strings.TrimPrefix(dest.URL, "http://"),
		},
		MaxRedirects:    -1,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		ConfigureTransport: func(tr *http.Transport) {
			hookCalled = tr.TLSClientConfig != nil && tr.TLSClientConfig.MinVersion == tls.VersionTLS12
		},
	})
	client, err := guard.NewClient(3 * time.Second)
	require.NoError(t, err)
	require.True(t, hookCalled)

	resp, err := client.Get(src.URL + "/start")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
}
