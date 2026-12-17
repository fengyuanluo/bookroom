package fetcher

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/ssrfnet"
)

const (
	maxRouteClients = 64
	// maxRetryAfterBackoff caps an upstream Retry-After sleep so a hostile header cannot
	// stall a 16-way chapter import for minutes.
	maxRetryAfterBackoff = 5 * time.Second
)

type routeKey struct {
	boundOrigin      string
	proxy            string
	pinHost          string
	pinIP            string
	disableRedirects bool
	minHeaderTimeout time.Duration
}

type routeEntry struct {
	key       routeKey
	client    *http.Client
	transport *http.Transport
	guard     *ssrfnet.Guard
}

// HTTPFetcher executes Legado HTTP requests backed by platform/ssrfnet, bounded route/cookie LRUs,
// per-source rate limiting, RFC 7230 header sanitization, and charset decoding.
type HTTPFetcher struct {
	timeout          time.Duration
	maxRedirects     int
	defaultUserAgent string
	maxBodyBytes     int64
	allowPrivate     bool
	allowLoopback    bool
	trustedHosts     []string
	defaultProxyURL  string
	allowSourceProxy bool
	allowSourceDNSIP bool
	cookies          *CookieManager
	rateLimiter      *sourceRateLimiter

	mu          sync.Mutex
	routeOrder  *list.List
	routeLookup map[routeKey]*list.Element
}

// Option configures HTTPFetcher.
type Option func(*HTTPFetcher)

func NewHTTPFetcher(opts ...Option) *HTTPFetcher {
	f := &HTTPFetcher{
		timeout:          30 * time.Second,
		maxRedirects:     5,
		defaultUserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
		maxBodyBytes:     10 * 1024 * 1024,
		rateLimiter:      newSourceRateLimiter(),
		routeOrder:       list.New(),
		routeLookup:      make(map[routeKey]*list.Element),
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

func WithTimeout(timeout time.Duration) Option {
	return func(f *HTTPFetcher) { f.timeout = timeout }
}

func WithMaxBodyBytes(max int64) Option {
	return func(f *HTTPFetcher) { f.maxBodyBytes = max }
}

func WithAllowPrivateNetwork(allow bool) Option {
	return func(f *HTTPFetcher) { f.allowPrivate = allow }
}

func WithAllowLoopbackForTest(allow bool) Option {
	return func(f *HTTPFetcher) { f.allowLoopback = allow }
}

func WithTrustedHosts(hosts []string) Option {
	return func(f *HTTPFetcher) { f.trustedHosts = append([]string(nil), hosts...) }
}

// Fetch performs a complete HTTP or data: URI request and returns the decoded response.
func (f *HTTPFetcher) Fetch(ctx context.Context, req domain.FetchRequest) (*domain.FetchResponse, error) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.URL)), "data:") {
		started := time.Now()
		body, err := decodeDataURI(req.URL)
		if err != nil {
			return nil, err
		}
		limit := f.maxBodyBytes
		if req.MaxBodyBytes > 0 {
			limit = req.MaxBodyBytes
		}
		if limit > 0 && int64(len(body)) > limit {
			return nil, errResponseTooLarge
		}
		if req.EncodeBodyAsHex {
			body = []byte(hex.EncodeToString(body))
		}
		return &domain.FetchResponse{
			StatusCode: 200,
			Headers:    domain.Headers{},
			Body:       body,
			URL:        req.URL,
			CallTimeMS: max(1, time.Since(started).Milliseconds()),
		}, nil
	}
	if !req.AllowNonSuccess {
		if feat, ok := domain.DetectBrowserFeatureInText(req.URL); ok {
			return nil, domain.NewUnsupportedBrowserError(feat)
		}
	}
	if !req.SkipRateLimit && f.rateLimiter != nil {
		if err := f.rateLimiter.wait(ctx, req.SourceKey, req.ConcurrentRate); err != nil {
			return nil, err
		}
	}
	route, err := f.routeFor(req)
	if err != nil {
		return nil, err
	}
	retryCount := min(max(req.Retry, 0), maxRequestRetries)
	attempts := retryCount + 1
	totalTimeout := req.Timeout
	if totalTimeout <= 0 {
		totalTimeout = f.timeout
	}
	if totalTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, totalTimeout)
		defer cancel()
	}
	var lastResp *domain.FetchResponse
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !req.SkipRateLimit && f.rateLimiter != nil {
				if err := f.rateLimiter.wait(ctx, req.SourceKey, req.ConcurrentRate); err != nil {
					return nil, err
				}
			}
			base := min(time.Duration(100)*time.Millisecond<<(attempt-1), 2*time.Second)
			backoff := base/2 + rand.N(base/2+1)
			// An upstream Retry-After wins over jittered backoff, but never stalls an import.
			if ra := retryAfterDelay(lastErr); ra > backoff {
				backoff = min(ra, maxRetryAfter)
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		resp, err := f.fetchOnce(ctx, route, req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || !retryable(req, err) {
				return nil, err
			}
			continue
		}
		lastResp = resp
		lastErr = nil
		if req.AllowNonSuccess || (req.AllowNotModified && resp.StatusCode == http.StatusNotModified) || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
			// Trusted sources set AllowNonSuccess to decode problem+json bodies, which otherwise
			// bypasses status classification. Transient statuses still get the retry budget.
			if attempt < attempts-1 && req.Retry > 0 && transientStatus(req, resp.StatusCode) {
				lastErr = &domain.UpstreamStatusError{
					StatusCode: resp.StatusCode,
					RetryAfter: parseRetryAfterSeconds(resp.Headers.Get("Retry-After")),
				}
				continue
			}
			return resp, nil
		}
	}
	if lastResp != nil {
		return lastResp, nil
	}
	return nil, lastErr
}

