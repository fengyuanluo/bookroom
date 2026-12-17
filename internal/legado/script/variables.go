package script

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"golang.org/x/net/publicsuffix"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
)

type memoryVariableRepo struct {
	mu     sync.Mutex
	values map[string]string
}

func newMemoryVariableRepository() domain.VariableRepository {
	return &memoryVariableRepo{values: make(map[string]string)}
}

func memoryVarKey(sourceURL, name string) string { return sourceURL + "\x00" + name }

func (m *memoryVariableRepo) GetVariable(_ context.Context, sourceURL, name string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.values[memoryVarKey(sourceURL, name)]
	return v, ok, nil
}

const (
	maxVariableNameBytes  = 256
	maxVariableValueBytes = 256 << 10 // infoMap envelope is the largest legit value
	maxMemoryVariables    = 4096
)

func (m *memoryVariableRepo) PutVariable(_ context.Context, sourceURL, name, value string) error {
	if len(name) > maxVariableNameBytes || len(value) > maxVariableValueBytes {
		return fmt.Errorf("variable %q exceeds size limit", name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryVarKey(sourceURL, name)
	if _, exists := m.values[key]; !exists && len(m.values) >= maxMemoryVariables {
		return fmt.Errorf("too many variables")
	}
	m.values[key] = value
	return nil
}

func (m *memoryVariableRepo) DeleteVariable(_ context.Context, sourceURL, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, memoryVarKey(sourceURL, name))
	return nil
}

type sourceState struct {
	ctx       context.Context
	repo      domain.VariableRepository
	sourceURL string
	log       func(string)
}

func (s sourceState) get(name string) string {
	value, _, err := s.repo.GetVariable(s.ctx, s.sourceURL, name)
	if err != nil {
		s.log(fmt.Sprintf("read source variable %s failed: %v", name, err))
		return ""
	}
	return value
}

func (s sourceState) set(name, value string) bool {
	if len(name) > maxVariableNameBytes || len(value) > maxVariableValueBytes {
		return false // F-29: JS cannot inflate persisted state unboundedly
	}
	var err error
	if value == "" {
		err = s.repo.DeleteVariable(s.ctx, s.sourceURL, name)
	} else {
		err = s.repo.PutVariable(s.ctx, s.sourceURL, name, value)
	}
	if err != nil {
		s.log(fmt.Sprintf("write source variable %s failed: %v", name, err))
		return false
	}
	return true
}

const (
	maxTempVarsPerSource = 128
	maxTempVarKeyBytes   = 256
	maxTempVarValBytes   = 32 << 10
	maxTempVarSources    = 64
)

func (r *Runtime) setTemporaryVar(sourceKey, key, value string) {
	if len(key) > maxTempVarKeyBytes || len(value) > maxTempVarValBytes {
		return
	}
	r.tempMu.Lock()
	defer r.tempMu.Unlock()
	if r.tempVars[sourceKey] == nil {
		if len(r.tempVars) >= maxTempVarSources {
			for k := range r.tempVars {
				delete(r.tempVars, k)
				break
			}
		}
		r.tempVars[sourceKey] = make(map[string]string)
	}
	if value == "" {
		delete(r.tempVars[sourceKey], key)
		return
	}
	if _, exists := r.tempVars[sourceKey][key]; !exists && len(r.tempVars[sourceKey]) >= maxTempVarsPerSource {
		return
	}
	r.tempVars[sourceKey][key] = value
}

func (r *Runtime) getTemporaryVar(sourceKey, key string) string {
	r.tempMu.Lock()
	defer r.tempMu.Unlock()
	if r.tempVars[sourceKey] == nil {
		return ""
	}
	return r.tempVars[sourceKey][key]
}

// SourceBindings exposes the whitelisted Legado BaseSource + Sigma/MD3 methods to JS.
func (r *Runtime) SourceBindings(ctx context.Context, src *domain.BookSource, refreshLib ...func() error) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	state := sourceState{ctx: ctx, sourceURL: src.BookSourceURL, log: func(string) {}}
	if r != nil {
		state.repo = r.variables
		state.log = r.log
	} else {
		state.repo = newMemoryVariableRepository()
	}
	key := stripSourceSuffix(src.BookSourceURL)
	nsKey := SourceNamespaceKey(src.SourceID, src.BookSourceURL) // F-23 isolation for temp vars
	getLoginInfo := func() any {
		info := state.get(domain.VariableNameLoginInfo)
		if strings.TrimSpace(info) == "" {
			return nil
		}
		return info
	}
	var refreshFn func() error
	if len(refreshLib) > 0 {
		refreshFn = refreshLib[0]
	}
	return map[string]any{
		"key":               key,
		"bookSourceUrl":     src.BookSourceURL,
		"bookSourceName":    src.BookSourceName,
		"bookSourceGroup":   src.BookSourceGroup,
		"bookSourceType":    src.BookSourceType,
		"bookSourceComment": src.BookSourceComment,
		"variableComment":   src.VariableComment,
		"loginUrl":          src.LoginURL,
		"header":            src.Header,
		"jsLib":             src.JSLib,
		"enabled":           src.Enabled,
		"enabledCookieJar":  src.EnabledCookieJar,
		"concurrentRate":    src.ConcurrentRate,
		"getKey":            func() string { return key },
		"getTag":            func() string { return src.BookSourceName },
		"getLoginHeader":    func() string { return state.get(domain.VariableNameLoginHeader) },
		"getLoginHeaderMap": func() any { return compatLookupMap(state.get(domain.VariableNameLoginHeader)) },
		"putLoginHeader": func(header string) bool {
			if !state.set(domain.VariableNameLoginHeader, header) {
				return false
			}
			if r != nil {
				headers := parseHeaderJSONString(header)
				cookie := headers["Cookie"]
				if cookie == "" {
					cookie = headers["cookie"]
				}
				if cookie != "" {
					r.cookie.ReplaceCookie(src.BookSourceURL, cookie)
				}
			}
			return true
		},
		"removeLoginHeader": func() bool { return state.set(domain.VariableNameLoginHeader, "") },
		"getLoginInfo":      getLoginInfo,
		"getLoginInfoMap":   func() any { return compatLookupMap(state.get(domain.VariableNameLoginInfo)) },
		"putLoginInfo":      func(info string) bool { return state.set(domain.VariableNameLoginInfo, info) },
		"removeLoginInfo":   func() bool { return state.set(domain.VariableNameLoginInfo, "") },
		"getVariable":       func(...any) string { return state.get(domain.VariableNameSourceVariable) },
		"setVariable":       func(value string) bool { return state.set(domain.VariableNameSourceVariable, value) },
		"putVariable": func(args ...any) bool {
			if len(args) != 1 {
				return false
			}
			return state.set(domain.VariableNameSourceVariable, variableValueString(args[0]))
		},
		"removeVariable": func() bool { return state.set(domain.VariableNameSourceVariable, "") },
		"put": func(name string, value any) string {
			text := variableValueString(value)
			state.set(domain.VariableNameUserPrefix+name, text)
			return text
		},
		"get": func(name string) string { return state.get(domain.VariableNameUserPrefix + name) },
		// Sigma/MD3 upgrades:
		"putConcurrent": func(rate any) bool {
			src.ConcurrentRate = strings.TrimSpace(fmt.Sprint(rate))
			return true
		},
		"refreshJSLib": func() bool {
			if refreshFn != nil {
				return refreshFn() == nil
			}
			return true
		},
		"refreshExplore": func() bool {
			if r != nil && r.policy.OnReUiView != nil {
				r.policy.OnReUiView(false)
			}
			return true
		},
		"setTemporaryVariable": func(name string, value any) string {
			text := variableValueString(value)
			if r != nil {
				r.setTemporaryVar(nsKey, name, text)
			}
			return text
		},
		"getTemporaryVariable": func(name string) string {
			if r == nil {
				return ""
			}
			return r.getTemporaryVar(nsKey, name)
		},
		"variable": state.get(domain.VariableNameSourceVariable),
	}
}

