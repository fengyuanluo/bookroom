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

func (m *memoryVariableRepo) PutVariable(_ context.Context, sourceURL, name, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[memoryVarKey(sourceURL, name)] = value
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

func (r *Runtime) setTemporaryVar(sourceKey, key, value string) {
	r.tempMu.Lock()
	defer r.tempMu.Unlock()
	if r.tempVars[sourceKey] == nil {
		r.tempVars[sourceKey] = make(map[string]string)
	}
	if value == "" {
		delete(r.tempVars[sourceKey], key)
		return
	}
	if len(r.tempVars[sourceKey]) > 512 {
		for k := range r.tempVars[sourceKey] {
			delete(r.tempVars[sourceKey], k)
			break
		}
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
				r.setTemporaryVar(key, name, text)
			}
			return text
		},
		"getTemporaryVariable": func(name string) string {
			if r == nil {
				return ""
			}
			return r.getTemporaryVar(key, name)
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

// NewScopedMemoryCookieStore creates a MemoryCookieStore restricted to domains derived from allowedURLs.
// When allowedURLs yields no domains, all domains remain permitted (backward-compatible default).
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
	if len(s.allowed) == 0 {
		return true
	}
	_, ok := s.allowed[dom]
	return ok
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

func (s *MemoryCookieStore) SetCookie(rawURL, cookie string) {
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
	if s.shared != nil {
		return MapToCookie(s.shared.List(dom))
	}
	s.mu.Lock()
	val := s.cookies[dom]
	s.mu.Unlock()
	return val
}

func (s *MemoryCookieStore) GetKey(rawURL, key string) string {
	dom := cookieDomain(rawURL)
	if !s.isAllowedDomain(dom) {
		return ""
	}
	if s.shared != nil {
		return s.shared.List(dom)[key]
	}
	s.mu.Lock()
	val := CookieToMap(s.cookies[dom])[key]
	s.mu.Unlock()
	return val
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

// CookieDomain normalizes a URL into the eTLD+1 domain key used by MemoryCookieStore.
func CookieDomain(rawURL string) string {
	return cookieDomain(rawURL)
}

func cookieDomain(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	host := strings.TrimSpace(strings.ToLower(parsed.Hostname()))
	if dom, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && strings.TrimSpace(dom) != "" {
		return dom
	}
	return strings.TrimPrefix(host, "www.")
}
