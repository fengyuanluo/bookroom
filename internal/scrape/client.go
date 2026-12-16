package scrape

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/time/rate"

	"bookroom/internal/netutil"
)

const (
	// MaxBodyBytes caps upstream response reads to avoid unbounded memory allocation.
	MaxBodyBytes = 16 << 20
	// DefaultTimeout is the default HTTP request timeout for metadata providers (strictly below perProviderSearch).
	DefaultTimeout = 7 * time.Second
	// maxPause caps any provider cooldown/Retry-After pause window.
	maxPause = 6 * time.Hour
	// unreachablePause is how long a repeatedly unreachable host is paused.
	unreachablePause = 10 * time.Minute
	// maxTransportRetries caps automatic retries for transient GET/HEAD transport failures.
	maxTransportRetries = 2
	// transportPauseThreshold is consecutive non-SSRF transport failures required before pausing.
	transportPauseThreshold = 3
	// maxErrorSnippetLen caps error message snippets extracted from upstream responses.
	maxErrorSnippetLen = 240
	// maxSecrets bounds the per-client redaction list so repeated OAuth token refreshes never grow it without limit.
	maxSecrets = 64
)

var crossOriginStrippedHeaders = []string{"X-Goog-Api-Key", "Authorization", "Cookie", "Referer"}

var (
	sensitiveQueryRe  = regexp.MustCompile(`(?i)([?&](?:api_?key|key|token|secret|access_token|app_key|app_secret|password|client_secret)=)([^&\s"'\)]+)`)
	sensitiveBearerRe = regexp.MustCompile(`(?i)(Bearer\s+)([A-Za-z0-9._\-~+/]+=*)`)
)

// RedactString strips explicit secrets, Bearer tokens, and sensitive URL query parameters from s.
func RedactString(s string, secrets ...string) string {
	if s == "" {
		return ""
	}
	// Replace longer secrets first so shorter substrings do not partially corrupt longer secrets.
	filtered := make([]string, 0, len(secrets))
	for _, sec := range secrets {
		if sec != "" {
			filtered = append(filtered, sec)
		}
	}
	slices.SortFunc(filtered, func(a, b string) int {
		if len(b) != len(a) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	for _, sec := range filtered {
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	s = sensitiveQueryRe.ReplaceAllString(s, "${1}REDACTED")
	s = sensitiveBearerRe.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

// RedactError removes secrets and sensitive URL parameters from err while preserving typed scrape errors.
func RedactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var pe *PauseError
	if errors.As(err, &pe) {
		cp := *pe
		cp.Reason = RedactString(cp.Reason, secrets...)
		return &cp
	}
	var ae *AuthError
	if errors.As(err, &ae) {
		cp := *ae
		cp.Message = RedactString(cp.Message, secrets...)
		cp.Err = RedactError(cp.Err, secrets...)
		return &cp
	}
	var abe *AntiBotError
	if errors.As(err, &abe) {
		cp := *abe
		cp.Reason = RedactString(cp.Reason, secrets...)
		cp.Err = RedactError(cp.Err, secrets...)
		return &cp
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		cp := *ue
		cp.Message = RedactString(cp.Message, secrets...)
		cp.Err = RedactError(cp.Err, secrets...)
		return &cp
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cp := *urlErr
		cp.URL = RedactString(cp.URL, secrets...)
		cp.Err = RedactError(cp.Err, secrets...)
		return &cp
	}
	orig := err.Error()
	redacted := RedactString(orig, secrets...)
	if redacted == orig {
		return err
	}
	return errors.New(redacted)
}

// HTTPClient is a rate-limited, error-classifying HTTP fetcher shared by metadata providers.
type HTTPClient struct {
	id            string
	http          *http.Client
	limiter       *rate.Limiter
	ua            string
	quota         func(*http.Response) time.Time
	secrets       []string
	pinnedSecrets int

	mu             sync.Mutex
	until          time.Time
	consecFailures int
}

// NewHTTPClient creates a shared rate-limited, SSRF-hardened HTTP client for provider id.
func NewHTTPClient(id string, perSecond float64, ua string, secrets ...string) *HTTPClient {
	if perSecond <= 0 {
		perSecond = 1
	}
	if ua == "" {
		ua = "BookRoom (self-hosted library server)"
	}
	c := &HTTPClient{
		id:      id,
		http:    newSafeHTTPClient(DefaultTimeout),
		limiter: rate.NewLimiter(rate.Limit(perSecond), limiterBurst(perSecond)),
		ua:      ua,
	}
	c.SetSecrets(secrets...)
	return c
}

// limiterBurst allows a small burst so multi-call logical operations
// (search + detail + authors) are not serialised at 1 token per interval
// (F-37); the sustained rate is unchanged.
func limiterBurst(perSecond float64) int {
	if perSecond >= 1 {
		return 3
	}
	return 2
}

// sharedSafeTransport is the single SSRF-guarded transport for all metadata
// providers and cover downloads (F-39): one connection pool instead of one
// per provider, HTTP/2 attempted, bounded per-host concurrency. The guard
// dial control is identical for every user of this transport, so sharing it
// does not weaken the trusted/untrusted separation (all scrape traffic is
// untrusted).
var sharedSafeTransport = func() *http.Transport {
	guard := netutil.MustGuard(netutil.Policy{})
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, Control: guard.DialControl}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   4,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       90 * time.Second,
	}
}()

func newSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	guard := netutil.MustGuard(netutil.Policy{})
	return &http.Client{
		Timeout:   timeout,
		Transport: sharedSafeTransport,
		CheckRedirect: netutil.RedirectPolicy{
			MaxRedirects:               5,
			BlockCredentialedDowngrade: true,
			ValidateURL:                guard.ValidateURL,
			StripHeadersOnCrossOrigin:  crossOriginStrippedHeaders,
		}.CheckFunc(),
	}
}

