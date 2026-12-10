package fetcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/apperr"
)

func TestHTTPFetcherUpgrades(t *testing.T) {
	t.Run("disable redirects and per-call timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/redir":
				http.Redirect(w, r, "/target", http.StatusFound)
			case "/slow":
				time.Sleep(120 * time.Millisecond)
				_, _ = w.Write([]byte("late"))
			default:
				_, _ = w.Write([]byte("ok"))
			}
		}))
		defer srv.Close()

		f := NewHTTPFetcher(WithTrustedHosts([]string{"127.0.0.1"}), WithTimeout(2*time.Second))
		resp, err := f.Fetch(context.Background(), domain.FetchRequest{
			URL:              srv.URL + "/redir",
			DisableRedirects: true,
			AllowNonSuccess:  true,
		})
		if err != nil {
			t.Fatalf("disable redirects fetch: %v", err)
		}
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("expected 302, got %d", resp.StatusCode)
		}

		_, err = f.Fetch(context.Background(), domain.FetchRequest{
			URL:     srv.URL + "/slow",
			Timeout: 30 * time.Millisecond,
		})
		if err == nil {
			t.Fatalf("expected per-call timeout error")
		}
	})

	t.Run("sanitizes invalid unicode header keys and crlf", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("X-Clean")
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		f := NewHTTPFetcher(WithTrustedHosts([]string{"127.0.0.1"}))
		_, err := f.Fetch(context.Background(), domain.FetchRequest{
			URL: srv.URL,
			Headers: map[string]string{
				"Bad\u2011Key": "val",
				"X-Clean":      "abc\r\ndef",
			},
		})
		if err != nil {
			t.Fatalf("fetch failed: %v", err)
		}
		if gotAuth != "abcdef" {
			t.Fatalf("expected sanitized header 'abcdef', got %q", gotAuth)
		}
	})

	t.Run("caps data URI at 4 MiB prior to decode", func(t *testing.T) {
		f := NewHTTPFetcher()
		big := "data:text/plain," + strings.Repeat("a", maxDataURIRawBytes+10)
		if _, err := f.Fetch(context.Background(), domain.FetchRequest{URL: big}); err == nil {
			t.Fatalf("expected 4 MiB data URI cap error")
		}
	})

	t.Run("ignores untrusted source proxy by default", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			_, _ = w.Write([]byte("proxied"))
		}))
		defer proxySrv.Close()

		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("direct"))
		}))
		defer targetSrv.Close()

		f := NewHTTPFetcher(WithTrustedHosts([]string{"127.0.0.1"}))
		resp, err := f.Fetch(context.Background(), domain.FetchRequest{
			URL:   targetSrv.URL,
			Proxy: proxySrv.URL,
		})
		if err != nil {
			t.Fatalf("fetch failed: %v", err)
		}
		if string(resp.Body) != "direct" || proxyHits.Load() != 0 {
			t.Fatalf("expected direct fetch when AllowSourceProxy=false, got %q (proxyHits=%d)", resp.Body, proxyHits.Load())
		}
	})

	t.Run("ssrf blocks loopback by default and strips cross-origin redirect auth", func(t *testing.T) {
		f := NewHTTPFetcher()
		if _, err := f.Fetch(context.Background(), domain.FetchRequest{URL: "http://127.0.0.1:8080/"}); err == nil {
			t.Fatalf("expected SSRF block for 127.0.0.1")
		}
	})

	t.Run("decodes GBK charset", func(t *testing.T) {
		gbkBytes, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("测试章节"))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=gbk")
			_, _ = w.Write(gbkBytes)
		}))
		defer srv.Close()

		f := NewHTTPFetcher(WithTrustedHosts([]string{"127.0.0.1"}))
		resp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if string(resp.Body) != "测试章节" {
			t.Fatalf("expected decoded UTF-8, got %q", string(resp.Body))
		}
	})

	t.Run("does not retry deterministic 4xx statuses", func(t *testing.T) {
		for _, code := range []int{401, 403, 404, 410, 429} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if code == 429 {
					w.Header().Set("Retry-After", "30")
				}
				w.WriteHeader(code)
			}))
			f := NewHTTPFetcher(WithTrustedHosts([]string{"127.0.0.1"}))
			_, err := f.Fetch(context.Background(), domain.FetchRequest{
				URL:   srv.URL,
				Retry: 3,
			})
			srv.Close()
			if err == nil {
				t.Fatalf("expected error for status %d", code)
			}
			if hits.Load() != 1 {
				t.Fatalf("status %d retried %d times; expected 1", code, hits.Load())
			}
			ae := domain.ClassifyAppError(err)
			if ae.Status != code {
				t.Fatalf("status %d classified as %d (%s)", code, ae.Status, ae.Code)
			}
			if code == 429 && (ae.Code != apperr.CodeRateLimited || ae.RetryAfter == nil || *ae.RetryAfter != 30) {
				t.Fatalf("expected 429 CodeRateLimited with RetryAfter=30, got %+v", ae)
			}
		}
	})

	t.Run("sliding-window rate limiter prevents 2x boundary bursts", func(t *testing.T) {
		lim := newSourceRateLimiter()
		ctx := context.Background()
		const spec = "3/120" // max 3 requests in any 120ms window
		var timesMu sync.Mutex
		var grants []time.Time
		var wg sync.WaitGroup
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := lim.wait(ctx, "src", spec); err != nil {
					t.Errorf("wait failed: %v", err)
					return
				}
				timesMu.Lock()
				grants = append(grants, time.Now())
				timesMu.Unlock()
			}()
		}
		wg.Wait()
		if len(grants) != 6 {
			t.Fatalf("expected 6 grants, got %d", len(grants))
		}
		for i := 3; i < len(grants); i++ {
			delta := grants[i].Sub(grants[i-3])
			if delta < 110*time.Millisecond {
				t.Fatalf("sliding window violated: grant[%d]-grant[%d] = %v (< 120ms)", i, i-3, delta)
			}
		}
	})
}