type MemoryCookieStore struct {
	mu      sync.Mutex
	cookies map[string]string
	shared  *fetcher.SessionCookieStore
	allowed map[string]struct{}
}

func NewMemoryCookieStore(shared *fetcher.SessionCookieStore) *MemoryCookieStore {
	return &MemoryCookieStore{cookies: map[string]string{}, shared: shared}
}

// NewScopedMemoryCookieStore creates a MemoryCookieStore restricted to the
// hosts derived from allowedURLs and their sibling subdomains sharing the same
// registrable parent domain (F-46). When allowedURLs yields no hosts the store
// permits nothing: scoped stores default-deny. The unscoped NewMemoryCookieStore
// remains for host-side seeding/fetch injection only and is never exposed to JS
// directly.
func NewScopedMemoryCookieStore(shared *fetcher.SessionCookieStore, allowedURLs ...string) *MemoryCookieStore {
	var allowed map[string]struct{}
	for _, raw := range allowedURLs {
		if dom := cookieDomain(stripSourceSuffix(raw)); dom != "" {
			if allowed == nil {
				allowed = make(map[string]struct{})
			}
			allowed[dom] = struct{}{}
		}
	}
	if allowed == nil {
		allowed = map[string]struct{}{} // non-nil + empty = default deny
	}
	return &MemoryCookieStore{
		cookies: map[string]string{},
		shared:  shared,
		allowed: allowed,
	}
}