type probeContextKey struct{}

// WithProbe marks ctx as a diagnostic probe: the client still respects the
// live limiter and pause window, but probe outcomes never mutate pause or
// consecutive-failure state (F-38).
func WithProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeContextKey{}, true)
}

func isProbe(ctx context.Context) bool {
	v, _ := ctx.Value(probeContextKey{}).(bool)
	return v
}

// adoptStateFrom copies limiter debt, pause window, failure count, dynamic
// secrets and the underlying http client from old into c, preserving c's
// identity (providers hold the same *HTTPClient in two fields). The limiter
// is retuned to perSecond without resetting its tokens (F-38).
func (c *HTTPClient) adoptStateFrom(old *HTTPClient, perSecond float64) {
	if old == nil || old == c {
		return
	}
	old.mu.Lock()
	limiter, until, failures := old.limiter, old.until, old.consecFailures
	oldSecrets := slices.Clone(old.secrets)
	oldHTTP, oldQuota := old.http, old.quota
	old.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if limiter != nil {
		c.limiter = limiter
		if perSecond > 0 {
			limiter.SetLimit(rate.Limit(perSecond))
			limiter.SetBurst(limiterBurst(perSecond))
		}
	}
	c.until = until
	c.consecFailures = failures
	if oldHTTP != nil {
		c.http = oldHTTP
	}
	if c.quota == nil {
		c.quota = oldQuota
	}
	// Keep new pinned secrets first, then carry over dynamic ones (OAuth).
	merged := slices.Clone(c.secrets[:min(c.pinnedSecrets, len(c.secrets))])
	for _, sec := range oldSecrets {
		if !slices.Contains(merged, sec) {
			merged = append(merged, sec)
		}
	}
	if len(merged) > maxSecrets {
		merged = append(merged[:c.pinnedSecrets], merged[len(merged)-(maxSecrets-c.pinnedSecrets):]...)
	}
	c.secrets = merged
}

// CloseIdleConnections closes idle connections unless the transport is the
// shared pool (closing that would punish every other provider).
func (c *HTTPClient) CloseIdleConnections() {
	c.mu.Lock()
	hc := c.http
	c.mu.Unlock()
	if hc == nil {
		return
	}
	if tr, ok := hc.Transport.(*http.Transport); ok && tr != sharedSafeTransport {
		tr.CloseIdleConnections()
	}
}

// defaultRedirectChecker validates scheme/port-only redirects for injected test clients that have no
// dial-time guard, while still blocking credentialed https->http downgrades and stripping cross-origin secrets.
func defaultRedirectChecker() func(*http.Request, []*http.Request) error {
	return netutil.RedirectPolicy{
		MaxRedirects:               5,
		BlockCredentialedDowngrade: true,
		ValidateURL:                netutil.ValidHTTPURL,
		StripHeadersOnCrossOrigin:  crossOriginStrippedHeaders,
	}.CheckFunc()
}

