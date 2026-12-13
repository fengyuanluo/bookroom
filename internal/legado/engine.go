package legado

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
	"bookroom/internal/legado/platform/ssrfnet"
	"bookroom/internal/legado/rule"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/legado/script"
	"bookroom/internal/netutil"
)

const (
	defaultHTTPTimeout    = 20 * time.Second
	ruleSubHTTPTimeout    = 45 * time.Second
	defaultJSTimeout      = 10 * time.Second
	maxHTTPBodyBytes      = 10 << 20
	maxRuleSubBodyBytes   = 64 << 20
	maxRuleSubJSBodyBytes = 16 << 20
	maxTocPages           = 50
	maxContentPages       = 20
)

var (
	htmlBreakRe  = regexp.MustCompile(`(?i)<\s*(?:br\s*/?|/?p(?:\s[^>]*)?|/?div(?:\s[^>]*)?)\s*>`)
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
	urlJSSegment = regexp.MustCompile(`(?is)<js>([\w\W]*?)</js>|@js:([\w\W]*)`)
	pageAngleRe  = regexp.MustCompile(`<([^<>]*),([^<>]*)>`)
	blankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// Engine executes Legado 3.x / legado-with-MD3 / legado-E text book sources using
// the full migrated rule, fetcher, and Goja script sandbox packages.
// Always runs inside the isolated `bookroom legado-worker` subprocess in production.
type Engine struct {
	trustedHosts         []string
	allowLoopbackForTest bool
	cache                *script.NamespacedCache

	mu               sync.Mutex
	untrustedFetcher *fetcher.HTTPFetcher
	trustedFetcher   *fetcher.HTTPFetcher
}

// NewEngine creates an Engine with an explicit trusted-host allowlist (BOOKROOM_TRUSTED_SOURCE_HOSTS).
// Untrusted sources NEVER receive trusted-host or private-network privileges.
func NewEngine(trustedHosts []string) *Engine {
	e := &Engine{
		trustedHosts: append([]string(nil), trustedHosts...),
		cache:        script.NewNamespacedCache(),
	}
	e.rebuildFetchersLocked()
	return e
}

// SetAllowLoopbackForTest enables loopback dialing ONLY inside unit tests with httptest.NewServer.
// Production binaries never call this method.
func (e *Engine) SetAllowLoopbackForTest(allow bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.allowLoopbackForTest = allow
	e.rebuildFetchersLocked()
}

func (e *Engine) rebuildFetchersLocked() {
	if e.untrustedFetcher != nil {
		e.untrustedFetcher.CloseIdleConnections()
	}
	if e.trustedFetcher != nil {
		e.trustedFetcher.CloseIdleConnections()
	}
	e.untrustedFetcher = fetcher.NewHTTPFetcher(
		fetcher.WithTimeout(defaultHTTPTimeout),
		fetcher.WithMaxBodyBytes(maxHTTPBodyBytes),
		fetcher.WithAllowPrivateNetwork(false),
		fetcher.WithAllowLoopbackForTest(e.allowLoopbackForTest),
	)
	e.trustedFetcher = fetcher.NewHTTPFetcher(
		fetcher.WithTimeout(defaultHTTPTimeout),
		fetcher.WithMaxBodyBytes(maxHTTPBodyBytes),
		fetcher.WithAllowPrivateNetwork(false),
		fetcher.WithAllowLoopbackForTest(e.allowLoopbackForTest),
		fetcher.WithTrustedHosts(e.trustedHosts),
	)
}

func (e *Engine) baseFetcherFor(src *BookSource) *fetcher.HTTPFetcher {
	e.mu.Lock()
	defer e.mu.Unlock()
	if src != nil && src.IsTrusted {
		return e.trustedFetcher
	}
	return e.untrustedFetcher
}

// toDomainSource converts BookRoom's BookSource DTO into the migrated domain.BookSource.
func toDomainSource(src *BookSource) (*domain.BookSource, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	cp := *src
	if strings.TrimSpace(cp.BookSourceName) == "" {
		cp.BookSourceName = "source"
	}
	raw, err := json.Marshal(&cp)
	if err != nil {
		return nil, err
	}
	dsrc, err := domain.ParseBookSource(raw)
	if err != nil {
		return nil, err
	}
	dsrc.SourceID = src.SourceID
	return dsrc, nil
}

// mapVarRepo implements domain.VariableRepository over a per-call in-memory variable map.
type mapVarRepo struct {
	mu   sync.Mutex
	vars map[string]string
}

func newMapVarRepo(in map[string]string) *mapVarRepo {
	cp := make(map[string]string, len(in))
	for k, v := range in {
		cp[k] = v
	}
	return &mapVarRepo{vars: cp}
}

func (r *mapVarRepo) GetVariable(_ context.Context, _ string, name string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.vars[name]
	return v, ok, nil
}

func (r *mapVarRepo) PutVariable(_ context.Context, _ string, name, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vars[name] = value
	return nil
}

func (r *mapVarRepo) DeleteVariable(_ context.Context, _ string, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.vars, name)
	return nil
}

func (r *mapVarRepo) Snapshot() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[string]string, len(r.vars))
	for k, v := range r.vars {
		cp[k] = v
	}
	return cp
}

// sourceFetcher wraps HTTPFetcher to inject source headers, persisted cookies, and trusted Problem+JSON decoding.
type sourceFetcher struct {
	base       *fetcher.HTTPFetcher
	src        *BookSource
	dsrc       *domain.BookSource
	memCookies *script.MemoryCookieStore
	extraHdrs  map[string]string
}

func (f *sourceFetcher) Fetch(ctx context.Context, req domain.FetchRequest) (*domain.FetchResponse, error) {
	if req.Headers == nil {
		req.Headers = map[string]string{}
	}
	for k, v := range f.extraHdrs {
		if _, exists := req.Headers[k]; !exists {
			req.Headers[k] = v
		}
	}
	if f.dsrc != nil {
		if req.SourceKey == "" {
			req.SourceKey = f.dsrc.BookSourceURL
		}
		if req.ConcurrentRate == "" {
			req.ConcurrentRate = f.dsrc.ConcurrentRate
		}
		req.UseCookieJar = f.dsrc.EnabledCookieJar
	}
	// Always inject persisted per-domain cookies into outgoing requests regardless of enabledCookieJar,
	// merging so explicit request Cookie headers take precedence (matching upstream Legado AnalyzeUrl.kt:752-768).
	if f.memCookies != nil {
		if ck := f.memCookies.GetCookie(req.URL); ck != "" {
			cookieKey := "Cookie"
			existing := ""
			for k, v := range req.Headers {
				if strings.EqualFold(k, "Cookie") {
					cookieKey = k
					existing = v
					break
				}
			}
			if strings.TrimSpace(existing) == "" {
				req.Headers[cookieKey] = ck
			} else {
				merged := script.CookieToMap(ck)
				for k, v := range script.CookieToMap(existing) {
					merged[k] = v
				}
				req.Headers[cookieKey] = script.MapToCookie(merged)
			}
		}
	}
	// For trusted sources, allow non-2xx so we can decode structured RFC 9457 application/problem+json errors.
	wantProblemDecode := f.src != nil && f.src.IsTrusted && !req.AllowNonSuccess
	if wantProblemDecode {
		req.AllowNonSuccess = true
	}

	resp, err := f.base.Fetch(ctx, req)
	if err != nil {
		return nil, mapFetchError(err)
	}
	// Absorb response Set-Cookie headers ONLY when enabledCookieJar=true (matching upstream Legado).
	if f.memCookies != nil && f.src != nil && f.src.EnabledCookieJar && resp.Headers != nil {
		for _, sc := range resp.Headers.Values("Set-Cookie") {
			if part, _, _ := strings.Cut(sc, ";"); strings.Contains(part, "=") {
				f.memCookies.ReplaceCookie(resp.URL, strings.TrimSpace(part))
			}
		}
	}
	if wantProblemDecode && resp.StatusCode >= 400 {
		ct := strings.ToLower(resp.Headers.Get("Content-Type"))
		if strings.Contains(ct, "problem+json") || strings.Contains(ct, "application/json") {
			var prob UpstreamProblem
			if json.Unmarshal(resp.Body, &prob) == nil && prob.Code != "" {
				if prob.Status == 0 {
					prob.Status = resp.StatusCode
				}
				return nil, &prob
			}
		}
		return nil, &domain.UpstreamStatusError{StatusCode: resp.StatusCode}
	}
	return resp, nil
}

