package fetcher

import (
	"container/list"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"bookroom/internal/legado/domain"
)

const (
	cookieCacheCapacity     = 4096
	cookieNegativeCacheTTL  = time.Minute
	cookieMaxHeaderLength   = 4096
	sessionCookieMaxDomains = 256
	sessionCookieMaxPerHost = 64
	sessionCookieMaxName    = 256
	sessionCookieMaxValue   = 4096
)

// SessionCookieStore holds non-persistent session cookies bounded by LRU domain eviction.
type SessionCookieStore struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[string]*list.Element
}

type sessionCookieEntry struct {
	value    string
	path     string
	secure   bool
	hostOnly bool
}

type sessionDomainEntry struct {
	domain  string
	cookies map[string]sessionCookieEntry
}

func NewSessionCookieStore() *SessionCookieStore {
	return &SessionCookieStore{
		max:   sessionCookieMaxDomains,
		order: list.New(),
		items: make(map[string]*list.Element),
	}
}

func (s *SessionCookieStore) Save(domainName string, cookies []*http.Cookie) {
	s.saveScoped(domainName, false, cookies)
}

func (s *SessionCookieStore) saveScoped(domainName string, hostOnly bool, cookies []*http.Cookie) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var m map[string]sessionCookieEntry
	if elem, ok := s.items[domainName]; ok {
		s.order.MoveToFront(elem)
		m = elem.Value.(*sessionDomainEntry).cookies
	} else {
		m = make(map[string]sessionCookieEntry)
		s.items[domainName] = s.order.PushFront(&sessionDomainEntry{domain: domainName, cookies: m})
		for len(s.items) > s.max {
			oldest := s.order.Back()
			if oldest == nil {
				break
			}
			s.order.Remove(oldest)
			delete(s.items, oldest.Value.(*sessionDomainEntry).domain)
		}
	}
	for _, cookie := range cookies {
		if len(cookie.Name) > sessionCookieMaxName || len(cookie.Value) > sessionCookieMaxValue {
			continue
		}
		if _, exists := m[cookie.Name]; !exists && len(m) >= sessionCookieMaxPerHost {
			continue
		}
		m[cookie.Name] = sessionCookieEntry{
			value:    cookie.Value,
			path:     cookie.Path,
			secure:   cookie.Secure,
			hostOnly: hostOnly,
		}
	}
}

func (s *SessionCookieStore) Delete(domainName, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elem, ok := s.items[domainName]; ok {
		delete(elem.Value.(*sessionDomainEntry).cookies, name)
	}
}

// Replace overwrites all session cookies stored for domainName (or removes the domain when empty).
func (s *SessionCookieStore) Replace(domainName string, cookies []*http.Cookie) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(cookies) == 0 {
		if elem, ok := s.items[domainName]; ok {
			s.order.Remove(elem)
			delete(s.items, domainName)
		}
		return
	}
	m := make(map[string]sessionCookieEntry, len(cookies))
	for _, cookie := range cookies {
		if len(cookie.Name) > sessionCookieMaxName || len(cookie.Value) > sessionCookieMaxValue {
			continue
		}
		if _, exists := m[cookie.Name]; !exists && len(m) >= sessionCookieMaxPerHost {
			continue
		}
		m[cookie.Name] = sessionCookieEntry{
			value:  cookie.Value,
			path:   cookie.Path,
			secure: cookie.Secure,
		}
	}
	if elem, ok := s.items[domainName]; ok {
		s.order.MoveToFront(elem)
		elem.Value.(*sessionDomainEntry).cookies = m
		return
	}
	s.items[domainName] = s.order.PushFront(&sessionDomainEntry{domain: domainName, cookies: m})
	for len(s.items) > s.max {
		oldest := s.order.Back()
		if oldest == nil {
			break
		}
		s.order.Remove(oldest)
		delete(s.items, oldest.Value.(*sessionDomainEntry).domain)
	}
}

// DeleteDomain removes all session cookies stored for domainName.
func (s *SessionCookieStore) DeleteDomain(domainName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elem, ok := s.items[domainName]; ok {
		s.order.Remove(elem)
		delete(s.items, domainName)
	}
}

// Domains returns a deep copy of all non-empty domain cookie maps currently stored.
func (s *SessionCookieStore) Domains() map[string]map[string]string {
	return s.domains()
}

