package ssrfnet

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ProxyResolver picks a sticky proxy URL for a (channel, account) pair, or "" for direct.
type ProxyResolver interface {
	ForAccount(channel, account string) string
}

// ResinResolver generates sticky-session proxy URLs for a Resin gateway, falling back to staticProxyURL.
type ResinResolver struct {
	base        *url.URL
	token       string
	platform    string
	prefix      string
	staticProxy string
}

// NewProxyResolver builds a fail-closed proxy resolver where Resin takes precedence over staticProxyURL.
func NewProxyResolver(resinURL, resinToken, platform, prefix, staticProxyURL string) (ProxyResolver, error) {
	staticProxyURL = strings.TrimSpace(staticProxyURL)
	if staticProxyURL != "" {
		if err := validateProxyURL(staticProxyURL); err != nil {
			return nil, fmt.Errorf("invalid static PROXY_URL: %w", err)
		}
	}
	resinURL = strings.TrimSpace(resinURL)
	if resinURL == "" {
		if staticProxyURL == "" {
			return nil, nil
		}
		return &ResinResolver{staticProxy: staticProxyURL}, nil
	}
	if err := validateProxyURL(resinURL); err != nil {
		return nil, fmt.Errorf("invalid RESIN_PROXY_URL: %w", err)
	}
	u, _ := url.Parse(resinURL)
	u.User = nil
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	if strings.TrimSpace(platform) == "" {
		platform = "Default"
	}
	if strings.TrimSpace(prefix) == "" {
		prefix = "brs"
	}
	return &ResinResolver{
		base:        u,
		token:       strings.TrimSpace(resinToken),
		platform:    strings.TrimSpace(platform),
		prefix:      strings.TrimSpace(prefix),
		staticProxy: staticProxyURL,
	}, nil
}

func validateProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("missing host")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
}

// ForAccount returns a deterministic sticky Resin URL for (channel, account), or staticProxy if Resin is unconfigured.
func (r *ResinResolver) ForAccount(channel, account string) string {
	if r == nil {
		return ""
	}
	if r.base == nil {
		return r.staticProxy
	}
	accountID := r.accountID(channel, account)
	u := *r.base
	u.User = url.UserPassword(r.platform+"."+accountID, r.token)
	return u.String()
}

func (r *ResinResolver) accountID(channel, account string) string {
	ch := sanitizeToken(channel)
	acct := strings.TrimSpace(account)
	if acct == "" {
		return r.prefix + "-" + ch + "-anon"
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(channel)) + "\x00" + strings.ToLower(acct)))
	return r.prefix + "-" + ch + "-" + hex.EncodeToString(sum[:])[:12]
}

func sanitizeToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "ch"
	}
	return out
}

// TransportPool caches bounded SSRF-guarded *http.Transport instances per proxy URL and closes idle
// connections when evicting entries.
type TransportPool struct {
	mu       sync.Mutex
	capacity int
	baseOpts Options
	ll       *list.List
	items    map[string]*list.Element
}

type transportEntry struct {
	key       string
	transport *http.Transport
}

// NewTransportPool creates a bounded LRU transport cache.
func NewTransportPool(capacity int, baseOpts Options) *TransportPool {
	if capacity <= 0 {
		capacity = 64
	}
	return &TransportPool{
		capacity: capacity,
		baseOpts: baseOpts,
		ll:       list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

// ClientFor returns an *http.Client using a cached transport for proxyURL ("" for direct SSRF-guarded transport).
func (p *TransportPool) ClientFor(proxyURL string, timeout time.Duration) (*http.Client, error) {
	tr, g, err := p.getOrCreate(proxyURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: g.CheckRedirect,
	}, nil
}

func (p *TransportPool) getOrCreate(proxyURL string) (*http.Transport, *Guard, error) {
	opts := p.baseOpts
	opts.ProxyURL = strings.TrimSpace(proxyURL)
	g := NewGuard(opts)

	p.mu.Lock()
	defer p.mu.Unlock()
	if elem, ok := p.items[opts.ProxyURL]; ok {
		p.ll.MoveToFront(elem)
		return elem.Value.(*transportEntry).transport, g, nil
	}
	tr, err := g.NewTransport()
	if err != nil {
		return nil, nil, err
	}
	if p.ll.Len() >= p.capacity {
		if back := p.ll.Back(); back != nil {
			evicted := p.ll.Remove(back).(*transportEntry)
			delete(p.items, evicted.key)
			evicted.transport.CloseIdleConnections()
		}
	}
	elem := p.ll.PushFront(&transportEntry{key: opts.ProxyURL, transport: tr})
	p.items[opts.ProxyURL] = elem
	return tr, g, nil
}

// Close closes idle connections on all cached transports.
func (p *TransportPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, elem := range p.items {
		elem.Value.(*transportEntry).transport.CloseIdleConnections()
		delete(p.items, k)
	}
	p.ll.Init()
}