func mapFetchError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrUnsupportedBrowser) {
		return fmt.Errorf("%w: %v", ErrUnsupportedBrowser, err)
	}
	if errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, netutil.ErrBlocked) || errors.Is(err, domain.ErrFetchBlocked) {
		return fmt.Errorf("%w: %v", netutil.ErrBlocked, err)
	}
	return err
}

// sourceRuntime bundles the migrated domain/fetcher/script session for a single engine operation.
type sourceRuntime struct {
	src                  *BookSource
	dsrc                 *domain.BookSource
	baseURL              string
	vars                 *mapVarRepo
	sessCookies          *fetcher.SessionCookieStore
	memCookies           *script.MemoryCookieStore
	initialDomainCookies map[string]string
	seededDomainKeys     map[string]string
	infoMap              *script.InfoMap
	fetcher              *sourceFetcher
	rt                   *script.Runtime
	ps                   *script.PageSession
}

func (e *Engine) openRuntime(ctx context.Context, src *BookSource) (*sourceRuntime, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	dsrc, err := toDomainSource(src)
	if err != nil {
		return nil, err
	}
	for _, rawField := range []string{src.SearchURL, src.ExploreURL, src.Header} {
		if feat, ok := domain.DetectBrowserFeatureInText(rawField); ok {
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedBrowser, feat)
		}
	}

	vars := newMapVarRepo(src.Variables)
	sessCookies := fetcher.NewSessionCookieStore()
	memCookies := script.NewMemoryCookieStore(sessCookies)
	// Always seed persisted cookies into CookieStore regardless of enabledCookieJar (matching
	// upstream Legado AnalyzeUrl.kt:752-774 & CookieStore.kt:26-39); enabledCookieJar only gates
	// automatic saving of HTTP response Set-Cookie headers.
	seededKeys := map[string]string{}
	for host, rawCookie := range src.Cookies {
		if strings.TrimSpace(rawCookie) != "" {
			u := host
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				u = "https://" + host
			}
			memCookies.SetCookie(u, rawCookie)
			if dom := script.CookieDomain(u); dom != "" {
				if _, exists := seededKeys[dom]; !exists {
					seededKeys[dom] = host
				}
			}
		}
	}
	initialDomCookies := map[string]string{}
	for dom, cmap := range sessCookies.Domains() {
		initialDomCookies[dom] = script.MapToCookie(cmap)
	}

	extraHdrs := map[string]string{}
	if strings.TrimSpace(src.Header) != "" {
		rawHdr := strings.TrimSpace(src.Header)
		if !strings.HasPrefix(strings.ToLower(rawHdr), "@js:") && !strings.HasPrefix(strings.ToLower(rawHdr), "<js>") {
			for k, v := range urlrule.ParseHeaderObject(rawHdr) {
				extraHdrs[k] = fmt.Sprint(v)
			}
		}
	}

	sf := &sourceFetcher{
		base:       e.baseFetcherFor(src),
		src:        src,
		dsrc:       dsrc,
		memCookies: memCookies,
		extraHdrs:  extraHdrs,
	}

	infoMap := script.NewInfoMapStore(vars).Get(ctx, src.BookSourceURL)

	baseURL := sourceBaseURL(src.BookSourceURL)
	rt := script.NewRuntime(script.Policy{
		AllowLog:  true,
		Timeout:   defaultJSTimeout,
		SourceKey: src.BookSourceURL,
		BaseURL:   baseURL,
		Fetcher:   sf,
		Source:    dsrc,
		Cookie:    sessCookies,
		Cache:     e.cache,
		Variables: vars,
		InfoMap:   infoMap,
	})
	ps, err := rt.NewPageSession(ctx, dsrc)
	if err != nil {
		return nil, mapScriptError(err)
	}

	// Evaluate JS-backed source.header if configured.
	if rawHdr := strings.TrimSpace(src.Header); strings.HasPrefix(strings.ToLower(rawHdr), "@js:") || strings.HasPrefix(strings.ToLower(rawHdr), "<js>") {
		hdrCode := stripJSWrapper(rawHdr)
		if val, jerr := ps.EvalWithBindings(ctx, hdrCode, script.Bindings{"source": dsrc, "baseUrl": baseURL}); jerr == nil && val != nil {
			for k, v := range urlrule.ParseHeaderObject(fmt.Sprint(val)) {
				sf.extraHdrs[k] = fmt.Sprint(v)
			}
		}
	}

	return &sourceRuntime{
		src:                  src,
		dsrc:                 dsrc,
		baseURL:              baseURL,
		vars:                 vars,
		sessCookies:          sessCookies,
		memCookies:           memCookies,
		initialDomainCookies: initialDomCookies,
		seededDomainKeys:     seededKeys,
		infoMap:              infoMap,
		fetcher:              sf,
		rt:                   rt,
		ps:                   ps,
	}, nil
}

func (sr *sourceRuntime) Close() {
	if sr == nil {
		return
	}
	if sr.src != nil {
		st := sr.snapshotState()
		sr.src.Cookies = st.Cookies
		sr.src.Variables = st.Variables
	}
	if sr.ps != nil {
		sr.ps.Close()
	}
}

func (sr *sourceRuntime) snapshotState() SourceState {
	cookies := copyMap(sr.src.Cookies)
	if sr.sessCookies != nil {
		currentDomains := sr.sessCookies.Domains()
		baseHost := ""
		baseDom := ""
		if u, err := url.Parse(sr.baseURL); err == nil && u.Hostname() != "" {
			baseHost = u.Hostname()
			baseDom = script.CookieDomain(sr.baseURL)
		}
		// Remove keys for any seeded domain cleared via cookie.removeCookie / setCookie("").
		for dom := range sr.initialDomainCookies {
			if _, ok := currentDomains[dom]; !ok {
				for host := range cookies {
					u := host
					if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
						u = "https://" + host
					}
					if script.CookieDomain(u) == dom {
						delete(cookies, host)
					}
				}
			}
		}
		// Persist any domain whose cookies were added or modified (via Set-Cookie when
		// enabledCookieJar=true or explicit JS cookie.setCookie/replaceCookie).
		for dom, cmap := range currentDomains {
			val := script.MapToCookie(cmap)
			if val == "" || val == sr.initialDomainCookies[dom] {
				continue
			}
			key := sr.seededDomainKeys[dom]
			if key == "" {
				if baseHost != "" && dom == baseDom {
					key = baseHost
				} else {
					key = dom
				}
			}
			cookies[key] = val
		}
	}
	return SourceState{
		Cookies:   cookies,
		Variables: sr.vars.Snapshot(),
	}
}