func validHTTPURL(u *url.URL) bool {
	return netutil.ValidHTTPURL(u) == nil
}

// SetHTTPClient overrides the underlying *http.Client (intended for httptest tests).
func (c *HTTPClient) SetHTTPClient(hc *http.Client) {
	if hc == nil {
		return
	}
	cp := *hc
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = defaultRedirectChecker()
	}
	c.mu.Lock()
	if cp.Timeout <= 0 && c.http != nil && c.http.Timeout > 0 {
		cp.Timeout = c.http.Timeout
	}
	c.http = &cp
	c.mu.Unlock()
}

// SetTimeout updates the HTTP client timeout.
func (c *HTTPClient) SetTimeout(d time.Duration) {
	if d > 0 {
		c.mu.Lock()
		cp := *c.http
		cp.Timeout = d
		c.http = &cp
		c.mu.Unlock()
	}
}

// SetRateLimit updates the client's request-per-second rate limiter.
func (c *HTTPClient) SetRateLimit(perSecond float64) {
	if perSecond <= 0 {
		return
	}
	c.mu.Lock()
	if c.limiter == nil {
		c.limiter = rate.NewLimiter(rate.Limit(perSecond), limiterBurst(perSecond))
	} else {
		// Retune in place: replacing the limiter would forgive token debt
		// on every config update (F-38).
		c.limiter.SetLimit(rate.Limit(perSecond))
		c.limiter.SetBurst(limiterBurst(perSecond))
	}
	c.mu.Unlock()
}

// SetUserAgent updates the default User-Agent header.
func (c *HTTPClient) SetUserAgent(ua string) {
	if ua != "" {
		c.mu.Lock()
		c.ua = ua
		c.mu.Unlock()
	}
}

// SetQuotaFunc registers an optional response inspector that returns a pause timestamp when
// remaining upstream quota reaches a low-water mark.
func (c *HTTPClient) SetQuotaFunc(fn func(*http.Response) time.Time) {
	c.mu.Lock()
	c.quota = fn
	c.mu.Unlock()
}

// SetSecrets registers secret strings to be stripped from any error messages returned by this client.
func (c *HTTPClient) SetSecrets(secrets ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, min(len(secrets), maxSecrets))
	for _, s := range secrets {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) > maxSecrets {
		out = out[len(out)-maxSecrets:]
	}
	c.secrets = out
	c.pinnedSecrets = len(out)
}

// AddSecret appends secret strings (e.g. a runtime OAuth token) to the client's redaction list.
func (c *HTTPClient) AddSecret(secrets ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, secret := range secrets {
		if secret == "" || slices.Contains(c.secrets, secret) {
			continue
		}
		if len(c.secrets) >= maxSecrets {
			// Preserve configured static credentials and evict the oldest dynamic secret (e.g. rotated OAuth token).
			drop := 0
			if c.pinnedSecrets > 0 && c.pinnedSecrets < len(c.secrets) {
				drop = c.pinnedSecrets
			}
			c.secrets = append(c.secrets[:drop], c.secrets[drop+1:]...)
		}
		c.secrets = append(c.secrets, secret)
	}
}

// snapshotPauseState captures the in-memory pause/failure window so diagnostic probes can restore it.
func (c *HTTPClient) snapshotPauseState() func() {
	c.mu.Lock()
	until := c.until
	failures := c.consecFailures
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.until = until
		c.consecFailures = failures
		c.mu.Unlock()
	}
}

// ResetPause clears the in-memory pause window and consecutive transport failure counter.
func (c *HTTPClient) ResetPause() {
	c.mu.Lock()
	c.until = time.Time{}
	c.consecFailures = 0
	c.mu.Unlock()
}

func (c *HTTPClient) snapshotConfig() (*http.Client, *rate.Limiter, string, func(*http.Response) time.Time, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	secs := make([]string, len(c.secrets))
	copy(secs, c.secrets)
	return c.http, c.limiter, c.ua, c.quota, secs
}

// drainAndClose reads up to snippetLimit bytes for an error snippet, then
// drains a bounded remainder so the connection can be reused (F-39).
func drainAndClose(resp *http.Response, snippetLimit int64) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, snippetLimit))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return body
}

