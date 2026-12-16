package script_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
	"bookroom/internal/legado/platform/apperr"
	"bookroom/internal/legado/script"
)

func TestScriptSigmaMD3Upgrades(t *testing.T) {
	var inFlight, maxSeen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = w.Write([]byte("final-ok"))
		case "/slow":
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte("slow-ok"))
		case "/err":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("bad-input-body"))
		case "/batch":
			cur := inFlight.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inFlight.Add(-1)
			_, _ = w.Write([]byte("batch-" + r.URL.Query().Get("i")))
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()

	f := fetcher.NewHTTPFetcher(fetcher.WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}), fetcher.WithTimeout(2*time.Second))

	t.Run("per-source-page VM reuse runs jsLib once", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		src := &domain.BookSource{
			SourceID:       "s1",
			BookSourceURL:  "https://example.com",
			BookSourceName: "Example",
			JSLib:          `var calls = (typeof calls === "undefined") ? 1 : calls + 1; function bump(){ return ++calls; }`,
		}
		ps, err := rt.NewPageSession(context.Background(), src)
		if err != nil {
			t.Fatalf("NewPageSession: %v", err)
		}
		defer ps.Close()
		v1, err := ps.Eval(context.Background(), "bump()", nil)
		if err != nil || v1 != int64(2) {
			t.Fatalf("expected 2, got %v (err=%v)", v1, err)
		}
		v2, err := ps.Eval(context.Background(), "bump()", nil)
		if err != nil || v2 != int64(3) {
			t.Fatalf("expected 3, got %v (err=%v)", v2, err)
		}
	})

	t.Run("java.get DisableRedirects, connect callTime/errorBody/raw, timeout", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Fetcher: f, Timeout: 2 * time.Second})
		res, err := rt.Eval(context.Background(), `
			var rGet = java.get("`+srv.URL+`/redir", {});
			var rConn = java.connect("`+srv.URL+`/redir", {});
			var rErr = java.connect("`+srv.URL+`/err", {});
			var rTimeout = java.connect("`+srv.URL+`/slow", {}, 25);
			JSON.stringify({
				getCode: rGet.code(),
				connBody: rConn.body(),
				connTimePos: rConn.callTime() > 0,
				rawUrl: rConn.raw().request().url().toString(),
				errBody: rErr.errorBody(),
				timeoutCode: rTimeout.callTime()
			});
		`, nil)
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		got := res.(string)
		for _, sub := range []string{`"getCode":302`, `"connBody":"final-ok"`, `"connTimePos":true`, `"errBody":"bad-input-body"`, `"timeoutCode":-2`, srv.URL + "/final"} {
			if !containsStr(got, sub) {
				t.Fatalf("expected %q in %s", sub, got)
			}
		}
	})

	t.Run("ajaxAll concurrency cap <=4 and 20 URL / 25 subreq caps", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Fetcher: f, Timeout: 5 * time.Second})
		inFlight.Store(0)
		maxSeen.Store(0)
		_, err := rt.Eval(context.Background(), `
			var urls = [];
			for (var i = 0; i < 12; i++) urls.push("`+srv.URL+`/batch?i=" + i);
			var out = java.ajaxAll(urls, true);
			if (out.length !== 12 || out[0].body() !== "batch-0") throw new Error("bad batch");
		`, nil)
		if err != nil {
			t.Fatalf("ajaxAll 12: %v", err)
		}
		if maxSeen.Load() > 4 {
			t.Fatalf("expected max concurrency <= 4, got %d", maxSeen.Load())
		}

		// > 20 URLs cap
		if _, err := rt.Eval(context.Background(), `
			var u = []; for (var i = 0; i < 21; i++) u.push("`+srv.URL+`/batch?i=" + i);
			java.ajaxAll(u, true);
		`, nil); err == nil {
			t.Fatalf("expected error for >20 URLs")
		}

		// > 25 total subreqs cap across calls
		if _, err := rt.Eval(context.Background(), `
			var u = []; for (var i = 0; i < 15; i++) u.push("`+srv.URL+`/batch?i=" + i);
			java.ajaxAll(u, true);
			java.ajaxAll(u, true);
		`, nil); err == nil {
			t.Fatalf("expected error when exceeding 25 HTTP subreqs per Eval")
		}
	})

	t.Run("RSA asymmetric crypto, createSign, and digestBase64Str", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)}))
		pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		out, err := rt.EvalWithBindings(context.Background(), `
			var ac = java.createAsymmetricCrypto("RSA/ECB/PKCS1Padding");
			ac.setPublicKey(pub);
			ac.setPrivateKey(priv);
			var enc = ac.encryptBase64("hello-rsa");
			var dec = ac.decryptStrFromBase64(enc);

			var s = java.createSign("SHA256withRSA");
			s.setPrivateKey(priv);
			s.setPublicKey(pub);
			s.update("payload");
			var sig = s.signBase64();
			var ok = s.verifyBase64(sig);

			var d = java.digestBase64Str("abc", "SHA256");
			JSON.stringify({dec: dec, ok: ok, d: d});
		`, script.Bindings{"pub": pubPEM, "priv": privPEM})
		if err != nil {
			t.Fatalf("rsa eval: %v", err)
		}
		got := out.(string)
		if !containsStr(got, `"dec":"hello-rsa"`) || !containsStr(got, `"ok":true`) || !containsStr(got, `"d":"ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0="`) {
			t.Fatalf("unexpected RSA/sign output: %s", got)
		}
	})

	t.Run("cache.putFile quota/namespace, typed getters, source/book/chapter Sigma bindings, reGetBook depth=1", func(t *testing.T) {
		var reGetCalls atomic.Int32
		var nestedReGet any = "unset"
		var rt *script.Runtime
		rt = script.NewRuntime(script.Policy{
			Timeout:  2 * time.Second,
			FileRoot: t.TempDir(),
			OnReGetBook: func(ctx context.Context, b *domain.Book) error {
				reGetCalls.Add(1)
				var err error
				nestedReGet, err = rt.EvalWithBindings(ctx, `java.reGetBook()`, script.Bindings{"book": b})
				return err
			},
		})
		src := &domain.BookSource{SourceID: "src_a", BookSourceURL: "https://a.test", BookSourceName: "A"}
		bk := &domain.Book{Name: "BookA", Author: " AuthorX ", CoverURL: "c1", CustomCoverURL: "c2", Intro: "i1"}
		ch := &domain.BookChapter{Title: "Ch1", Index: 0}

		out, err := rt.EvalWithBindings(context.Background(), `
			source.putConcurrent("2/1000");
			source.setTemporaryVariable("tk", "tv");
			cache.put("n", "42");
			cache.put("f", "3.5");
			var okPut = cache.putFile("k1", "file-val", 60);
			var bigOk = cache.putFile("big", "x".repeat(3*1024*1024));
			chapter.putImgUrl("https://img/1.jpg");
			chapter.putLyric("lrc");
			chapter.putDanmaku("dm");
			chapter.putBigVariable("cb", "cv");
			book.putBigVariable("bb", "bv");
			var re1 = java.reGetBook();
			JSON.stringify({
				tv: source.getTemporaryVariable("tk"),
				n: cache.getInt("n"),
				f: cache.getDouble("f"),
				fv: cache.getFile("k1"),
				okPut: okPut,
				bigOk: bigOk,
				dc: book.getDisplayCover(),
				ra: book.getRealAuthor(),
				bb: book.getBigVariable("bb"),
				cb: chapter.getBigVariable("cb"),
				re1: re1,
				fb: fromBookInfo
			});
		`, script.Bindings{"source": src, "book": bk, "chapter": ch, "fromBookInfo": true})
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		got := out.(string)
		for _, want := range []string{`"tv":"tv"`, `"n":42`, `"f":3.5`, `"fv":"file-val"`, `"okPut":true`, `"bigOk":false`, `"dc":"c2"`, `"ra":"AuthorX"`, `"bb":"bv"`, `"cb":"cv"`, `"re1":true`, `"fb":true`} {
			if !containsStr(got, want) {
				t.Fatalf("expected %s in %s", want, got)
			}
		}
		if src.ConcurrentRate != "2/1000" || ch.ImgURL != "https://img/1.jpg" || reGetCalls.Load() != 1 || nestedReGet != false {
			t.Fatalf("unexpected mutations: rate=%q img=%q reGet=%d nested=%v", src.ConcurrentRate, ch.ImgURL, reGetCalls.Load(), nestedReGet)
		}
	})

	t.Run("browser APIs throw unsupported_browser_capability", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		_, err := rt.Eval(context.Background(), `java.startBrowser("https://example.com", "login")`, nil)
		ae, ok := apperr.As(err)
		if !ok || ae.Code != apperr.CodeUnsupportedBrowserCapability {
			t.Fatalf("expected unsupported_browser_capability, got %v", err)
		}
	})
}