func (s *MemoryCookieStore) isAllowedDomain(dom string) bool {
	if dom == "" {
		return false
	}
	if s.allowed == nil {
		return true // unscoped host-side store
	}
	if _, ok := s.allowed[dom]; ok {
		return true
	}
	// Allow sibling subdomains sharing the same registrable parent domain
	// (e.g. www.example.com <-> api.example.com), while rejecting public
	// suffixes themselves and unrelated domains. An allowed registrable
	// parent (already matched above) covers its own subdomains.
	domReg, err := publicsuffix.EffectiveTLDPlusOne(dom)
	if err != nil || domReg == "" {
		return false
	}
	for allowed := range s.allowed {
		if allowed == dom {
			return true
		}
		// Only compare registrable parents when BOTH hosts have one; a bare
		// public suffix must never act as a shared parent.
		if allowedReg, aerr := publicsuffix.EffectiveTLDPlusOne(allowed); aerr == nil && allowedReg == domReg {
			return true
		}
	}
	return false
}

// cookieAncestors returns host, then each parent domain down to (and
// including) the registrable domain. A cookie explicitly stored for a
// parent domain is visible to subdomains (standard cookie semantics and
// legacy eTLD+1-keyed persisted cookies), while a cookie stored for
// sub.example.com is never visible to other.example.com (F-46).
func cookieAncestors(host string) []string {
	if host == "" {
		return nil
	}
	out := []string{host}
	registrable, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || registrable == "" {
		return out
	}
	for cur := host; cur != registrable; {
		i := strings.IndexByte(cur, '.')
		if i < 0 {
			break
		}
		cur = cur[i+1:]
		out = append(out, cur)
	}
	return out
}

func (s *MemoryCookieStore) Bindings() map[string]any {
	return map[string]any{
		"setCookie":     s.SetCookie,
		"replaceCookie": s.ReplaceCookie,
		"getCookie":     s.GetCookie,
		"getKey":        s.GetKey,
		"removeCookie":  s.RemoveCookie,
		"cookieToMap":   CookieToMap,
		"mapToCookie":   MapToCookie,
	}
}

const maxCookieHeaderBytes = 16 << 10

func (s *MemoryCookieStore) SetCookie(rawURL, cookie string) {
	if len(cookie) > maxCookieHeaderBytes {
		return
	}
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return
	}
	if s.shared != nil {
		s.shared.Replace(dom, cookiesFromString(cookie))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(cookie) == "" {
		delete(s.cookies, dom)
	} else {
		s.cookies[dom] = cookie
	}
}

func (s *MemoryCookieStore) ReplaceCookie(rawURL, cookie string) {
	if len(cookie) > maxCookieHeaderBytes {
		return
	}
	if strings.TrimSpace(cookie) == "" {
		return
	}
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return
	}
	if s.shared != nil {
		s.shared.Save(dom, cookiesFromString(cookie))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	merged := CookieToMap(s.cookies[dom])
	for k, v := range CookieToMap(cookie) {
		merged[k] = v
	}
	s.cookies[dom] = MapToCookie(merged)
}