func (c *HTTPClient) pausedUntilTime() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.until
}

// Do executes req with rate limiting, pause short-circuiting, transient GET retries, secret redaction, and error classification.
func (c *HTTPClient) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	if req == nil || !validHTTPURL(req.URL) {
		return nil, fmt.Errorf("%s: invalid request URL", c.id)
	}
	probe := isProbe(ctx)
	if until := c.pausedUntilTime(); time.Now().Before(until) {
		return nil, &PauseError{Provider: c.id, RetryAt: until}
	}

	httpClient, limiter, ua, quotaFn, secrets := c.snapshotConfig()
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", ua)
	}

	maxRetries := 0
	if (req.Method == http.MethodGet || req.Method == http.MethodHead) && req.Body == nil {
		maxRetries = maxTransportRetries
	}

	var resp *http.Response
	var err error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoff := jitteredDuration(50*time.Millisecond<<(attempt-1), 0.25)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, RedactError(ctx.Err(), secrets...)
			case <-timer.C:
			}
		}
		// Every attempt, including retries, pays a limiter token, and the
		// pause window is rechecked after waiting: a pause that began while
		// queued must not let the request through (F-39).
		if until := c.pausedUntilTime(); time.Now().Before(until) {
			return nil, &PauseError{Provider: c.id, RetryAt: until}
		}
		if err := limiter.Wait(ctx); err != nil {
			return nil, RedactError(err, secrets...)
		}
		if until := c.pausedUntilTime(); time.Now().Before(until) {
			return nil, &PauseError{Provider: c.id, RetryAt: until}
		}
		resp, err = httpClient.Do(req.WithContext(ctx))
		if err == nil {
			break
		}
		if ctx.Err() != nil || !isRetryableTransportError(err) {
			break
		}
	}

	if err != nil {
		if ctx.Err() != nil {
			return nil, RedactError(ctx.Err(), secrets...)
		}
		reason := "unreachable (" + normalizeErrorSummary(RedactString(err.Error(), secrets...), maxErrorSnippetLen) + ")"
		if isSSRFError(err) {
			pauseDur := clampPauseDuration(jitteredDuration(unreachablePause, 0.1))
			until := time.Now().Add(pauseDur)
			if !probe {
				c.mu.Lock()
				if until.After(c.until) {
					c.until = until
				}
				c.mu.Unlock()
			}
			return nil, &PauseError{
				Provider: c.id,
				RetryAt:  until,
				Reason:   reason,
			}
		}
		var pausedUntil time.Time
		if !probe {
			c.mu.Lock()
			c.consecFailures++
			failures := c.consecFailures
			if failures >= transportPauseThreshold {
				base := time.Minute << min(failures-transportPauseThreshold, 6)
				pauseDur := clampPauseDuration(jitteredDuration(base, 0.2))
				pausedUntil = time.Now().Add(pauseDur)
				if pausedUntil.After(c.until) {
					c.until = pausedUntil
				}
			}
			c.mu.Unlock()
		}
		if !pausedUntil.IsZero() {
			return nil, &PauseError{
				Provider: c.id,
				RetryAt:  pausedUntil,
				Reason:   reason,
			}
		}
		return nil, RedactError(err, secrets...)
	}

	if !probe {
		c.mu.Lock()
		c.consecFailures = 0
		c.mu.Unlock()
	}

	if resp.StatusCode == http.StatusUnauthorized {
		body := drainAndClose(resp, 512)
		return nil, &AuthError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Message:    normalizeErrorSummary(RedactString(string(body), secrets...), maxErrorSnippetLen),
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryHdr := resp.Header.Get("Retry-After")
		drainAndClose(resp, 0)
		d := retryAfter(retryHdr, time.Hour)
		d = clampPauseDuration(addPositiveJitter(d, 0.1))
		until := time.Now().Add(d)
		if !probe {
			c.mu.Lock()
			if until.After(c.until) {
				c.until = until
			}
			c.mu.Unlock()
		}
		return nil, &PauseError{Provider: c.id, RetryAt: until, StatusCode: resp.StatusCode}
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTeapot {
		body := drainAndClose(resp, 4096)
		snippet := normalizeErrorSummary(RedactString(string(body), secrets...), maxErrorSnippetLen)
		lower := strings.ToLower(snippet)
		if strings.Contains(lower, "dailylimitexceeded") ||
			strings.Contains(lower, "ratelimitexceeded") ||
			strings.Contains(lower, "userratelimitexceeded") {
			d := retryAfter(resp.Header.Get("Retry-After"), time.Hour)
			d = clampPauseDuration(addPositiveJitter(d, 0.1))
			until := time.Now().Add(d)
			if !probe {
				c.mu.Lock()
				if until.After(c.until) {
					c.until = until
				}
				c.mu.Unlock()
			}
			return nil, &PauseError{
				Provider:   c.id,
				RetryAt:    until,
				Reason:     snippet,
				StatusCode: resp.StatusCode,
			}
		}
		if strings.Contains(lower, "invalid_token") ||
			strings.Contains(lower, "invalid token") ||
			strings.Contains(lower, "api key not valid") ||
			strings.Contains(lower, "invalid api key") ||
			strings.Contains(lower, "api_key_invalid") {
			return nil, &AuthError{
				Provider:   c.id,
				StatusCode: resp.StatusCode,
				Message:    snippet,
			}
		}
		return nil, &AntiBotError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Reason:     snippet,
		}
	}

	if quotaFn != nil && resp.StatusCode < 300 && !probe {
		if t := clampRetryAt(time.Now(), quotaFn(resp)); !t.IsZero() {
			c.mu.Lock()
			if t.After(c.until) {
				c.until = t
			}
			c.mu.Unlock()
		}
	}

	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp, 0)
		return nil, ErrNotFound
	}

	if resp.StatusCode >= 300 {
		body := drainAndClose(resp, 512)
		return nil, &UpstreamError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Message:    normalizeErrorSummary(RedactString(string(body), secrets...), maxErrorSnippetLen),
		}
	}
	return resp, nil
}