func (s *SessionCookieStore) List(domainName string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	elem, ok := s.items[domainName]
	if !ok {
		return map[string]string{}
	}
	src := elem.Value.(*sessionDomainEntry).cookies
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v.value
	}
	return out
}

func (s *SessionCookieStore) domains() map[string]map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]string, len(s.items))
	for domainName, elem := range s.items {
		src := elem.Value.(*sessionDomainEntry).cookies
		if len(src) == 0 {
			continue
		}
		snap := make(map[string]string, len(src))
		for k, v := range src {
			snap[k] = v.value
		}
		out[domainName] = snap
	}
	return out
}

func (s *SessionCookieStore) entriesSnapshot() map[string]map[string]sessionCookieEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]sessionCookieEntry, len(s.items))
	for domainName, elem := range s.items {
		src := elem.Value.(*sessionDomainEntry).cookies
		if len(src) == 0 {
			continue
		}
		snap := make(map[string]sessionCookieEntry, len(src))
		for k, v := range src {
			snap[k] = v
		}
		out[domainName] = snap
	}
	return out
}

type cookieCacheEntry struct {
	cookies    []domain.Cookie
	minExpires time.Time
	expireAt   time.Time
}

type cookieLRU struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[string]*list.Element
}

type cookieLRUItem struct {
	domain string
	entry  cookieCacheEntry
}

func newCookieLRU(max int) *cookieLRU {
	if max <= 0 {
		max = cookieCacheCapacity
	}
	return &cookieLRU{max: max, order: list.New(), items: make(map[string]*list.Element)}
}

func (l *cookieLRU) get(domainName string, now time.Time) (cookieCacheEntry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	elem, ok := l.items[domainName]
	if !ok {
		return cookieCacheEntry{}, false
	}
	item := elem.Value.(*cookieLRUItem)
	if !item.entry.expireAt.IsZero() && !now.Before(item.entry.expireAt) {
		l.order.Remove(elem)
		delete(l.items, domainName)
		return cookieCacheEntry{}, false
	}
	l.order.MoveToFront(elem)
	return item.entry, true
}

func (l *cookieLRU) put(domainName string, entry cookieCacheEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.items[domainName]; ok {
		elem.Value.(*cookieLRUItem).entry = entry
		l.order.MoveToFront(elem)
		return
	}
	l.items[domainName] = l.order.PushFront(&cookieLRUItem{domain: domainName, entry: entry})
	for len(l.items) > l.max {
		oldest := l.order.Back()
		if oldest == nil {
			break
		}
		l.order.Remove(oldest)
		delete(l.items, oldest.Value.(*cookieLRUItem).domain)
	}
}

func (l *cookieLRU) invalidate(domainName string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.items[domainName]; ok {
		l.order.Remove(elem)
		delete(l.items, domainName)
	}
}

// CookieManager merges persistent repository cookies and session cookies using RFC 6265 domain matching.
type CookieManager struct {
	repo    domain.CookieRepository
	session *SessionCookieStore
	cache   *cookieLRU
}

func (m *CookieManager) Load(ctx context.Context, rawURL, requestCookie string) (string, error) {
	if m == nil {
		return requestCookie, nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return requestCookie, nil
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	isSecure := strings.EqualFold(parsed.Scheme, "https")
	reqPath := parsed.Path
	if reqPath == "" {
		reqPath = "/"
	}
	merged := cookieToMap(requestCookie)
	if m.repo != nil && host != "" {
		baseDomain, _ := cookieDomain(rawURL)
		persisted, err := m.loadPersisted(ctx, host, baseDomain)
		if err != nil {
			return "", err
		}
		now := time.Now()
		var expired []domain.Cookie
		for _, cookie := range persisted {
			if cookie.ExpiresAt != nil && !cookie.ExpiresAt.After(now) {
				expired = append(expired, cookie)
				continue
			}
			cookieDom := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(cookie.Domain), "."), ".")
			if cookieDom != host && isPublicSuffixDomain(cookieDom) {
				continue
			}
			if !domainMatch(host, cookieDom) {
				continue
			}
			if cookie.Secure && !isSecure {
				continue
			}
			if cookie.Path != "" && !cookiePathMatch(reqPath, cookie.Path) {
				continue
			}
			merged[cookie.Name] = cookie.Value
		}
		if len(expired) > 0 {
			if err := m.deleteExpiredBatch(ctx, baseDomain, expired); err != nil {
				return "", err
			}
		}
	}
	if host != "" && m.session != nil {
		for owner, cookies := range m.session.entriesSnapshot() {
			ownerDom := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(owner), "."), ".")
			if ownerDom == "" {
				continue
			}
			for key, entry := range cookies {
				if entry.hostOnly {
					if host != ownerDom {
						continue
					}
				} else {
					if ownerDom != host && isPublicSuffixDomain(ownerDom) {
						continue
					}
					if !domainMatch(host, ownerDom) {
						continue
					}
				}
				if entry.secure && !isSecure {
					continue
				}
				if entry.path != "" && !cookiePathMatch(reqPath, entry.path) {
					continue
				}
				merged[key] = entry.value
			}
		}
	}
	return mapToCookie(merged, cookieMaxHeaderLength), nil
}