const (
	maxRequestRetries = 5
	maxRetryAfter     = 10 * time.Second
)

func retryAfterDelay(err error) time.Duration {
	if err == nil {
		return 0
	}
	var statusErr *domain.UpstreamStatusError
	if errors.As(err, &statusErr) && statusErr.RetryAfter > 0 {
		delay := time.Duration(statusErr.RetryAfter) * time.Second
		if delay > maxRetryAfter {
			delay = maxRetryAfter
		}
		return delay
	}
	return 0
}

func (f *HTTPFetcher) fetchOnce(ctx context.Context, route *routeEntry, req domain.FetchRequest) (*domain.FetchResponse, error) {
	started := time.Now()
	effectiveTimeout := f.timeout
	if req.Timeout > 0 {
		effectiveTimeout = req.Timeout
	}
	if effectiveTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, effectiveTimeout)
		defer cancel()
	}

	httpReq, err := f.buildHTTPRequest(ctx, route.guard, req)
	if err != nil {
		return nil, err
	}
	resp, err := route.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, ssrfnet.ErrCredentialedDowngrade) {
			return nil, fmt.Errorf("%w: %v", domain.ErrFetchBlocked, err)
		}
		return nil, &errRequestSent{underlying: err}
	}
	defer resp.Body.Close()

	bodyLimit := f.maxBodyBytes
	if req.MaxBodyBytes > 0 {
		bodyLimit = req.MaxBodyBytes
	}
	// F-04: reserve global body budget before reading/decoding so
	// concurrent fetches cannot collectively exceed it. Avoid reserving the
	// full 10 MiB limit for tiny responses when Content-Length is known,
	// and use a modest opening reservation for chunked bodies.
	initialReservation := KnownBodyReservationSize(bodyLimit, resp.ContentLength)
	res, err := sharedBodyBudget.AcquireReservation(ctx, initialReservation)
	if err != nil {
		return nil, err
	}
	defer res.Release()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(rawBody)) > bodyLimit {
		return nil, errResponseTooLarge
	}
	if err := res.Resize(ctx, int64(len(rawBody))); err != nil {
		return nil, err
	}

	respBody := rawBody
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") || hasGzipMagic(rawBody) {
		// Gzip can expand up to bodyLimit; reserve that bound before decoding
		// so concurrent decompression stays within the global budget.
		if err := res.Resize(ctx, bodyLimit); err != nil {
			return nil, err
		}
		decoded, err := decodeGzipBounded(rawBody, bodyLimit)
		if err != nil {
			return nil, err
		}
		respBody = decoded
	}
	// Keep the reservation sized to the decoded body during charset decode.
	if int64(len(respBody)) > bodyLimit {
		return nil, errResponseTooLarge
	}
	if err := res.Resize(ctx, int64(len(respBody))); err != nil {
		return nil, err
	}

	if !req.EncodeBodyAsHex {
		if decoded, err := decodeTextResponseBody(respBody, resp.Header.Get("Content-Type"), bodyLimit); err != nil {
			if errors.Is(err, errResponseTooLarge) {
				return nil, err
			}
			slog.WarnContext(ctx, "charset decode failed, falling back to raw body", "error", err)
		} else {
			respBody = decoded
		}
	} else {
		respBody = []byte(hex.EncodeToString(respBody))
	}
	if err := res.Resize(ctx, int64(len(respBody))); err != nil {
		return nil, err
	}

	if !req.AllowNonSuccess && !(req.AllowNotModified && resp.StatusCode == http.StatusNotModified) {
		if kind, detail, ok := domain.DetectChallengeResponse(resp.StatusCode, respBody); ok {
			return nil, domain.NewChallengeError(kind, detail)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &domain.UpstreamStatusError{
				StatusCode: resp.StatusCode,
				RetryAfter: parseRetryAfterSeconds(resp.Header.Get("Retry-After")),
			}
		}
	}

	finalURL := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if req.UseCookieJar && f.cookies != nil {
		if err := f.cookies.Save(ctx, finalURL, resp.Header); err != nil {
			return nil, err
		}
	}
	callTime := time.Since(started).Milliseconds()
	if callTime <= 0 {
		callTime = 1
	}
	var errMsg string
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg = fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return &domain.FetchResponse{
		StatusCode: resp.StatusCode,
		Headers:    domain.Headers(resp.Header),
		Body:       respBody,
		URL:        finalURL,
		CallTimeMS: callTime,
		Error:      errMsg,
	}, nil
}