// GetJSON issues a GET request and decodes the JSON response into v.
func (c *HTTPClient) GetJSON(ctx context.Context, rawURL string, header http.Header, v any) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return RedactError(err, c.secretsSnapshot()...)
	}
	copyHeaders(req.Header, header)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	return c.DecodeJSON(ctx, req, v)
}

// PostJSON issues a POST request with JSON body (or raw []byte/string if already encoded) and decodes JSON into v.
func (c *HTTPClient) PostJSON(ctx context.Context, rawURL string, header http.Header, body any, v any) error {
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	case string:
		r = strings.NewReader(b)
	default:
		enc, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(enc)
	}
	req, err := http.NewRequest(http.MethodPost, rawURL, r)
	if err != nil {
		return RedactError(err, c.secretsSnapshot()...)
	}
	copyHeaders(req.Header, header)
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	return c.DecodeJSON(ctx, req, v)
}

// GetXML issues a GET request and decodes the XML response into v.
func (c *HTTPClient) GetXML(ctx context.Context, rawURL string, header http.Header, v any) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return RedactError(err, c.secretsSnapshot()...)
	}
	copyHeaders(req.Header, header)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/xml, text/xml")
	}
	return c.DecodeXML(ctx, req, v)
}

// GetHTML issues a GET request, checks for anti-bot challenge pages, and parses HTML with goquery.
func (c *HTTPClient) GetHTML(ctx context.Context, rawURL string, header http.Header) (*goquery.Document, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, RedactError(err, c.secretsSnapshot()...)
	}
	copyHeaders(req.Header, header)
	resp, err := c.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// HTML is parsed from a bounded prefix: truncating an oversized page at
	// MaxBodyBytes is safe and keeps the useful head, unlike JSON/bytes
	// where silent truncation corrupts the payload.
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
	if err != nil {
		return nil, RedactError(err, c.secretsSnapshot()...)
	}
	if marker := DetectAntiBotHTML(body); marker != "" {
		return nil, &AntiBotError{Provider: c.id, StatusCode: resp.StatusCode, Reason: marker}
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: decode html: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	return doc, nil
}

// GetBytes issues a GET request and returns up to MaxBodyBytes of the response body.
func (c *HTTPClient) GetBytes(ctx context.Context, rawURL string, header http.Header, accept string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, RedactError(err, c.secretsSnapshot()...)
	}
	copyHeaders(req.Header, header)
	if accept != "" && req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Bounded-prefix semantics (HTML pages): callers that need an exact
	// payload use DecodeJSON/DecodeXML, which reject overflow, and cover
	// downloads enforce their own strict cap.
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
	if err != nil {
		return nil, RedactError(err, c.secretsSnapshot()...)
	}
	return b, nil
}