func (m *CookieManager) Save(ctx context.Context, rawURL string, headers http.Header) error {
	if m == nil {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return nil
	}
	cookies := (&http.Response{Header: headers}).Cookies()
	type sessionBucketKey struct {
		owner    string
		hostOnly bool
	}
	sessionCookies := map[sessionBucketKey][]*http.Cookie{}
	now := time.Now()
	for _, cookie := range cookies {
		cookieHost := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cookie.Domain)), "."), ".")
		hostOnly := cookieHost == ""
		if !hostOnly {
			if net.ParseIP(host) != nil && cookieHost != host {
				continue
			}
			// RFC 6265 §5.3 step 5: reject cookies whose Domain attribute is a public suffix (e.g. "com", "co.uk").
			if isPublicSuffixDomain(cookieHost) {
				continue
			}
			if !domainMatch(host, cookieHost) {
				continue
			}
		}
		owner := host // F-46 host-only unless explicit valid Domain attr
		if !hostOnly {
			owner = cookieHost
		}
		cookiePath := cookie.Path
		if cookiePath == "" || !strings.HasPrefix(cookiePath, "/") {
			cookiePath = defaultCookiePath(parsed.Path)
		}
		if cookie.Expires.IsZero() && cookie.MaxAge == 0 {
			cloned := *cookie
			cloned.Path = cookiePath
			key := sessionBucketKey{owner: owner, hostOnly: hostOnly}
			sessionCookies[key] = append(sessionCookies[key], &cloned)
			continue
		}
		expiresAt := cookie.Expires
		if cookie.MaxAge > 0 {
			expiresAt = now.Add(time.Duration(cookie.MaxAge) * time.Second)
		}
		if cookie.MaxAge < 0 || !expiresAt.After(now) {
			if m.session != nil {
				m.session.Delete(owner, cookie.Name)
			}
			if m.repo != nil {
				if err := m.repo.Delete(ctx, owner, cookie.Name); err != nil {
					return err
				}
				if m.cache != nil {
					m.cache.invalidate(owner)
				}
			}
			continue
		}
		if m.repo != nil {
			persisted := domain.Cookie{
				Domain:    owner,
				Name:      cookie.Name,
				Value:     cookie.Value,
				Path:      cookiePath,
				Secure:    cookie.Secure,
				ExpiresAt: &expiresAt,
			}
			if err := m.repo.Save(ctx, persisted); err != nil {
				return err
			}
			if m.cache != nil {
				m.cacheMuUpdate(owner, persisted, false)
			}
		}
	}
	if m.session != nil {
		for key, list := range sessionCookies {
			m.session.saveScoped(key.owner, key.hostOnly, list)
		}
	}
	return nil
}

func (m *CookieManager) cachedCookies(ctx context.Context, domainName string) ([]domain.Cookie, error) {
	now := time.Now()
	if entry, ok := m.cache.get(domainName, now); ok {
		return append([]domain.Cookie{}, entry.cookies...), nil
	}
	persisted, err := m.repo.ListByDomain(ctx, domainName)
	if err != nil {
		return nil, err
	}
	entry := cookieCacheEntry{cookies: persisted, expireAt: now.Add(cookieNegativeCacheTTL)}
	for _, cookie := range persisted {
		if cookie.ExpiresAt != nil && (entry.minExpires.IsZero() || cookie.ExpiresAt.Before(entry.minExpires)) {
			entry.minExpires = *cookie.ExpiresAt
		}
	}
	if !entry.minExpires.IsZero() && entry.minExpires.After(entry.expireAt) {
		entry.expireAt = entry.minExpires
	}
	m.cache.put(domainName, entry)
	return append([]domain.Cookie{}, persisted...), nil
}