func mapScriptError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrUnsupportedBrowser) || strings.Contains(strings.ToLower(err.Error()), "unsupported_browser") || strings.Contains(strings.ToLower(err.Error()), "webview") {
		return fmt.Errorf("%w: %v", ErrUnsupportedBrowser, err)
	}
	return mapFetchError(err)
}

func sourceBaseURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	return u.Scheme + "://" + u.Host
}

func stripJSWrapper(s string) string {
	t := strings.TrimSpace(s)
	low := strings.ToLower(t)
	if strings.HasPrefix(low, "@js:") {
		return strings.TrimSpace(t[4:])
	}
	if strings.HasPrefix(low, "<js>") {
		end := strings.LastIndex(low, "</js>")
		if end > 4 {
			return strings.TrimSpace(t[4:end])
		}
		return strings.TrimSpace(t[4:])
	}
	return t
}

// isURLTrusted reports whether rawURL matches Engine's configured trustedHosts allowlist.
func (e *Engine) isURLTrusted(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	guard := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         e.trustedHosts,
	})
	return guard.IsTrustedURL(u)
}

// FetchRuleSub fetches a RuleSub subscription URL and executes optional sub.JS transformation
// entirely inside the isolated worker engine.
func (e *Engine) FetchRuleSub(ctx context.Context, sub RuleSub) ([]byte, error) {
	res, err := e.FetchRuleSubWithMeta(ctx, sub)
	if err != nil {
		return nil, err
	}
	return res.Raw, nil
}

// FetchRuleSubWithMeta fetches a RuleSub subscription URL with conditional If-None-Match support
// and enforces a strict 16 MiB cap when sub.JS is set (or 64 MiB for plain JSON feeds).
func (e *Engine) FetchRuleSubWithMeta(ctx context.Context, sub RuleSub) (RuleSubFetchResult, error) {
	subName := strings.TrimSpace(sub.Name)
	if subName == "" {
		subName = "rule-sub"
	}
	dummy := &BookSource{
		BookSourceURL:  sub.URL,
		BookSourceName: subName,
		IsTrusted:      sub.IsTrusted && e.isURLTrusted(sub.URL),
	}
	hasJS := strings.TrimSpace(sub.JS) != ""
	limit := int64(maxRuleSubBodyBytes)
	if hasJS {
		// Prevent worker OOM from combining 64 MiB download + goja UTF-16 string copy.
		limit = maxRuleSubJSBodyBytes
	}
	var extraHeaders map[string]string
	allowNotModified := false
	if etag := strings.TrimSpace(sub.ETag); etag != "" {
		extraHeaders = map[string]string{"If-None-Match": etag}
		allowNotModified = true
	}
	resp, err := e.fetchURLResponseWithPolicy(ctx, dummy, sub.URL, limit, ruleSubHTTPTimeout, extraHeaders, allowNotModified)
	if err != nil {
		return RuleSubFetchResult{}, err
	}
	respETag := strings.TrimSpace(resp.Headers.Get("ETag"))
	if resp.StatusCode == http.StatusNotModified {
		if respETag == "" {
			respETag = strings.TrimSpace(sub.ETag)
		}
		return RuleSubFetchResult{ETag: respETag, NotModified: true}, nil
	}
	raw := resp.Body
	if hasJS {
		transformed, jerr := e.EvalRuleSubJS(ctx, sub, string(raw))
		if jerr != nil {
			return RuleSubFetchResult{}, fmt.Errorf("rule sub js: %w", jerr)
		}
		if int64(len(transformed)) > maxRuleSubJSBodyBytes {
			return RuleSubFetchResult{}, fmt.Errorf("rule sub js output exceeds %d bytes limit", maxRuleSubJSBodyBytes)
		}
		if strings.TrimSpace(transformed) != "" {
			raw = []byte(transformed)
		}
	}
	return RuleSubFetchResult{Raw: raw, ETag: respETag}, nil
}

// FetchURL performs a single SSRF-guarded fetch using the source's policy and headers.
func (e *Engine) FetchURL(ctx context.Context, src *BookSource, rawURL string, maxBytes int64) ([]byte, string, error) {
	resp, err := e.fetchURLResponseWithPolicy(ctx, src, rawURL, maxBytes, 0, nil, false)
	if err != nil {
		return nil, "", err
	}
	body := resp.Body
	if maxBytes > 0 && int64(len(body)) > maxBytes {
		body = body[:maxBytes]
	}
	return body, resp.Headers.Get("Content-Type"), nil
}

func (e *Engine) fetchURLResponseWithPolicy(ctx context.Context, src *BookSource, rawURL string, maxBytes int64, timeout time.Duration, extraHeaders map[string]string, allowNotModified bool) (*domain.FetchResponse, error) {
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close()
	req, err := urlrule.BuildRequest(ctx, rawURL, sr.baseURL, domain.FetchRequest{
		Headers:          extraHeaders,
		SourceKey:        src.BookSourceURL,
		ConcurrentRate:   src.ConcurrentRate,
		UseCookieJar:     src.EnabledCookieJar,
		MaxBodyBytes:     maxBytes,
		Timeout:          timeout,
		AllowNotModified: allowNotModified,
	}, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	if maxBytes > 0 && (req.MaxBodyBytes <= 0 || req.MaxBodyBytes > maxBytes) {
		req.MaxBodyBytes = maxBytes
	}
	if timeout > 0 && req.Timeout <= 0 {
		req.Timeout = timeout
	}
	resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	return resp, nil
}

// IsDynamicExploreURL reports whether exploreURL requires JS evaluation (`@js:` / `<js>`).
func IsDynamicExploreURL(exploreURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(exploreURL))
	return strings.HasPrefix(lower, "@js:") || strings.HasPrefix(lower, "<js>")
}

// ParseStaticExploreKinds parses non-JS exploreUrl strings in pure Go without spawning JS execution.
// When exploreUrl requires JS evaluation it returns (nil, false).
func ParseStaticExploreKinds(exploreURL string) ([]ExploreKind, bool) {
	raw := strings.TrimSpace(exploreURL)
	if raw == "" {
		return nil, true
	}
	if IsDynamicExploreURL(raw) {
		return nil, false
	}
	return parseExploreKindsText(raw), true
}

// ExploreKinds parses exploreUrl into standard upstream Legado ExploreKind items (5 types + FlexChildStyle).
func (e *Engine) ExploreKinds(ctx context.Context, src *BookSource) ([]ExploreKind, error) {
	if src == nil || strings.TrimSpace(src.ExploreURL) == "" {
		return nil, nil
	}
	raw := strings.TrimSpace(src.ExploreURL)
	if !IsDynamicExploreURL(raw) {
		return parseExploreKindsText(raw), nil
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close()

	val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, "explore"), stripJSWrapper(raw), script.Bindings{
		"source":  sr.dsrc,
		"baseUrl": sr.baseURL,
	})
	if err != nil {
		return nil, mapScriptError(err)
	}
	raw = strings.TrimSpace(scriptValToString(val))
	return parseExploreKindsText(raw), nil
}

