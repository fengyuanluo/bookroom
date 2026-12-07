package scrape

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"code.dny.dev/ssrf"
	"github.com/PuerkitoBio/goquery"
	"golang.org/x/time/rate"
)

const (
	// MaxBodyBytes caps upstream response reads to avoid unbounded memory allocation.
	MaxBodyBytes = 16 << 20
	// DefaultTimeout is the default HTTP request timeout for metadata providers.
	DefaultTimeout = 20 * time.Second
	// unreachablePause is how long an unreachable host is paused so connection timeouts do not stall queues.
	unreachablePause = 10 * time.Minute
)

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
	id      string
	http    *http.Client
	limiter *rate.Limiter
	ua      string
	quota   func(*http.Response) time.Time
	secrets []string

	mu    sync.Mutex
	until time.Time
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
		limiter: rate.NewLimiter(rate.Limit(perSecond), 1),
		ua:      ua,
	}
	c.SetSecrets(secrets...)
	return c
}

func newSafeHTTPClient(timeout time.Duration) *http.Client {
	guard := ssrf.New(ssrf.WithAnyPort())
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, Control: guard.Safe}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConnsPerHost:   4,
		},
		CheckRedirect: safeCheckRedirect,
	}
}

func safeCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("scrape: too many redirects")
	}
	if !validHTTPURL(req.URL) {
		return errors.New("scrape: invalid redirect URL")
	}
	if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) || !strings.EqualFold(req.URL.Host, via[0].URL.Host)) {
		req.Header.Del("Authorization")
		req.Header.Del("X-Goog-Api-Key")
		req.Header.Del("Cookie")
		req.Header.Del("Referer")
	}
	return nil
}

func validHTTPURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// SetHTTPClient overrides the underlying *http.Client (intended for httptest tests).
func (c *HTTPClient) SetHTTPClient(hc *http.Client) {
	if hc == nil {
		return
	}
	cp := *hc
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = safeCheckRedirect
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
	c.limiter = rate.NewLimiter(rate.Limit(perSecond), 1)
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
	out := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s != "" {
			out = append(out, s)
		}
	}
	c.secrets = out
}

// AddSecret appends secret strings (e.g. a runtime OAuth token) to the client's redaction list.
func (c *HTTPClient) AddSecret(secrets ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, secret := range secrets {
		if secret != "" && !slices.Contains(c.secrets, secret) {
			c.secrets = append(c.secrets, secret)
		}
	}
}

// ResetPause clears the in-memory pause window.
func (c *HTTPClient) ResetPause() {
	c.mu.Lock()
	c.until = time.Time{}
	c.mu.Unlock()
}

func (c *HTTPClient) snapshotConfig() (*http.Client, *rate.Limiter, string, func(*http.Response) time.Time, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	secs := make([]string, len(c.secrets))
	copy(secs, c.secrets)
	return c.http, c.limiter, c.ua, c.quota, secs
}

// Do executes req with rate limiting, pause short-circuiting, secret redaction, and error classification.
func (c *HTTPClient) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	if req == nil || !validHTTPURL(req.URL) {
		return nil, fmt.Errorf("%s: invalid request URL", c.id)
	}
	c.mu.Lock()
	until := c.until
	c.mu.Unlock()
	if time.Now().Before(until) {
		return nil, &PauseError{Provider: c.id, RetryAt: until}
	}

	httpClient, limiter, ua, quotaFn, secrets := c.snapshotConfig()
	if err := limiter.Wait(ctx); err != nil {
		return nil, RedactError(err, secrets...)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := httpClient.Do(req.WithContext(ctx))
	if err != nil {
		if ctx.Err() != nil {
			return nil, RedactError(ctx.Err(), secrets...)
		}
		until := time.Now().Add(unreachablePause)
		c.mu.Lock()
		c.until = until
		c.mu.Unlock()
		return nil, &PauseError{
			Provider: c.id,
			RetryAt:  until,
			Reason:   "unreachable (" + RedactString(err.Error(), secrets...) + ")",
		}
	}

	if resp.StatusCode == http.StatusUnauthorized {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &AuthError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Message:    RedactString(strings.TrimSpace(string(body)), secrets...),
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		resp.Body.Close()
		until := time.Now().Add(retryAfter(resp.Header.Get("Retry-After"), time.Hour))
		c.mu.Lock()
		if until.After(c.until) {
			c.until = until
		}
		c.mu.Unlock()
		return nil, &PauseError{Provider: c.id, RetryAt: until, StatusCode: resp.StatusCode}
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTeapot {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		snippet := RedactString(strings.TrimSpace(string(body)), secrets...)
		lower := strings.ToLower(snippet)
		if strings.Contains(lower, "dailylimitexceeded") ||
			strings.Contains(lower, "ratelimitexceeded") ||
			strings.Contains(lower, "userratelimitexceeded") {
			until := time.Now().Add(retryAfter(resp.Header.Get("Retry-After"), time.Hour))
			c.mu.Lock()
			if until.After(c.until) {
				c.until = until
			}
			c.mu.Unlock()
			return nil, &PauseError{
				Provider:   c.id,
				RetryAt:    until,
				Reason:     truncateSnippet(snippet, 240),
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
				Message:    truncateSnippet(snippet, 240),
			}
		}
		return nil, &AntiBotError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Reason:     truncateSnippet(snippet, 240),
		}
	}

	if quotaFn != nil && resp.StatusCode < 300 {
		if t := quotaFn(resp); !t.IsZero() {
			c.mu.Lock()
			c.until = t
			c.mu.Unlock()
		}
	}

	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrNotFound
	}

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &UpstreamError{
			Provider:   c.id,
			StatusCode: resp.StatusCode,
			Message:    RedactString(strings.TrimSpace(string(body)), secrets...),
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxBodyBytes)).Decode(v); err != nil {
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
	if err := xml.NewDecoder(io.LimitReader(resp.Body, MaxBodyBytes)).Decode(v); err != nil {
		return fmt.Errorf("%s: decode xml: %w", c.id, RedactError(err, c.secretsSnapshot()...))
	}
	return nil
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

func truncateSnippet(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func retryAfter(h string, fallback time.Duration) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return fallback
}
