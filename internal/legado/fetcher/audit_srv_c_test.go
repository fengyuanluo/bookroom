package fetcher

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
)

type auditMemCookieRepo struct {
	mu         sync.Mutex
	cookies    []domain.Cookie
	lastBefore time.Time
}

func (r *auditMemCookieRepo) Save(_ context.Context, c domain.Cookie) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cookies = append(r.cookies, c)
	return nil
}

func (r *auditMemCookieRepo) ListByDomain(_ context.Context, dom string) ([]domain.Cookie, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.Cookie
	for _, c := range r.cookies {
		if c.Domain == dom {
			out = append(out, c)
		}
	}
	return out, nil
}

func (r *auditMemCookieRepo) Delete(_ context.Context, _, _ string) error { return nil }

func (r *auditMemCookieRepo) DeleteExpired(_ context.Context, dom string, before time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastBefore = before
	var n int64
	keep := r.cookies[:0]
	for _, c := range r.cookies {
		if c.Domain == dom && c.ExpiresAt != nil && !c.ExpiresAt.After(before) {
			n++
			continue
		}
		keep = append(keep, c)
	}
	r.cookies = keep
	return n, nil
}

func TestAuditSrvC_S6_03_CookieSecurityAndExpiry(t *testing.T) {
	ctx := context.Background()
	repo := &auditMemCookieRepo{}
	m := &CookieManager{repo: repo, session: NewSessionCookieStore(), cache: newCookieLRU(16)}

	// Reject public suffix Domain=com.
	h := http.Header{}
	h.Add("Set-Cookie", "sid=poison; Domain=com; Path=/")
	if err := m.Save(ctx, "https://evil.com/", h); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Load(ctx, "https://victim.com/", "sid=legit"); err != nil || strings.Contains(got, "poison") {
		t.Fatalf("public suffix cookie leaked: got=%q err=%v", got, err)
	}

	// Enforce Secure + Path attributes.
	h2 := http.Header{}
	h2.Add("Set-Cookie", "sec=topsecret; Secure; Path=/secret")
	if err := m.Save(ctx, "https://app.example.org/secret/page", h2); err != nil {
		t.Fatal(err)
	}
	if leaked, err := m.Load(ctx, "http://app.example.org/secret/page", ""); err != nil || strings.Contains(leaked, "topsecret") {
		t.Fatalf("Secure cookie leaked over HTTP: %q err=%v", leaked, err)
	}
	if leaked, err := m.Load(ctx, "https://app.example.org/public", ""); err != nil || strings.Contains(leaked, "topsecret") {
		t.Fatalf("Path=/secret cookie leaked to /public: %q err=%v", leaked, err)
	}
	if okVal, err := m.Load(ctx, "https://app.example.org/secret/sub", ""); err != nil || !strings.Contains(okVal, "sec=topsecret") {
		t.Fatalf("valid Secure+Path cookie missing: %q err=%v", okVal, err)
	}

	// deleteExpiredBatch uses now and purges all expired cookies.
	oldExp := time.Now().Add(-10 * time.Minute)
	newExp := time.Now().Add(-1 * time.Minute)
	repo.cookies = []domain.Cookie{
		{Domain: "exp.example.net", Name: "old", Value: "1", ExpiresAt: &oldExp},
		{Domain: "exp.example.net", Name: "new", Value: "2", ExpiresAt: &newExp},
	}
	if _, err := m.Load(ctx, "https://exp.example.net/", ""); err != nil {
		t.Fatal(err)
	}
	if repo.lastBefore.Before(newExp) || len(repo.cookies) != 0 {
		t.Fatalf("deleteExpiredBatch left expired cookies: before=%v remaining=%d", repo.lastBefore, len(repo.cookies))
	}
}