func containsStr(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && (func() bool {
		for i := 0; i <= len(haystack)-len(needle); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})())
}

// regression: memory cookie store isolates cookies per source origin
func TestMemoryCookieStoreCrossSourceIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	shared := fetcher.NewSessionCookieStore()

	srcA := &domain.BookSource{SourceID: "a", BookSourceURL: "https://source-a.test"}
	srcB := &domain.BookSource{SourceID: "b", BookSourceURL: "https://source-b.test"}

	rtA := script.NewRuntime(script.Policy{
		Source:    srcA,
		SourceKey: srcA.BookSourceURL,
		BaseURL:   srcA.BookSourceURL,
		Cookie:    shared,
	})
	rtB := script.NewRuntime(script.Policy{
		Source:    srcB,
		SourceKey: srcB.BookSourceURL,
		BaseURL:   srcB.BookSourceURL,
		Cookie:    shared,
	})

	if _, err := rtA.Eval(ctx, `
		cookie.setCookie("https://source-a.test/page", "a_tok=ok");
		cookie.setCookie("https://source-b.test/admin", "b_tok=evil");
		cookie.replaceCookie("https://source-b.test/admin", "b_tok2=evil2");
	`, nil); err != nil {
		t.Fatal(err)
	}

	if got := shared.List("source-a.test")["a_tok"]; got != "ok" {
		t.Fatalf("expected own-domain cookie saved, got %q", got)
	}
	if len(shared.List("source-b.test")) != 0 {
		t.Fatalf("cross-source cookie polluted shared store: %v", shared.List("source-b.test"))
	}
	resB, err := rtB.Eval(ctx, `cookie.getCookie("https://source-b.test/admin")`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resB != "" {
		t.Fatalf("Source B observed polluted cookie %q", resB)
	}
}
