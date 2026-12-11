package domain

import (
	"context"
	"errors"
	"io"
	"net/textproto"
	"time"
)

var ErrFetchBlocked = errors.New("fetch blocked")

// FetchRequest describes an upstream HTTP or data: URI request.
type FetchRequest struct {
	URL              string
	Method           string
	Headers          map[string]string
	Body             []byte
	Query            map[string]string
	RequestWithoutUA bool
	UseCookieJar     bool
	AllowNonSuccess  bool
	EncodeBodyAsHex  bool
	FileType         string
	DisableRedirects bool
	Timeout          time.Duration
	Retry            int
	Proxy            string
	DNSIP            string
	SourceKey        string
	ConcurrentRate   string
	SkipRateLimit    bool
	BodyJS           string
	MaxBodyBytes     int64 // internal override (e.g. large RuleSub feeds); never populated from URL options
	AllowNotModified bool  // internal override for conditional 304 responses (e.g. RuleSub ETag)
}

// Headers holds canonical HTTP response headers without importing net/http into domain types.
type Headers map[string][]string

// Get returns the first header value for name.
func (h Headers) Get(name string) string {
	values := h[textproto.CanonicalMIMEHeaderKey(name)]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// Values returns all header values for name.
func (h Headers) Values(name string) []string {
	return h[textproto.CanonicalMIMEHeaderKey(name)]
}

// FetchResponse holds the decoded upstream response and timing metadata.
type FetchResponse struct {
	StatusCode int
	Headers    Headers
	Body       []byte
	URL        string
	CallTimeMS int64
	Error      string
}

// Fetcher executes HTTP fetches with SSRF, rate limiting, and charset decoding.
type Fetcher interface {
	Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error)
}

// StreamFetcher optionally opens a raw bounded HTTP body stream for large file downloads.
type StreamFetcher interface {
	FetchStream(ctx context.Context, req FetchRequest) (int, Headers, string, io.ReadCloser, error)
}

// ImageCacheEntry represents a cached image payload.
type ImageCacheEntry struct {
	Body        []byte
	ContentType string
}

// ImageCache stores fetched and decoded cover/manga images.
type ImageCache interface {
	GetImage(ctx context.Context, imageURL string) (ImageCacheEntry, bool, error)
	SaveImage(ctx context.Context, imageURL string, entry ImageCacheEntry) error
}

// Cookie represents a persisted HTTP cookie.
type Cookie struct {
	Domain    string
	Name      string
	Value     string
	Path      string
	ExpiresAt *time.Time
}

// CookieRepository persists encrypted HTTP cookies per domain.
type CookieRepository interface {
	Save(ctx context.Context, cookie Cookie) error
	ListByDomain(ctx context.Context, domain string) ([]Cookie, error)
	Delete(ctx context.Context, domain string, name string) error
	DeleteExpired(ctx context.Context, domain string, before time.Time) (int64, error)
}