func (m *CookieManager) cacheMuUpdate(domainName string, cookie domain.Cookie, remove bool) {
	entry, ok := m.cache.get(domainName, time.Now())
	if !ok {
		return
	}
	out := make([]domain.Cookie, 0, len(entry.cookies)+1)
	replaced := false
	for _, existing := range entry.cookies {
		if existing.Name == cookie.Name {
			if remove {
				continue
			}
			out = append(out, cookie)
			replaced = true
			continue
		}
		out = append(out, existing)
	}
	if !remove && !replaced {
		out = append(out, cookie)
	}
	entry.cookies = out
	m.cache.put(domainName, entry)
}

func (m *CookieManager) loadPersisted(ctx context.Context, host, baseDomain string) ([]domain.Cookie, error) {
	seen := map[string]struct{}{}
	out := make([]domain.Cookie, 0, 8)
	domains := []string{baseDomain}
	if baseDomain != host {
		domains = append(domains, host)
	}
	for _, dom := range domains {
		if dom == "" {
			continue
		}
		persisted, err := m.cachedCookies(ctx, dom)
		if err != nil {
			return nil, err
		}
		for _, cookie := range persisted {
			key := cookie.Domain + "\x00" + cookie.Name
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, cookie)
		}
	}
	return out, nil
}

func (m *CookieManager) deleteExpiredBatch(ctx context.Context, dom string, expired []domain.Cookie) error {
	now := time.Now()
	domains := map[string]struct{}{}
	if clean := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(dom), "."), "."); clean != "" {
		domains[clean] = struct{}{}
	}
	for _, cookie := range expired {
		if clean := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(cookie.Domain), "."), "."); clean != "" {
			domains[clean] = struct{}{}
		}
	}
	for d := range domains {
		if _, err := m.repo.DeleteExpired(ctx, d, now); err != nil {
			return err
		}
		if m.cache != nil {
			m.cache.invalidate(d)
		}
	}
	if m.session != nil {
		for _, cookie := range expired {
			if cookie.ExpiresAt != nil && cookie.ExpiresAt.After(now) {
				continue
			}
			m.session.Delete(strings.TrimPrefix(cookie.Domain, "."), cookie.Name)
		}
	}
	return nil
}

func isPublicSuffixDomain(dom string) bool {
	dom = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(dom)), "."), ".")
	if dom == "" {
		return true
	}
	if net.ParseIP(dom) != nil {
		return false
	}
	etld, err := publicsuffix.EffectiveTLDPlusOne(dom)
	return err != nil || etld == ""
}

func defaultCookiePath(reqPath string) string {
	if reqPath == "" || !strings.HasPrefix(reqPath, "/") {
		return "/"
	}
	if idx := strings.LastIndexByte(reqPath, '/'); idx > 0 {
		return reqPath[:idx]
	}
	return "/"
}

func cookiePathMatch(reqPath, cookiePath string) bool {
	if cookiePath == "" || cookiePath == "/" {
		return true
	}
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
	}
	return false
}

func domainMatch(host, dom string) bool {
	return host == dom || strings.HasSuffix(host, "."+dom)
}

func requestHost(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	return strings.ToLower(parsed.Hostname()), nil
}

func cookieDomain(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	host := strings.TrimSpace(strings.ToLower(parsed.Hostname()))
	if host == "" {
		return "", nil
	}
	if dom, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && strings.TrimSpace(dom) != "" {
		return dom, nil
	}
	return strings.TrimPrefix(host, "www."), nil
}

func cookieToMap(cookie string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(cookie, ";") {
		pair := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(pair) != 2 || pair[0] == "" {
			continue
		}
		out[pair[0]] = strings.TrimSpace(pair[1])
	}
	return out
}

func mapToCookie(values map[string]string, maxLen int) string {
	if len(values) == 0 {
		return ""
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	dropped := 0
	for i, key := range keys {
		pair := key + "=" + values[key]
		sep := 0
		if b.Len() > 0 {
			sep = 2
		}
		if maxLen > 0 && b.Len()+sep+len(pair) > maxLen {
			dropped = len(keys) - i
			break
		}
		if sep > 0 {
			b.WriteString("; ")
		}
		b.WriteString(pair)
	}
	if dropped > 0 {
		slog.Debug("cookie header truncated", "dropped", dropped, "maxLen", maxLen)
	}
	return b.String()
}