func parseExploreKindsText(raw string) []ExploreKind {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var kinds []ExploreKind
		if err := json.Unmarshal([]byte(raw), &kinds); err == nil {
			for i := range kinds {
				if kinds[i].Type == "" {
					kinds[i].Type = "url"
				}
			}
			return kinds
		}
	}

	var kinds []ExploreKind
	for _, line := range strings.Split(strings.ReplaceAll(raw, "&&", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		title, u, ok := strings.Cut(line, "::")
		if ok {
			kinds = append(kinds, ExploreKind{Title: strings.TrimSpace(title), URL: strings.TrimSpace(u), Type: "url"})
		} else {
			kinds = append(kinds, ExploreKind{Title: line, Type: "text"})
		}
	}
	return kinds
}

// Search executes a Legado book search using either mainJs or searchUrl + ruleSearch.
func (e *Engine) Search(ctx context.Context, src *BookSource, key string, page int) ([]SearchBook, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	if page < 1 {
		page = 1
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close()

	if strings.TrimSpace(src.MainJS) != "" {
		return sr.callMainJSList(script.WithStage(ctx, "search"), "search", map[string]any{"key": key, "page": page})
	}
	if strings.TrimSpace(src.SearchURL) == "" {
		return nil, nil
	}
	rendered, err := sr.renderTemplateURL(ctx, src.SearchURL, "search", key, page)
	if err != nil {
		return nil, err
	}
	req, err := urlrule.BuildRequest(ctx, rendered, sr.baseURL, domain.FetchRequest{
		SourceKey:      src.BookSourceURL,
		ConcurrentRate: src.ConcurrentRate,
		UseCookieJar:   src.EnabledCookieJar,
	}, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	return sr.parseBookList(script.WithStage(ctx, "search"), resp.Body, resp.URL, src.RuleSearch)
}

// Explore fetches one Legado explore category feed using mainJs or exploreUrl + ruleExplore/ruleSearch.
func (e *Engine) Explore(ctx context.Context, src *BookSource, exploreURL string, page int) ([]SearchBook, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	if page < 1 {
		page = 1
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close()

	if strings.TrimSpace(src.MainJS) != "" {
		return sr.callMainJSList(script.WithStage(ctx, "explore"), "getExplore", map[string]any{"url": exploreURL, "page": page})
	}
	rendered, err := sr.renderTemplateURL(ctx, exploreURL, "explore", "", page)
	if err != nil {
		return nil, err
	}
	req, err := urlrule.BuildRequest(ctx, rendered, sr.baseURL, domain.FetchRequest{
		SourceKey:      src.BookSourceURL,
		ConcurrentRate: src.ConcurrentRate,
		UseCookieJar:   src.EnabledCookieJar,
	}, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
	if err != nil {
		return nil, mapScriptError(err)
	}
	r := src.RuleExplore
	if r == nil || r.BookList == "" {
		r = src.RuleSearch
	}
	return sr.parseBookList(script.WithStage(ctx, "explore"), resp.Body, resp.URL, r)
}

// BookInfo resolves detailed metadata, tocUrl (type=0), downloadUrls (type=3), and bookVariable.
func (e *Engine) BookInfo(ctx context.Context, src *BookSource, bookURL string) (BookInfo, error) {
	if src == nil {
		return BookInfo{}, errors.New("legado: source is nil")
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return BookInfo{}, err
	}
	defer sr.Close()

	savedBookVar := ""
	if src.Variables != nil {
		savedBookVar = src.Variables["bookVar:"+bookURL]
	}

	if strings.TrimSpace(src.MainJS) != "" {
		bookObj := map[string]any{
			"bookUrl":  bookURL,
			"origin":   src.BookSourceURL,
			"variable": savedBookVar,
		}
		raw, err := sr.callMainJS(script.WithStage(ctx, "bookInfo"), "getBookInfo", bookObj)
		if err != nil {
			return BookInfo{}, err
		}
		var info BookInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			return BookInfo{}, fmt.Errorf("mainJs getBookInfo json: %w", err)
		}
		if info.BookURL == "" {
			info.BookURL = bookURL
		}
		info.SourceType = src.BookSourceType
		if info.Variable != "" {
			_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+info.BookURL, info.Variable)
		}
		return info, nil
	}

	req, err := urlrule.BuildRequest(ctx, bookURL, sr.baseURL, domain.FetchRequest{
		SourceKey:      src.BookSourceURL,
		ConcurrentRate: src.ConcurrentRate,
		UseCookieJar:   src.EnabledCookieJar,
	}, sr.ps.Eval)
	if err != nil {
		return BookInfo{}, mapScriptError(err)
	}
	resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
	if err != nil {
		return BookInfo{}, mapScriptError(err)
	}

	dbook := &domain.Book{
		BookURL:    bookURL,
		Origin:     src.BookSourceURL,
		OriginName: src.BookSourceName,
		Type:       src.BookSourceType,
		Variable:   savedBookVar,
		InfoHTML:   string(resp.Body),
	}
	analyzer := rule.NewAnalyzer(rule.Context{
		BaseURL:     resp.URL,
		RedirectURL: resp.URL,
		SourceURL:   src.BookSourceURL,
		Script:      sr.ps,
		Book:        dbook,
		Source:      sr.dsrc,
	})
	var input any = string(resp.Body)
	r := src.RuleBookInfo
	if r == nil {
		r = &BookInfoRule{}
	}
	if strings.TrimSpace(r.Init) != "" {
		if initVal, ierr := analyzer.GetStringRaw(script.WithStage(ctx, "bookInfo"), r.Init, input); ierr == nil && initVal != "" {
			input = initVal
		}
	}

	info := BookInfo{
		BookURL:    bookURL,
		SourceType: src.BookSourceType,
	}
	stageCtx := script.WithStage(ctx, "bookInfo")
	if v, _ := analyzer.GetString(stageCtx, r.Name, input); v != "" {
		info.Name = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetString(stageCtx, r.Author, input); v != "" {
		info.Author = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetString(stageCtx, r.Kind, input); v != "" {
		info.Kind = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetString(stageCtx, r.Intro, input); v != "" {
		info.Intro = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetString(stageCtx, r.WordCount, input); v != "" {
		info.WordCount = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetString(stageCtx, r.LastChapter, input); v != "" {
		info.LastChapter = strings.TrimSpace(v)
	}
	if v, _ := analyzer.GetURL(stageCtx, r.CoverURL, input); v != "" {
		info.CoverURL = v
	}
	if v, _ := analyzer.GetURL(stageCtx, r.TocURL, input); v != "" {
		info.TocURL = v
	} else {
		info.TocURL = resp.URL
	}
	if strings.TrimSpace(r.DownloadURLs) != "" {
		urls, _ := analyzer.GetURLList(stageCtx, r.DownloadURLs, input)
		for _, u := range urls {
			if strings.TrimSpace(u) != "" {
				info.DownloadURLs = append(info.DownloadURLs, strings.TrimSpace(u))
			}
		}
	}
	if dbook.Variable != "" {
		info.Variable = dbook.Variable
		_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+bookURL, dbook.Variable)
	}
	return info, nil
}

// Toc extracts the ordered chapter list using mainJs getChapters(book) or ruleToc (with nextTocUrl pagination).
func (e *Engine) Toc(ctx context.Context, src *BookSource, tocURL string, bookOpt ...*BookInfo) ([]Chapter, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close()

	var book *BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}

	if strings.TrimSpace(src.MainJS) != "" {
		bookObj := buildMainJSBookArg(src, book, tocURL)
		raw, err := sr.callMainJS(script.WithStage(ctx, "toc"), "getChapters", bookObj)
		if err != nil {
			return nil, err
		}
		var rows []struct {
			Title    string `json:"title"`
			Name     string `json:"name"`
			URL      string `json:"url"`
			IsVolume bool   `json:"isVolume"`
		}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			return nil, fmt.Errorf("mainJs getChapters json: %w", err)
		}
		out := make([]Chapter, 0, len(rows))
		for i, row := range rows {
			title := strings.TrimSpace(row.Title)
			if title == "" {
				title = strings.TrimSpace(row.Name)
			}
			out = append(out, Chapter{
				Index:    i,
				Title:    title,
				URL:      urlrule.Absolute(tocURL, strings.TrimSpace(row.URL)),
				IsVolume: row.IsVolume,
			})
		}
		return out, nil
	}

	r := src.RuleToc
	if r == nil || strings.TrimSpace(r.ChapterList) == "" {
		return nil, nil
	}
	listRule, reverse := rule.NormalizeListRule(r.ChapterList)

	dbook := toDomainBook(src, book, tocURL)
	visited := map[string]bool{}
	nextURL := tocURL
	var chapters []Chapter

	for page := 0; page < maxTocPages && nextURL != "" && !visited[nextURL]; page++ {
		visited[nextURL] = true
		req, err := urlrule.BuildRequest(ctx, nextURL, sr.baseURL, domain.FetchRequest{
			SourceKey:      src.BookSourceURL,
			ConcurrentRate: src.ConcurrentRate,
			UseCookieJar:   src.EnabledCookieJar,
		}, sr.ps.Eval)
		if err != nil {
			return nil, mapScriptError(err)
		}
		resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
		if err != nil {
			return nil, mapScriptError(err)
		}
		stageCtx := script.WithStage(ctx, "toc")
		analyzer := rule.NewAnalyzer(rule.Context{
			BaseURL:     resp.URL,
			RedirectURL: resp.URL,
			SourceURL:   src.BookSourceURL,
			Script:      sr.ps,
			Book:        dbook,
			Source:      sr.dsrc,
		})
		elems, err := analyzer.GetElements(stageCtx, listRule, string(resp.Body))
		if err != nil {
			return nil, mapScriptError(err)
		}
		for _, el := range elems {
			title, _ := analyzer.GetString(stageCtx, r.ChapterName, el)
			title = strings.TrimSpace(title)
			if title == "" {
				continue
			}
			chURL, _ := analyzer.GetURL(stageCtx, r.ChapterURL, el)
			isVol := false
			if strings.TrimSpace(r.IsVolume) != "" {
				v, _ := analyzer.GetString(stageCtx, r.IsVolume, el)
				v = strings.TrimSpace(strings.ToLower(v))
				isVol = v == "true" || v == "1"
			}
			chapters = append(chapters, Chapter{
				Index:    len(chapters),
				Title:    title,
				URL:      chURL,
				IsVolume: isVol,
			})
		}
		nextURL = ""
		if strings.TrimSpace(r.NextTocURL) != "" {
			if nu, _ := analyzer.GetURL(stageCtx, r.NextTocURL, string(resp.Body)); nu != "" && !visited[nu] {
				nextURL = nu
			}
		}
	}

	if reverse && len(chapters) > 1 {
		for i, j := 0, len(chapters)-1; i < j; i, j = i+1, j-1 {
			chapters[i], chapters[j] = chapters[j], chapters[i]
		}
		for i := range chapters {
			chapters[i].Index = i
		}
	}
	if dbook.Variable != "" && dbook.BookURL != "" {
		_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+dbook.BookURL, dbook.Variable)
	}
	return chapters, nil
}

// Chapter fetches and cleans a single chapter using mainJs getContent(chapter, book, nextChapterUrl)
// or ruleContent (with nextContentUrl multi-page pagination and replaceRegex).
func (e *Engine) Chapter(ctx context.Context, src *BookSource, chapterURL, nextChapterURL string, bookOpt ...*BookInfo) (string, error) {
	if src == nil {
		return "", errors.New("legado: source is nil")
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return "", err
	}
	defer sr.Close()

	var book *BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}

	if strings.TrimSpace(src.MainJS) != "" {
		chArg := map[string]any{"url": chapterURL}
		bookArg := buildMainJSBookArg(src, book, "")
		return sr.callMainJS(script.WithStage(ctx, "content"), "getContent", chArg, bookArg, nextChapterURL)
	}

	r := src.RuleContent
	if r == nil || strings.TrimSpace(r.Content) == "" {
		return "", nil
	}

	dbook := toDomainBook(src, book, "")
	dch := &domain.BookChapter{URL: chapterURL, BaseURL: sr.baseURL, BookURL: dbook.BookURL}

	visited := map[string]bool{}
	curURL := chapterURL
	var parts []string

	for page := 0; page < maxContentPages && curURL != "" && !visited[curURL]; page++ {
		visited[curURL] = true
		req, err := urlrule.BuildRequest(ctx, curURL, sr.baseURL, domain.FetchRequest{
			SourceKey:      src.BookSourceURL,
			ConcurrentRate: src.ConcurrentRate,
			UseCookieJar:   src.EnabledCookieJar,
			// Chapter pages are idempotent GETs: two fetcher-level retries absorb transient
			// EOF/429/5xx blips. A url option `retry` still overrides this value.
			Retry: 2,
		}, sr.ps.Eval)
		if err != nil {
			return "", mapScriptError(err)
		}
		resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
		if err != nil {
			return "", mapScriptError(err)
		}
		stageCtx := script.WithStage(ctx, "content")
		analyzer := rule.NewAnalyzer(rule.Context{
			BaseURL:     resp.URL,
			RedirectURL: resp.URL,
			SourceURL:   src.BookSourceURL,
			Script:      sr.ps,
			Book:        dbook,
			Chapter:     dch,
			Source:      sr.dsrc,
		})
		rawPart, err := analyzer.GetString(stageCtx, r.Content, string(resp.Body))
		if err != nil {
			return "", mapScriptError(err)
		}
		cleaned := cleanChapterText(rawPart)
		if cleaned != "" {
			parts = append(parts, cleaned)
		}
		curURL = ""
		if strings.TrimSpace(r.NextContentURL) != "" {
			nu, _ := analyzer.GetURL(stageCtx, r.NextContentURL, string(resp.Body))
			if nu != "" && nu != nextChapterURL && !visited[nu] {
				curURL = nu
			}
		}
	}

	text := strings.Join(parts, "\n\n")
	if rr := strings.TrimSpace(r.ReplaceRegex); rr != "" {
		text = applyInlineReplaceRegex(text, rr)
	}
	if dbook.Variable != "" && dbook.BookURL != "" {
		_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+dbook.BookURL, dbook.Variable)
	}
	return strings.TrimSpace(text), nil
}

// ChapterBatch fetches multiple chapters, invoking mainJs getContents(chapters, book) when available.
func (e *Engine) ChapterBatch(ctx context.Context, src *BookSource, bookURL string, chapters []Chapter, bookOpt ...*BookInfo) (map[string]string, error) {
	if src == nil || len(chapters) == 0 {
		return map[string]string{}, nil
	}
	var book *BookInfo
	if len(bookOpt) > 0 && bookOpt[0] != nil {
		book = bookOpt[0]
	} else if bookURL != "" {
		book = &BookInfo{BookURL: bookURL}
	}

	if strings.TrimSpace(src.MainJS) != "" {
		sr, err := e.openRuntime(ctx, src)
		if err != nil {
			return nil, err
		}
		defer sr.Close()

		bookArg := buildMainJSBookArg(src, book, "")
		chArgs := make([]map[string]any, 0, len(chapters))
		for _, ch := range chapters {
			chArgs = append(chArgs, map[string]any{"index": ch.Index, "title": ch.Title, "url": ch.URL})
		}
		for _, fnName := range []string{"getContents", "getContentBatch"} {
			raw, berr := sr.callMainJSOptional(script.WithStage(ctx, "content"), fnName, chArgs, bookArg)
			if berr != nil {
				continue
			}
			out := make(map[string]string, len(chapters))
			if raw != "" {
				var byURL map[string]string
				if json.Unmarshal([]byte(raw), &byURL) == nil {
					for k, v := range byURL {
						if v != "" {
							out[k] = v
						}
					}
				} else {
					var arr []string
					if json.Unmarshal([]byte(raw), &arr) == nil {
						for i, text := range arr {
							if i < len(chapters) && text != "" {
								out[chapters[i].URL] = text
							}
						}
					}
				}
			}
			// Merge any chapter text populated via java.cacheContent(url, text).
			for _, ch := range chapters {
				if out[ch.URL] == "" {
					if cached, ok := e.cache.Get(src.BookSourceURL, "chapter_cache:"+ch.URL); ok && cached != "" {
						out[ch.URL] = cached
					}
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}

	out := make(map[string]string, len(chapters))
	for i, ch := range chapters {
		nextURL := ""
		if i+1 < len(chapters) {
			nextURL = chapters[i+1].URL
		}
		txt, err := e.Chapter(ctx, src, ch.URL, nextURL, book)
		if err != nil {
			return nil, err
		}
		out[ch.URL] = txt
	}
	return out, nil
}

// LoginUI evaluates dynamic loginUi JS (or mainJs loginUi()) or parses static RowUI JSON along with persisted infoMap values.
// Malformed JS-object literals and bare web login URLs degrade to Unsupported instead of a 502.
func (e *Engine) LoginUI(ctx context.Context, src *BookSource) (LoginUIResult, error) {
	if src == nil {
		return LoginUIResult{Rows: []RowUI{}, InfoMap: map[string]string{}}, nil
	}
	raw := strings.TrimSpace(src.LoginUI)
	mainJS := strings.TrimSpace(src.MainJS)
	if raw == "" && mainJS == "" {
		if u := strings.TrimSpace(src.LoginURL); u != "" {
			return LoginUIResult{
				Rows: []RowUI{}, InfoMap: map[string]string{},
				Unsupported: true, LoginURL: u, Message: "this source uses a web login page",
			}, nil
		}
		return LoginUIResult{Rows: []RowUI{}, InfoMap: map[string]string{}}, nil
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return LoginUIResult{}, err
	}
	defer sr.Close()

	if raw == "" && mainJS != "" {
		raw, err = sr.callMainJSOptional(script.WithStage(ctx, "login"), "loginUi")
		if err != nil {
			return LoginUIResult{}, err
		}
		raw = strings.TrimSpace(raw)
	} else if strings.HasPrefix(strings.ToLower(raw), "@js:") || strings.HasPrefix(strings.ToLower(raw), "<js>") {
		val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, "login"), stripJSWrapper(raw), script.Bindings{
			"source":  sr.dsrc,
			"baseUrl": sr.baseURL,
		})
		if err != nil {
			return LoginUIResult{}, mapScriptError(err)
		}
		raw = strings.TrimSpace(scriptValToString(val))
	}

	infoMap := sr.infoMap.Snapshot()
	if infoMap == nil {
		infoMap = map[string]string{}
	}
	if raw == "" {
		return LoginUIResult{Rows: []RowUI{}, InfoMap: infoMap}, nil
	}
	if looksLikeLoginURL(raw) {
		return LoginUIResult{
			Rows: []RowUI{}, InfoMap: infoMap,
			Unsupported: true, LoginURL: raw, Message: "this source uses a web login page",
		}, nil
	}

	var rows []RowUI
	parsed := json.Unmarshal([]byte(raw), &rows) == nil
	if !parsed && len(raw) <= 256<<10 {
		// Sources commonly use JS object literals (unquoted keys, trailing commas); evaluate them
		// inside the existing Goja sandbox and JSON-encode the result.
		val, verr := sr.ps.EvalWithBindings(script.WithStage(ctx, "login"), "JSON.stringify(("+raw+"))", script.Bindings{
			"source":  sr.dsrc,
			"baseUrl": sr.baseURL,
		})
		if verr == nil {
			parsed = json.Unmarshal([]byte(scriptValToString(val)), &rows) == nil
		}
	}
	if !parsed {
		return LoginUIResult{
			Rows: []RowUI{}, InfoMap: infoMap,
			Unsupported: true, Message: "this source's login UI could not be parsed",
		}, nil
	}
	if len(rows) > 64 {
		rows = rows[:64]
	}
	if rows == nil {
		rows = []RowUI{}
	}
	for _, r := range rows {
		if strings.EqualFold(strings.TrimSpace(r.Type), "image") {
			return LoginUIResult{
				Rows: rows, InfoMap: infoMap,
				Unsupported: true, Message: "this source requires an image captcha, which is not supported in this app",
			}, nil
		}
	}
	return LoginUIResult{Rows: rows, InfoMap: infoMap}, nil
}

// looksLikeLoginURL matches a loginUi value that is just a web login page URL.
func looksLikeLoginURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return false
	}
	return !strings.ContainsAny(lower, " \t\r\n")
}