func (s *MemoryCookieStore) GetCookie(rawURL string, keys ...string) string {
	if len(keys) > 0 && strings.TrimSpace(keys[0]) != "" {
		return s.GetKey(rawURL, keys[0])
	}
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return ""
	}
	merged := map[string]string{}
	// Standard cookie semantics: exact host, parent domains, and (when the
	// scoped allowlist authorizes sibling subdomains) sibling buckets under
	// the same registrable parent are readable. Parent buckets first so the
	// exact host wins on name conflicts.
	ancestors := cookieAncestors(dom)
	for i := len(ancestors) - 1; i >= 0; i-- {
		if s.shared != nil {
			for k, v := range s.shared.List(ancestors[i]) {
				merged[k] = v
			}
		} else {
			s.mu.Lock()
			for k, v := range CookieToMap(s.cookies[ancestors[i]]) {
				merged[k] = v
			}
			s.mu.Unlock()
		}
	}
	if s.shared != nil {
		for bucket, cmap := range s.shared.Domains() {
			if bucket == dom {
				continue
			}
			if !allowedSiblingOrParent(dom, bucket) {
				continue
			}
			if !s.isAllowedDomain(bucket) {
				continue
			}
			for k, v := range cmap {
				if _, exists := merged[k]; !exists {
					merged[k] = v
				}
			}
		}
	}
	return MapToCookie(merged)
}

// allowedSiblingOrParent reports whether child host should read cookies
// stored under candidate: candidate is a parent domain of child, or both
// share the same registrable parent. Public suffixes (com, com.cn, co.uk)
// themselves are never treated as registrable parents.
func allowedSiblingOrParent(child, candidate string) bool {
	if child == "" || candidate == "" {
		return false
	}
	if candidate == child {
		return true
	}
	if strings.HasSuffix(child, "."+candidate) {
		candReg, err := publicsuffix.EffectiveTLDPlusOne(candidate)
		return err == nil && candReg == candidate
	}
	childReg, cerr := publicsuffix.EffectiveTLDPlusOne(child)
	candReg, aerr := publicsuffix.EffectiveTLDPlusOne(candidate)
	return cerr == nil && aerr == nil && childReg != "" && childReg == candReg
}

func (s *MemoryCookieStore) GetKey(rawURL, key string) string {
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return ""
	}
	for _, ancestor := range cookieAncestors(dom) {
		if s.shared != nil {
			if v, ok := s.shared.List(ancestor)[key]; ok {
				return v
			}
		} else {
			s.mu.Lock()
			v, ok := CookieToMap(s.cookies[ancestor])[key]
			s.mu.Unlock()
			if ok {
				return v
			}
		}
	}
	if s.shared != nil {
		for bucket, cmap := range s.shared.Domains() {
			if bucket == dom || !allowedSiblingOrParent(dom, bucket) {
				continue
			}
			if !s.isAllowedDomain(bucket) {
				continue
			}
			if v, ok := cmap[key]; ok {
				return v
			}
		}
	}
	return ""
}

func (s *MemoryCookieStore) RemoveCookie(rawURL string) {
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return
	}
	if s.shared != nil {
		s.shared.DeleteDomain(dom)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cookies, dom)
}

func cookiesFromString(raw string) []*http.Cookie {
	var out []*http.Cookie
	for k, v := range CookieToMap(raw) {
		out = append(out, &http.Cookie{Name: k, Value: v})
	}
	return out
}

func CookieToMap(cookie string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(cookie, ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if v != "" || strings.EqualFold(v, "null") {
			out[k] = v
		}
	}
	return out
}

func MapToCookie(values map[string]string) string {
	if len(values) == 0 {
		return ""
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, strings.TrimSpace(k)+"="+strings.TrimSpace(values[k]))
	}
	return strings.Join(parts, "; ")
}

// CookieDomain normalizes a URL into the exact-host bucket key used by
// MemoryCookieStore (F-46: no longer eTLD+1, so sibling subdomains do not
// share a bucket).
func CookieDomain(rawURL string) string {
	return cookieDomain(rawURL)
}

func cookieDomain(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	return strings.TrimSuffix(strings.TrimSpace(strings.ToLower(parsed.Hostname())), ".")
}
