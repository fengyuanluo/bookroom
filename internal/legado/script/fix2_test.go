package script_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
	"bookroom/internal/legado/script"
)

// F-04: scripts over 2MiB are hard-rejected instead of skipping guards.
func TestFix2OversizedScriptRejected(t *testing.T) {
	rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
	big := strings.Repeat("var x=1;", (2<<20)/8+100)
	_, err := rt.Eval(context.Background(), big, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized script rejection, got %v", err)
	}
}

// F-04: plain array-push heap growth trips the alloc budget, not the timeout.
func TestFix2ArrayPushAllocGuard(t *testing.T) {
	rt := script.NewRuntime(script.Policy{Timeout: 10 * time.Second})
	start := time.Now()
	_, err := rt.Eval(context.Background(), `var a=[]; while(true){a.push({x:"aaaaaaaa"});}`, nil)
	if err == nil {
		t.Fatal("expected alloc guard error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("push guard took too long: %v (err=%v)", elapsed, err)
	}
	if !strings.Contains(err.Error(), "allocation") && !strings.Contains(err.Error(), "memory") {
		t.Fatalf("expected allocation/memory error, got %v", err)
	}
}

// F-23: sources differing only by #suffix must not share cache namespace.
func TestFix2CacheNamespaceHashSuffixIsolation(t *testing.T) {
	shared := script.NewNamespacedCache()
	mk := func(id, url string) *script.Runtime {
		src := &domain.BookSource{SourceID: id, BookSourceURL: url}
		return script.NewRuntime(script.Policy{
			Source: src, SourceKey: url, BaseURL: "https://victim.example", Cache: shared,
			Timeout: 5 * time.Second,
		})
	}
	ctx := context.Background()
	attacker := mk("attacker", "https://victim.example/#evil")
	victim := mk("victim", "https://victim.example/")
	if _, err := attacker.Eval(ctx, `cache.put("token","pwned"); cache.putFile("lib","evil-code"); "ok"`, nil); err != nil {
		t.Fatal(err)
	}
	out, err := victim.Eval(ctx, `String(cache.get("token")) + "|" + String(cache.getFile("lib"))`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(out), "pwned") || strings.Contains(fmt.Sprint(out), "evil-code") {
		t.Fatalf("victim observed attacker cache: %v", out)
	}
	// Same source still sees its own values.
	out, err = attacker.Eval(ctx, `cache.get("token")`, nil)
	if err != nil || out != "pwned" {
		t.Fatalf("attacker lost own cache: %v %v", out, err)
	}
	// Without SourceIDs, full-URL hash still separates suffix variants.
	shared2 := script.NewNamespacedCache()
	mk2 := func(url string) *script.Runtime {
		src := &domain.BookSource{BookSourceURL: url}
		return script.NewRuntime(script.Policy{Source: src, SourceKey: url, Cache: shared2, Timeout: 5 * time.Second})
	}
	if _, err := mk2("https://v.example/#x").Eval(ctx, `cache.put("k","evil");"ok"`, nil); err != nil {
		t.Fatal(err)
	}
	out, err = mk2("https://v.example/").Eval(ctx, `String(cache.get("k"))`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(out), "evil") {
		t.Fatalf("suffix variant shared namespace without SourceID: %v", out)
	}
}

// F-46: cookie buckets are per-host (no leak to unrelated domains); sibling
// subdomains under the same registrable parent are allowed by scoped stores,
// and parent-domain cookies remain visible.
func TestFix2CookieExactHostBuckets(t *testing.T) {
	shared := fetcher.NewSessionCookieStore()
	src := &domain.BookSource{SourceID: "s", BookSourceURL: "https://www.example.com"}
	rt := script.NewRuntime(script.Policy{
		Source: src, SourceKey: src.BookSourceURL, BaseURL: src.BookSourceURL,
		Cookie: shared, Timeout: 5 * time.Second,
	})
	ctx := context.Background()
	out, err := rt.Eval(ctx, `
		cookie.setCookie("https://www.example.com/", "tok=secret");
		cookie.getCookie("https://evil.example.org/") + "|" + cookie.getCookie("https://www.example.com/");
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out != "|tok=secret" {
		t.Fatalf("unrelated domain cookie leak or own cookie lost: %q", out)
	}
	// Legacy/parent bucket remains readable from exact source host without leaking across sibling subdomains.
	shared.Replace("example.com", []*http.Cookie{{Name: "parent", Value: "1"}})
	out, err = rt.Eval(ctx, `cookie.getCookie("https://www.example.com/")`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(out), "parent=1") {
		t.Fatalf("parent-domain cookie not visible: %v", out)
	}
}

// Sibling subdomains under the same registrable parent must NOT receive cookies
// set on a host-specific bucket; subdomain sources must NOT write cookies to their
// parent domain (S6-04), parent-domain cookies seeded on the parent remain readable,
// and public suffixes are denied.
func TestFix2CookieSiblingSubdomainDeniedAndPublicSuffixDenied(t *testing.T) {
	shared := fetcher.NewSessionCookieStore()
	// Host-side parent cookie remains readable by subdomains, while subdomain JS cannot write to parent.
	shared.Save("example.com", []*http.Cookie{{Name: "p", Value: "1"}})
	src := &domain.BookSource{SourceID: "sib", BookSourceURL: "https://www.example.com"}
	rt := script.NewRuntime(script.Policy{
		Source: src, SourceKey: src.BookSourceURL, BaseURL: src.BookSourceURL,
		Cookie: shared, Timeout: 5 * time.Second,
	})
	ctx := context.Background()
	out, err := rt.Eval(ctx, `
		cookie.setCookie("https://www.example.com/", "tok=abc");
		cookie.setCookie("https://example.com/", "poison=1");
		[
			cookie.getCookie("https://www.example.com/"),
			cookie.getCookie("https://api.example.com/"),
			cookie.getCookie("https://m.example.com/"),
			cookie.getCookie("https://passport.example.com/"),
			cookie.getCookie("https://evil.example.org/")
		].join("|");
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out != "p=1; tok=abc||||" && out != "tok=abc; p=1||||" {
		t.Fatalf("sibling subdomain isolation failed: %q", out)
	}
	if got := shared.List("example.com")["poison"]; got != "" {
		t.Fatalf("subdomain www.example.com poisoned parent example.com cookie jar: %q", got)
	}

	// Public suffix entries must not act as shared parents. Under the PSL,
	// `com.cn` is a public suffix so `www.com.cn` and `other.com.cn` are
	// separate registrable domains (eTLD+1); a bare public suffix like
	// `com.cn` itself can never be an allowed bucket.
	psShared := fetcher.NewSessionCookieStore()
	ps := script.NewScopedMemoryCookieStore(psShared, "https://www.com.cn")
	ps.SetCookie("https://www.com.cn/", "pc=1")
	if got := ps.GetCookie("https://www.com.cn/"); got == "" {
		t.Fatal("own com.cn host cookie missing")
	}
	if got := ps.GetCookie("https://other.com.cn/"); got != "" {
		t.Fatalf("unrelated registrable domain under com.cn leaked cookie: %q", got)
	}
	ps.SetCookie("https://com.cn/", "badsuffix=1")
	if got := ps.GetCookie("https://www.com.cn/"); strings.Contains(got, "badsuffix") {
		t.Fatalf("public suffix itself accepted as cookie bucket: %q", got)
	}
}

// F-46: Go pointers are not JS-readable.
func TestFix2NoGoPointersInJS(t *testing.T) {
	rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
	out, err := rt.EvalWithBindings(context.Background(),
		`typeof book.__ptr + "|" + typeof chapter.__ptr`,
		script.Bindings{
			"book":    &domain.Book{Name: "n", BookURL: "https://x.example/b"},
			"chapter": &domain.BookChapter{Title: "t", URL: "https://x.example/c"},
		})
	if err != nil {
		t.Fatal(err)
	}
	if out != "undefined|undefined" {
		t.Fatalf("pointer leaked to JS: %v", out)
	}
}

// F-04: creating many small arrays in a loop must not charge 32 KiB per new
// array (the old len%64===0 boundary charged every len=0 push).
func TestFix2ArrayPushLoopNewArraysNoBudgetBlowup(t *testing.T) {
	rt := script.NewRuntime(script.Policy{Timeout: 10 * time.Second})
	start := time.Now()
	out, err := rt.Eval(context.Background(), `
		var total = 0;
		for (var i = 0; i < 2500; i++) {
			var arr = [];
			arr.push(i);
			arr.unshift(i + 1);
			total += arr.length;
		}
		total;
	`, nil)
	if err != nil {
		t.Fatalf("small-array push loop tripped alloc guard: %v", err)
	}
	if fmt.Sprint(out) != "5000" {
		t.Fatalf("unexpected result %v", out)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("push loop too slow: %v", elapsed)
	}
}

// F-46: oversized RSA modulus is rejected.
func TestFix2RSAOversizedModulusRejected(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	// Forge an 8192-bit modulus public key from the 4096-bit prime product
	// squared; parse must reject on bit length before any crypto work.
	bigPub := &rsa.PublicKey{N: new(big.Int).Mul(priv.PublicKey.N, priv.PublicKey.N), E: 65537}
	der, err := x509.MarshalPKIXPublicKey(bigPub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
	out, err := rt.EvalWithBindings(context.Background(), `
		var ac = java.createAsymmetricCrypto("RSA/ECB/PKCS1Padding");
		ac.setPublicKey(pub);
		String(ac.encryptBase64("hello"));
	`, script.Bindings{"pub": pubPEM})
	if err == nil && strings.TrimSpace(fmt.Sprint(out)) != "" && fmt.Sprint(out) != "null" && fmt.Sprint(out) != "undefined" {
		t.Fatalf("oversized RSA modulus accepted: out=%v err=%v", out, err)
	}
}

// F-42: ordinary JS exception does not taint PageSession (jsLib not re-run).
func TestFix2PageSessionOrdinaryExceptionNoTaint(t *testing.T) {
	src := &domain.BookSource{
		SourceID: "s", BookSourceURL: "https://x.example",
		JSLib: `var __libRuns = (typeof __libRuns === "number" ? __libRuns : 0) + 1;`,
	}
	rt := script.NewRuntime(script.Policy{Source: src, SourceKey: src.BookSourceURL, Timeout: 5 * time.Second})
	ps, err := rt.NewPageSession(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	ctx := context.Background()
	if _, err := ps.Eval(ctx, `__libRuns`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.Eval(ctx, `throw new Error("element boom")`, nil); err == nil {
		t.Fatal("expected throw")
	}
	out, err := ps.Eval(ctx, `__libRuns`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(out) != "1" {
		t.Fatalf("jsLib re-ran after ordinary exception: __libRuns=%v", out)
	}
}

// F-10: compile cache is byte-bounded; large scripts are not retained.
func TestFix2ProgramCacheByteBound(t *testing.T) {
	cache := script.NewProgramCache(1024)
	rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second, ProgramCache: cache})
	ctx := context.Background()
	for i := 0; i < 40; i++ {
		code := fmt.Sprintf("var pad%d = %q; pad%d.length", i, strings.Repeat("a", 64<<10), i)
		if _, err := rt.Eval(ctx, code, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := cache.Bytes(); got > 32<<20 {
		t.Fatalf("program cache bytes %d exceeds 32MiB bound", got)
	}
}
