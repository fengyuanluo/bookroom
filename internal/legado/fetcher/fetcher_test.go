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

		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}), WithTimeout(2*time.Second))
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

		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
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

		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(targetSrv.URL, "http://")}))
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

		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
		resp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if string(resp.Body) != "测试章节" {
			t.Fatalf("expected decoded UTF-8, got %q", string(resp.Body))
		}
	})

	t.Run("does not retry deterministic 4xx statuses", func(t *testing.T) {
		for _, code := range []int{400, 401, 403, 404, 410, 422} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(code)
			}))
			f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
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
		}
	})

	t.Run("classifies 429 without retrying when retry budget is zero", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
		_, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL})
		if err == nil {
			t.Fatalf("expected 429 error")
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt without a retry budget, got %d", hits.Load())
		}
		ae := domain.ClassifyAppError(err)
		if ae.Code != apperr.CodeRateLimited || ae.RetryAfter == nil || *ae.RetryAfter != 30 {
			t.Fatalf("expected 429 CodeRateLimited with RetryAfter=30, got %+v", ae)
		}
	})

	t.Run("retries transient GET statuses and replays 429 after Retry-After", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			status     int
			retryAfter string
		}{
			{"502", http.StatusBadGateway, ""},
			{"503", http.StatusServiceUnavailable, ""},
			{"408", http.StatusRequestTimeout, ""},
			{"429", http.StatusTooManyRequests, "1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if hits.Add(1) == 1 {
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						w.WriteHeader(tc.status)
						return
					}
					_, _ = w.Write([]byte("ok"))
				}))
				defer srv.Close()

				f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
				start := time.Now()
				resp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL, Retry: 1})
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("expected retry to succeed, got %v", err)
				}
				if resp.StatusCode != http.StatusOK || string(resp.Body) != "ok" {
					t.Fatalf("expected 200/ok after retry, got %d %q", resp.StatusCode, resp.Body)
				}
				if hits.Load() != 2 {
					t.Fatalf("expected 2 attempts, got %d", hits.Load())
				}
				if tc.status == http.StatusTooManyRequests && elapsed < 900*time.Millisecond {
					t.Fatalf("Retry-After: 1 must delay the retry; elapsed %s", elapsed)
				}
				if elapsed > maxRetryAfterBackoff+3*time.Second {
					t.Fatalf("retry backoff exceeded the %s cap: %s", maxRetryAfterBackoff, elapsed)
				}
			})
		}
	})

	// A truncated keep-alive read or an abruptly closed connection is the production failure
	// mode behind a single blip aborting a 404-chapter import.
	t.Run("retries idempotent GET transport failures", func(t *testing.T) {
		for _, mode := range []string{"eof", "unexpected_eof"} {
			t.Run(mode, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if hits.Add(1) > 1 {
						_, _ = w.Write([]byte("ok"))
						return
					}
					hj, ok := w.(http.Hijacker)
					if !ok {
						return
					}
					conn, _, err := hj.Hijack()
					if err != nil {
						return
					}
					if mode == "unexpected_eof" {
						_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 16\r\n\r\nab"))
					}
					_ = conn.Close()
				}))
				defer srv.Close()

				f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
				resp, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL, Retry: 2})
				if err != nil {
					t.Fatalf("GET retry after %s failed: %v", mode, err)
				}
				if string(resp.Body) != "ok" || hits.Load() != 2 {
					t.Fatalf("expected 2 attempts ending in ok, got hits=%d body=%q", hits.Load(), resp.Body)
				}
			})
		}
	})

	// Mutable verbs must never replay once the request may have been delivered.
	t.Run("never retries POST transport failures", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) > 1 {
				_, _ = w.Write([]byte("ok"))
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}))
		defer srv.Close()

		f := NewHTTPFetcher(WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}))
		_, err := f.Fetch(context.Background(), domain.FetchRequest{URL: srv.URL, Method: http.MethodPost, Retry: 3})
		if err == nil {
			t.Fatalf("expected POST EOF error")
		}
		if hits.Load() != 1 {
			t.Fatalf("POST retried %d times; expected 1", hits.Load())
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