// RunLoginAction persists infoMap inputs, runs login action JS inside the full Goja sandbox,
// and returns the resulting SourceState (updated cookies & variables).
func (e *Engine) RunLoginAction(ctx context.Context, src *BookSource, infoMap map[string]string, actionJS string) (LoginActionResult, error) {
	if src == nil {
		return LoginActionResult{}, errors.New("legado: source is nil")
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return LoginActionResult{}, err
	}
	defer sr.Close()

	if len(infoMap) > 0 {
		for k, v := range infoMap {
			_, _ = sr.infoMap.TryPut(k, v)
		}
		if rawInfo, err := json.Marshal(infoMap); err == nil {
			_ = sr.vars.PutVariable(ctx, src.BookSourceURL, domain.VariableNameLoginInfo, string(rawInfo))
		}
	}

	code := strings.TrimSpace(actionJS)
	if code == "" {
		code = strings.TrimSpace(src.LoginURL)
	}
	if code == "" {
		code = strings.TrimSpace(src.LoginCheckJS)
	}
	var msg string
	if code != "" {
		execCode := stripJSWrapper(code)
		if strings.TrimSpace(src.MainJS) != "" {
			execCode = src.MainJS + "\n" + execCode
		}
		val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, "login"), execCode, script.Bindings{
			"source":  sr.dsrc,
			"baseUrl": sr.baseURL,
			"result":  infoMap,
		})
		if err != nil {
			return LoginActionResult{}, mapScriptError(err)
		}
		msg = strings.TrimSpace(scriptValToString(val))
	}
	return LoginActionResult{
		Message: msg,
		State:   sr.snapshotState(),
	}, nil
}