func (f *HTTPFetcher) buildHTTPRequest(ctx context.Context, guard *ssrfnet.Guard, req domain.FetchRequest) (*http.Request, error) {
	cleanURL := strings.TrimFunc(req.URL, func(r rune) bool { return r <= ' ' })
	parsed, err := guard.ValidateURL(cleanURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrFetchBlocked, err)
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	targetURL := parsed.String()
	if len(req.Query) > 0 {
		parsed.RawQuery = mergeQuery(parsed.Query(), req.Query)
		targetURL = parsed.String()
	}
	var body io.Reader
	if len(req.Body) > 0 && method != http.MethodGet && method != http.MethodHead {
		body = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	for key, value := range req.Headers {
		if !validHeaderToken(key) {
			slog.WarnContext(ctx, "dropping invalid RFC 7230 header name", "header", key)
			continue
		}
		httpReq.Header.Set(key, stripHeaderCRLF(value))
	}
	if req.UseCookieJar && f.cookies != nil {
		cookie, err := f.cookies.Load(ctx, targetURL, httpReq.Header.Get("Cookie"))
		if err != nil {
			return nil, err
		}
		if cookie != "" {
			httpReq.Header.Set("Cookie", cookie)
		}
	}
	if req.RequestWithoutUA {
		httpReq.Header["User-Agent"] = []string{""}
	} else if f.defaultUserAgent != "" && httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", f.defaultUserAgent)
	}
	if httpReq.Header.Get("Accept") == "" {
		httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	}
	if httpReq.Header.Get("Accept-Language") == "" {
		httpReq.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	}
	if httpReq.Header.Get("Accept-Encoding") == "" {
		httpReq.Header.Set("Accept-Encoding", "gzip")
	}
	return httpReq, nil
}

func decodeGzipBounded(data []byte, maxBytes int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return data, nil
	}
	out, err := io.ReadAll(io.LimitReader(gr, maxBytes+1))
	_ = gr.Close()
	if err != nil && int64(len(out)) <= maxBytes {
		return nil, err
	}
	if int64(len(out)) > maxBytes {
		return nil, errResponseTooLarge
	}
	return out, nil
}

func parseRetryAfterSeconds(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs > 0 {
			return secs
		}
		return 0
	}
	if t, err := http.ParseTime(raw); err == nil {
		if secs := int(time.Until(t).Seconds()); secs > 0 {
			return secs
		}
	}
	return 0
}