// DecodeJSON executes req and decodes its JSON response body into v.
func (c *HTTPClient) DecodeJSON(ctx context.Context, req *http.Request, v any) error {
	resp, err := c.Do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBodyCapped(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%s: decode: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	return nil
}

// DecodeXML executes req and decodes its XML response body into v.
func (c *HTTPClient) DecodeXML(ctx context.Context, req *http.Request, v any) error {
	resp, err := c.Do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBodyCapped(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	if err := xml.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%s: decode xml: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	return nil
}

// readBodyCapped reads at most MaxBodyBytes and reports overflow instead of
// silently truncating (F-39).
func readBodyCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxBodyBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", MaxBodyBytes)
	}
	return b, nil
}

// DetectAntiBotHTML inspects an HTML body for well-known anti-bot/CAPTCHA interstitial markers.
func DetectAntiBotHTML(body []byte) string {
	// Limit scan to the first 32 KiB where challenge pages live.
	sample := body
	if len(sample) > 32*1024 {
		sample = sample[:32*1024]
	}
	lower := strings.ToLower(string(sample))
	markers := []struct {
		needle string
		label  string
	}{
		{"sec.douban.com", "douban anti-bot challenge"},
		{"cf-browser-verification", "cloudflare challenge"},
		{"challenges.cloudflare.com", "cloudflare turnstile"},
		{"<title>just a moment...</title>", "cloudflare interstitial"},
		{"verify you are human", "human verification challenge"},
		{"g-recaptcha", "reCAPTCHA challenge"},
		{"h-captcha", "hCaptcha challenge"},
	}
	for _, m := range markers {
		if strings.Contains(lower, m.needle) {
			return m.label
		}
	}
	return ""
}

func (c *HTTPClient) secretsSnapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.secrets))
	copy(out, c.secrets)
	return out
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		dst[k] = append([]string(nil), vs...)
	}
}

func isSSRFError(err error) bool {
	if err == nil {
		return false
	}
	if netutil.IsBlocked(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "prohibited ip") ||
		strings.Contains(msg, "prohibited port") ||
		strings.Contains(msg, "denied by:") ||
		strings.Contains(msg, "invalid redirect url") ||
		strings.Contains(msg, "too many redirects")
}

func isRetryableTransportError(err error) bool {
	if err == nil || isSSRFError(err) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "x509:") ||
		strings.Contains(lower, "tls:") ||
		strings.Contains(lower, "unsupported protocol scheme") {
		return false
	}
	return true
}

func jitteredDuration(base time.Duration, frac float64) time.Duration {
	if base <= 0 || frac <= 0 {
		return base
	}
	delta := int64(float64(base) * frac)
	if delta <= 0 {
		return base
	}
	offset := rand.Int64N(2*delta+1) - delta
	if d := base + time.Duration(offset); d > 0 {
		return d
	}
	return base
}

func addPositiveJitter(base time.Duration, frac float64) time.Duration {
	if base <= 0 || frac <= 0 {
		return base
	}
	delta := int64(float64(base) * frac)
	if delta <= 0 {
		return base
	}
	return base + time.Duration(rand.Int64N(delta+1))
}

func clampPauseDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return min(d, maxPause)
}

func clampRetryAt(now, t time.Time) time.Time {
	if t.IsZero() || !t.After(now) {
		return time.Time{}
	}
	if t.Sub(now) > maxPause {
		return now.Add(maxPause)
	}
	return t
}

func retryAfter(h string, fallback time.Duration) time.Duration {
	h = strings.TrimSpace(h)
	if h != "" {
		if s, err := strconv.ParseInt(h, 10, 64); err == nil {
			if s > 0 {
				if s >= int64(maxPause/time.Second) {
					return maxPause
				}
				return time.Duration(s) * time.Second
			}
		} else if t, err := http.ParseTime(h); err == nil {
			if d := time.Until(t); d > 0 {
				return min(d, maxPause)
			}
		}
	}
	if fallback <= 0 {
		return 0
	}
	return min(fallback, maxPause)
}