// EvalRuleSubJS runs optional RuleSub.js transformation inside the Goja sandbox.
func (e *Engine) EvalRuleSubJS(ctx context.Context, sub RuleSub, rawBody string) (string, error) {
	code := strings.TrimSpace(sub.JS)
	if code == "" {
		return rawBody, nil
	}
	if int64(len(rawBody)) > maxRuleSubJSBodyBytes {
		return "", fmt.Errorf("rule sub js input (%d bytes) exceeds %d byte limit", len(rawBody), maxRuleSubJSBodyBytes)
	}
	tmpSrc := &BookSource{
		BookSourceURL:  sub.URL,
		BookSourceName: sub.Name,
		IsTrusted:      sub.IsTrusted,
	}
	sr, err := e.openRuntime(ctx, tmpSrc)
	if err != nil {
		return "", err
	}
	defer sr.Close()
	val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, "ruleSub"), stripJSWrapper(code), script.Bindings{
		"result":  rawBody,
		"baseUrl": sub.URL,
	})
	if err != nil {
		return "", mapScriptError(err)
	}
	return scriptValToString(val), nil
}

// FetchCover downloads a cover image via the SSRF-guarded fetcher and optionally runs coverDecodeJs.
func (e *Engine) FetchCover(ctx context.Context, src *BookSource, coverURL string) (CoverResult, error) {
	if src == nil {
		src = &BookSource{BookSourceURL: coverURL, BookSourceName: "cover"}
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return CoverResult{}, err
	}
	defer sr.Close()

	req, err := urlrule.BuildRequest(ctx, coverURL, sr.baseURL, domain.FetchRequest{
		SourceKey:      src.BookSourceURL,
		ConcurrentRate: src.ConcurrentRate,
		UseCookieJar:   src.EnabledCookieJar,
	}, sr.ps.Eval)
	if err != nil {
		return CoverResult{}, mapScriptError(err)
	}
	resp, err := urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
	if err != nil {
		return CoverResult{}, mapScriptError(err)
	}
	data := resp.Body
	ct := resp.Headers.Get("Content-Type")

	if decodeJS := strings.TrimSpace(src.CoverDecodeJS); decodeJS != "" {
		val, derr := sr.ps.EvalWithBindings(script.WithStage(ctx, "cover"), stripJSWrapper(decodeJS), script.Bindings{
			"src":     coverURL,
			"result":  base64.StdEncoding.EncodeToString(data),
			"baseUrl": sr.baseURL,
			"source":  sr.dsrc,
		})
		if derr != nil {
			return CoverResult{}, mapScriptError(derr)
		}
		if s := strings.TrimSpace(scriptValToString(val)); s != "" {
			if decoded, berr := base64.StdEncoding.DecodeString(s); berr == nil && len(decoded) > 0 {
				data = decoded
				ct = http.DetectContentType(data)
			}
		}
	}
	if ct == "" || !strings.HasPrefix(strings.ToLower(ct), "image/") {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") || ct == "" {
			ct = detected
		}
	}
	return CoverResult{Data: data, ContentType: ct}, nil
}