func TestAuditSrvC_S6_05_SourceProxyAndDNSIPHardening(t *testing.T) {
	f := NewHTTPFetcher()
	f.allowSourceProxy = true
	if _, err := f.routeFor(domain.FetchRequest{
		URL:   "http://example.com/",
		Proxy: "http://127.0.0.1.nip.io:8080",
	}); err == nil {
		t.Fatalf("source proxy resolving to loopback must be rejected")
	}

	// HTTPS dnsIp wraps DialTLSContext.
	f2 := NewHTTPFetcher(WithAllowLoopbackForTest(true))
	f2.allowSourceDNSIP = true
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer tlsSrv.Close()
	tu, _ := url.Parse(tlsSrv.URL)
	route2, err := f2.routeFor(domain.FetchRequest{
		URL:   "https://nonexistent.invalid:" + tu.Port() + "/",
		DNSIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	conn, derr := route2.transport.DialTLSContext(ctx, "tcp", "nonexistent.invalid:"+tu.Port())
	if conn != nil {
		_ = conn.Close()
	}
	if derr != nil && (strings.Contains(derr.Error(), "no such host") || strings.Contains(derr.Error(), "lookup nonexistent.invalid")) {
		t.Fatalf("dnsIp failed to intercept HTTPS DialTLSContext: %v", derr)
	}

	// IPv6 dnsIp uses bracketed host.
	f3 := NewHTTPFetcher(WithAllowLoopbackForTest(true))
	f3.allowSourceDNSIP = true
	if _, err := f3.routeFor(domain.FetchRequest{URL: "http://example.com/", DNSIP: "::1"}); err != nil {
		t.Fatalf("IPv6 dnsIp ::1 rejected: %v", err)
	}
}

func TestAuditSrvC_S6_11_ByteBudgetAntiStarvationHexDataURIAndGzip(t *testing.T) {
	// 1. Continuous small workers cannot starve a queued large waiter.
	b := newByteBudget(100)
	stopSmall := make(chan struct{})
	var wg sync.WaitGroup
	var smallDone atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopSmall:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				rel, err := b.acquire(ctx, 20)
				cancel()
				if err == nil {
					smallDone.Add(1)
					time.Sleep(5 * time.Millisecond)
					rel()
				}
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	lctx, lcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	relLarge, lerr := b.acquire(lctx, 100)
	lcancel()
	if lerr != nil {
		close(stopSmall)
		wg.Wait()
		t.Fatalf("large waiter starved under continuous small traffic: %v", lerr)
	}
	relLarge()
	close(stopSmall)
	wg.Wait()

	// 2. EncodeBodyAsHex enforces maxBodyBytes on final hex output.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("A"), 1024))
	}))
	defer srv.Close()
	f := NewHTTPFetcher(WithAllowLoopbackForTest(true), WithMaxBodyBytes(1024))
	if resp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL, EncodeBodyAsHex: true}); err == nil && len(resp.Body) > 1024 {
		t.Fatalf("EncodeBodyAsHex exceeded limit: %d", len(resp.Body))
	}

	// 3. data: URI preserves literal '+'.
	dresp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: "data:text/plain,a+b%20c"})
	if err != nil || string(dresp.Body) != "a+b c" {
		t.Fatalf("data URI decode mismatch: got=%q err=%v", string(dresp.Body), err)
	}

	// 4. Only gunzip when Content-Encoding is gzip; corrupt gzip returns error.
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte("raw-gz-bytes"))
	_ = gzw.Close()
	gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(gzBuf.Bytes())
	}))
	defer gzSrv.Close()
	f2 := NewHTTPFetcher(WithAllowLoopbackForTest(true))
	gresp, err := f2.Fetch(context.Background(), domain.FetchRequest{URL: gzSrv.URL})
	if err != nil || !bytes.Equal(gresp.Body, gzBuf.Bytes()) {
		t.Fatalf("unexpected auto-gunzip without Content-Encoding: err=%v len=%d", err, len(gresp.Body))
	}
	if _, derr := decodeGzipBounded([]byte{0x1f, 0x8b, 0xff, 0xff}, 1024); derr == nil {
		t.Fatalf("corrupt gzip stream must return error")
	}
}