// EvalJS evaluates standalone JavaScript inside the hardened Goja sandbox (used in tests and OOM checks).
func (e *Engine) EvalJS(ctx context.Context, code string) (string, error) {
	rt := script.NewRuntime(script.Policy{
		AllowLog: true,
		Timeout:  defaultJSTimeout,
		Cache:    e.cache,
	})
	val, err := rt.Eval(ctx, code, nil)
	if err != nil {
		return "", mapScriptError(err)
	}
	return scriptValToString(val), nil
}

func (sr *sourceRuntime) parseBookList(ctx context.Context, raw []byte, baseURL string, r *SearchRule) ([]SearchBook, error) {
	if r == nil || strings.TrimSpace(r.BookList) == "" {
		return nil, nil
	}
	listRule, reverse := rule.NormalizeListRule(r.BookList)
	analyzer := rule.NewAnalyzer(rule.Context{
		BaseURL:     baseURL,
		RedirectURL: baseURL,
		SourceURL:   sr.src.BookSourceURL,
		Script:      sr.ps,
		Source:      sr.dsrc,
	})
	elems, err := analyzer.GetElements(ctx, listRule, string(raw))
	if err != nil {
		return nil, mapScriptError(err)
	}
	out := make([]SearchBook, 0, len(elems))
	for _, el := range elems {
		name, _ := analyzer.GetString(ctx, r.Name, el)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		author, _ := analyzer.GetString(ctx, r.Author, el)
		kind, _ := analyzer.GetString(ctx, r.Kind, el)
		intro, _ := analyzer.GetString(ctx, r.Intro, el)
		cover, _ := analyzer.GetURL(ctx, r.CoverURL, el)
		if cover != "" && (cover == baseURL || cover == sr.baseURL) {
			// A cover that points at the search/book page is a fabricated fallback, not an image.
			cover = ""
		}
		wordCount, _ := analyzer.GetString(ctx, r.WordCount, el)
		lastCh, _ := analyzer.GetString(ctx, r.LastChapter, el)
		bookURL, _ := analyzer.GetURL(ctx, r.BookURL, el)
		out = append(out, SearchBook{
			Name:        name,
			Author:      strings.TrimSpace(author),
			Kind:        strings.TrimSpace(kind),
			Intro:       strings.TrimSpace(intro),
			CoverURL:    cover,
			WordCount:   strings.TrimSpace(wordCount),
			LastChapter: strings.TrimSpace(lastCh),
			BookURL:     bookURL,
			SourceID:    sr.src.SourceID,
			SourceName:  sr.src.BookSourceName,
			SourceType:  sr.src.BookSourceType,
		})
	}
	if reverse && len(out) > 1 {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

func (sr *sourceRuntime) renderTemplateURL(ctx context.Context, rawTemplate, stage, keyword string, page int) (string, error) {
	if page < 1 {
		page = 1
	}
	out := strings.TrimSpace(rawTemplate)
	if feat, ok := domain.DetectBrowserFeatureInText(out); ok {
		return "", fmt.Errorf("%w: %s", ErrUnsupportedBrowser, feat)
	}
	bindings := script.Bindings{
		"key":     keyword,
		"page":    page,
		"result":  out,
		"source":  sr.dsrc,
		"baseUrl": sr.baseURL,
	}

	// Execute embedded <js>...</js> or @js:... in URL templates.
	if matches := urlJSSegment.FindAllStringSubmatchIndex(out, -1); len(matches) > 0 {
		start := 0
		res := out
		for _, m := range matches {
			if m[0] > start {
				prefix := strings.TrimSpace(out[start:m[0]])
				if prefix != "" {
					res = strings.ReplaceAll(prefix, "@result", res)
				}
			}
			var code string
			if m[2] >= 0 && m[3] >= 0 {
				code = out[m[2]:m[3]]
			} else if m[4] >= 0 && m[5] >= 0 {
				code = out[m[4]:m[5]]
			}
			bindings["result"] = res
			val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, stage), strings.TrimSpace(code), bindings)
			if err != nil {
				return "", mapScriptError(err)
			}
			res = scriptValToString(val)
			start = m[1]
		}
		if len(out) > start {
			tail := strings.TrimSpace(out[start:])
			if tail != "" {
				res = strings.ReplaceAll(tail, "@result", res)
			}
		}
		out = res
	}

	// Expand Legado `<firstPage,otherPage>` conditional page templates.
	out = pageAngleRe.ReplaceAllStringFunc(out, func(tok string) string {
		m := pageAngleRe.FindStringSubmatch(tok)
		if len(m) != 3 {
			return tok
		}
		if page <= 1 {
			return m[1]
		}
		return m[2]
	})

	// Standard placeholders.
	out = strings.ReplaceAll(out, "{{key}}", url.QueryEscape(keyword))
	out = strings.ReplaceAll(out, "{{page}}", strconv.Itoa(page))
	out = strings.ReplaceAll(out, "{{source.key}}", strings.TrimRight(sr.baseURL, "/"))
	out = strings.ReplaceAll(out, "{{source.bookSourceUrl}}", strings.TrimRight(sr.src.BookSourceURL, "/"))

	// Evaluate remaining inline `{{expr}}` JavaScript expressions.
	for strings.Contains(out, "{{") && strings.Contains(out, "}}") {
		s := strings.Index(out, "{{")
		eIdx := strings.Index(out[s+2:], "}}")
		if eIdx < 0 {
			break
		}
		expr := strings.TrimSpace(out[s+2 : s+2+eIdx])
		val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, stage), expr, bindings)
		if err != nil {
			return "", mapScriptError(err)
		}
		out = out[:s] + scriptValToString(val) + out[s+2+eIdx+2:]
	}
	return strings.TrimSpace(out), nil
}

// callMainJS invokes an exported function from Legado-MD3 / Legado-E `mainJs` inside the full Goja sandbox.
func (sr *sourceRuntime) callMainJS(ctx context.Context, fnName string, callArgs ...any) (string, error) {
	argLiterals := make([]string, 0, len(callArgs))
	for _, a := range callArgs {
		b, err := json.Marshal(a)
		if err != nil {
			return "", err
		}
		argLiterals = append(argLiterals, string(b))
	}
	wrapper := fmt.Sprintf(`
%s
(function() {
  if (typeof %s !== "function") {
    throw new Error("mainJs missing required function: %s");
  }
  var __r = %s(%s);
  if (__r === null || __r === undefined) return "";
  if (typeof __r === "string") return __r;
  return JSON.stringify(__r);
})();
`, sr.src.MainJS, fnName, fnName, fnName, strings.Join(argLiterals, ", "))

	val, err := sr.ps.EvalWithBindings(ctx, wrapper, script.Bindings{
		"source":  sr.dsrc,
		"baseUrl": sr.baseURL,
	})
	if err != nil {
		return "", mapScriptError(err)
	}
	return scriptValToString(val), nil
}

// callMainJSOptional invokes an optional mainJs function (returning "", nil if not defined).
func (sr *sourceRuntime) callMainJSOptional(ctx context.Context, fnName string, callArgs ...any) (string, error) {
	argLiterals := make([]string, 0, len(callArgs))
	for _, a := range callArgs {
		b, err := json.Marshal(a)
		if err != nil {
			return "", err
		}
		argLiterals = append(argLiterals, string(b))
	}
	wrapper := fmt.Sprintf(`
%s
(function() {
  if (typeof %s !== "function") return "";
  var __r = %s(%s);
  if (__r === null || __r === undefined) return "";
  if (typeof __r === "string") return __r;
  return JSON.stringify(__r);
})();
`, sr.src.MainJS, fnName, fnName, strings.Join(argLiterals, ", "))

	val, err := sr.ps.EvalWithBindings(ctx, wrapper, script.Bindings{
		"source":  sr.dsrc,
		"baseUrl": sr.baseURL,
	})
	if err != nil {
		return "", mapScriptError(err)
	}
	return scriptValToString(val), nil
}

func (sr *sourceRuntime) callMainJSList(ctx context.Context, fnName string, params map[string]any) ([]SearchBook, error) {
	var raw string
	var err error
	switch fnName {
	case "search":
		raw, err = sr.callMainJS(ctx, fnName, params["key"], params["page"])
	case "getExplore":
		raw, err = sr.callMainJS(ctx, fnName, params["url"], params["page"])
	default:
		raw, err = sr.callMainJS(ctx, fnName, params)
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var items []SearchBook
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("mainJs %s json: %w", fnName, err)
	}
	for i := range items {
		items[i].SourceID = sr.src.SourceID
		items[i].SourceName = sr.src.BookSourceName
		items[i].SourceType = sr.src.BookSourceType
		items[i].BookURL = urlrule.Absolute(sr.baseURL, items[i].BookURL)
		if items[i].CoverURL != "" {
			items[i].CoverURL = urlrule.Absolute(sr.baseURL, items[i].CoverURL)
		}
	}
	return items, nil
}

func buildMainJSBookArg(src *BookSource, book *BookInfo, fallbackTocURL string) map[string]any {
	arg := map[string]any{
		"origin":     src.BookSourceURL,
		"originName": src.BookSourceName,
		"type":       src.BookSourceType,
	}
	if book != nil {
		arg["bookUrl"] = book.BookURL
		arg["tocUrl"] = book.TocURL
		arg["name"] = book.Name
		arg["author"] = book.Author
		arg["kind"] = book.Kind
		arg["intro"] = book.Intro
		arg["coverUrl"] = book.CoverURL
		arg["variable"] = book.Variable
		if book.Variable == "" && src.Variables != nil && book.BookURL != "" {
			arg["variable"] = src.Variables["bookVar:"+book.BookURL]
		}
	}
	if arg["tocUrl"] == nil || arg["tocUrl"] == "" {
		if fallbackTocURL != "" {
			arg["tocUrl"] = fallbackTocURL
		}
	}
	if arg["bookUrl"] == nil || arg["bookUrl"] == "" {
		if fallbackTocURL != "" {
			arg["bookUrl"] = fallbackTocURL
		}
	}
	return arg
}

func toDomainBook(src *BookSource, book *BookInfo, fallbackURL string) *domain.Book {
	b := &domain.Book{
		Origin:     src.BookSourceURL,
		OriginName: src.BookSourceName,
		Type:       src.BookSourceType,
		BookURL:    fallbackURL,
		TocURL:     fallbackURL,
	}
	if book != nil {
		if book.BookURL != "" {
			b.BookURL = book.BookURL
		}
		if book.TocURL != "" {
			b.TocURL = book.TocURL
		}
		b.Name = book.Name
		b.Author = book.Author
		b.Kind = book.Kind
		b.Intro = book.Intro
		b.CoverURL = book.CoverURL
		b.Variable = book.Variable
	}
	return b
}

func cleanChapterText(raw string) string {
	s := htmlBreakRe.ReplaceAllString(raw, "\n")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	var out []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			out = append(out, ln)
		}
	}
	return blankLinesRe.ReplaceAllString(strings.Join(out, "\n\n"), "\n\n")
}

func applyInlineReplaceRegex(text, ruleSpec string) string {
	for _, seg := range strings.Split(ruleSpec, "\n") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		parts := strings.Split(seg, "##")
		if len(parts) < 2 {
			continue
		}
		pat := parts[1]
		repl := ""
		if len(parts) >= 3 {
			repl = parts[2]
		}
		if pat == "" {
			continue
		}
		text = ApplyReplaceRules(text, []ReplaceRule{{
			Pattern:      pat,
			Replacement:  repl,
			IsEnabled:    true,
			IsRegex:      true,
			ScopeContent: true,
		}}, false, "")
	}
	return text
}

func scriptValToString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	default:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return fmt.Sprint(x)
	}
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
