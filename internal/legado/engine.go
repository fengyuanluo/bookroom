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
	"bookroom/internal/legado/platform/apperr"
	"bookroom/internal/legado/platform/ssrfnet"
	"bookroom/internal/legado/rule"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/legado/script"
	"bookroom/internal/netutil"
)

const (
	defaultHTTPTimeout        = 20 * time.Second
	ruleSubHTTPTimeout        = 45 * time.Second
	defaultJSTimeout          = 10 * time.Second
	probeTimeout              = 8 * time.Second
	maxHTTPBodyBytes          = 10 << 20
	maxRuleSubBodyBytes       = 64 << 20
	maxRuleSubJSBodyBytes     = 16 << 20
	maxTocPages               = 200
	maxContentPages           = 20
	defaultMaxRegexIn         = 4 << 20
	tocPaginationBudget       = 2 * time.Minute
	contentPaginationBudget   = 2 * time.Minute
	chapterBatchBudget        = 5 * time.Minute
	defaultEngineMemoryBudget = 256 << 20
	engineProgramCacheSize    = 1024 // byte-weighted cap is the real bound (F-10)
)

var (
	htmlBreakRe  = regexp.MustCompile(`(?i)<\s*(?:br\s*/?|/?p(?:\s[^>]*)?|/?div(?:\s[^>]*)?)\s*>`)
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
	urlJSSegment = regexp.MustCompile(`(?is)<js>([\w\W]*?)</js>|@js:([\w\W]*)`)
	blankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// Engine executes Legado 3.x / legado-with-MD3 / legado-E text book sources using
// the full migrated rule, fetcher, and Goja script sandbox packages.
// Always runs inside the isolated `bookroom legado-worker` subprocess in production.
type Engine struct {
	trustedHosts         []string
	allowLoopbackForTest bool
	cache                *script.NamespacedCache
	fileCache            *script.FileCache
	budget               *script.MemoryBudget
	programCache         *script.ProgramCache
	rewriteCache         *script.RewriteCache
	infoMapStore         *script.InfoMapStore

	mu               sync.Mutex
	untrustedFetcher *fetcher.HTTPFetcher
	trustedFetcher   *fetcher.HTTPFetcher

	// stateMu synchronizes snapshots/merges of caller-owned BookSource
	// Cookies/Variables/ConcurrentRate fields across concurrent requests.
	stateMu sync.Mutex
}

// NewEngine creates an Engine with an explicit trusted-host allowlist (BOOKROOM_TRUSTED_SOURCE_HOSTS).
// Untrusted sources NEVER receive trusted-host or private-network privileges.
func NewEngine(trustedHosts []string) *Engine {
	rewriteCache := script.NewRewriteCache(1024)
	e := &Engine{
		trustedHosts: append([]string(nil), trustedHosts...),
		cache:        script.NewNamespacedCache(),
		fileCache:    script.NewFileCache(""), // Engine-scoped: putFile/getFile hit across operations, retained bytes bounded once (F-04)
		budget:       script.NewMemoryBudget(defaultEngineMemoryBudget),
		programCache: script.NewProgramCacheWithRewrite(engineProgramCacheSize, rewriteCache),
		rewriteCache: rewriteCache,
		infoMapStore: script.NewInfoMapStore(nil),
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

func (e *Engine) untrustedBaseFetcher() *fetcher.HTTPFetcher {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.untrustedFetcher
}

func (e *Engine) isTrustedHostURL(rawURL string) bool {
	if len(e.trustedHosts) == 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	g := netutil.MustGuard(netutil.Policy{
		AllowTrustedInternal: true,
		TrustedHosts:         e.trustedHosts,
	})
	return g.IsTrustedURL(u)
}

// toDomainSource converts BookRoom's BookSource DTO into the migrated domain.BookSource
// using direct struct conversion and Legado default filling (no JSON round-trips).
func toDomainSource(src *BookSource) (*domain.BookSource, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	name := strings.TrimSpace(src.BookSourceName)
	if name == "" {
		name = "source"
	}
	if strings.TrimSpace(src.BookSourceURL) == "" {
		return nil, domain.ErrMissingBookSourceURL
	}
	dsrc := &domain.BookSource{
		SourceID:          src.SourceID,
		BookSourceURL:     src.BookSourceURL,
		BookSourceName:    name,
		BookSourceGroup:   src.BookSourceGroup,
		BookSourceType:    src.BookSourceType,
		BookURLPattern:    src.BookURLPattern,
		CustomOrder:       src.CustomOrder,
		Enabled:           src.Enabled,
		EnabledExplore:    src.EnabledExplore,
		EventListener:     src.EventListener,
		CustomButton:      src.CustomButton,
		HomepageModules:   src.HomepageModules,
		JSLib:             src.JSLib,
		EnabledCookieJar:  src.EnabledCookieJar,
		ConcurrentRate:    src.ConcurrentRate,
		Header:            src.Header,
		LoginURL:          src.LoginURL,
		LoginUI:           src.LoginUI,
		LoginCheckJS:      src.LoginCheckJS,
		CoverDecodeJS:     src.CoverDecodeJS,
		BookSourceComment: src.BookSourceComment,
		VariableComment:   src.VariableComment,
		LastUpdateTime:    src.LastUpdateTime,
		RespondTime:       src.RespondTime,
		Weight:            src.Weight,
		ExploreURL:        src.ExploreURL,
		ExploreScreen:     src.ExploreScreen,
		SearchURL:         src.SearchURL,
	}
	if dsrc.RespondTime <= 0 {
		dsrc.RespondTime = domain.DefaultRespondTime
	}
	if src.RuleExplore != nil {
		ruleExplore := &domain.ExploreRule{
			BookList:    src.RuleExplore.BookList,
			Name:        src.RuleExplore.Name,
			Author:      src.RuleExplore.Author,
			Intro:       src.RuleExplore.Intro,
			Kind:        src.RuleExplore.Kind,
			LastChapter: src.RuleExplore.LastChapter,
			UpdateTime:  src.RuleExplore.UpdateTime,
			BookURL:     src.RuleExplore.BookURL,
			CoverURL:    src.RuleExplore.CoverURL,
			WordCount:   src.RuleExplore.WordCount,
		}
		dsrc.RuleExplore.Value = ruleExplore
	}
	if src.RuleSearch != nil {
		dsrc.RuleSearch.Value = &domain.SearchRule{
			CheckKeyWord: src.RuleSearch.CheckKeyWord,
			BookList:     src.RuleSearch.BookList,
			Name:         src.RuleSearch.Name,
			Author:       src.RuleSearch.Author,
			Intro:        src.RuleSearch.Intro,
			Kind:         src.RuleSearch.Kind,
			LastChapter:  src.RuleSearch.LastChapter,
			UpdateTime:   src.RuleSearch.UpdateTime,
			BookURL:      src.RuleSearch.BookURL,
			CoverURL:     src.RuleSearch.CoverURL,
			WordCount:    src.RuleSearch.WordCount,
		}
	}
	if src.RuleBookInfo != nil {
		dsrc.RuleBookInfo.Value = &domain.BookInfoRule{
			Init:         src.RuleBookInfo.Init,
			Name:         src.RuleBookInfo.Name,
			Author:       src.RuleBookInfo.Author,
			Intro:        src.RuleBookInfo.Intro,
			Kind:         src.RuleBookInfo.Kind,
			LastChapter:  src.RuleBookInfo.LastChapter,
			UpdateTime:   src.RuleBookInfo.UpdateTime,
			CoverURL:     src.RuleBookInfo.CoverURL,
			TocURL:       src.RuleBookInfo.TocURL,
			WordCount:    src.RuleBookInfo.WordCount,
			CanReName:    src.RuleBookInfo.CanReName,
			DownloadURLs: src.RuleBookInfo.DownloadURLs,
		}
	}
	if src.RuleToc != nil {
		dsrc.RuleToc.Value = &domain.TocRule{
			PreUpdateJS: src.RuleToc.PreUpdateJS,
			ChapterList: src.RuleToc.ChapterList,
			ChapterName: src.RuleToc.ChapterName,
			ChapterURL:  src.RuleToc.ChapterURL,
			FormatJS:    src.RuleToc.FormatJS,
			IsVolume:    src.RuleToc.IsVolume,
			IsVIP:       src.RuleToc.IsVIP,
			IsPay:       src.RuleToc.IsPay,
			UpdateTime:  src.RuleToc.UpdateTime,
			NextTocURL:  src.RuleToc.NextTocURL,
		}
	}
	if src.RuleContent != nil {
		dsrc.RuleContent.Value = &domain.ContentRule{
			Content:        src.RuleContent.Content,
			SubContent:     src.RuleContent.SubContent,
			Title:          src.RuleContent.Title,
			NextContentURL: src.RuleContent.NextContentURL,
			WebJS:          src.RuleContent.WebJS,
			SourceRegex:    src.RuleContent.SourceRegex,
			ReplaceRegex:   src.RuleContent.ReplaceRegex,
			ImageStyle:     src.RuleContent.ImageStyle,
			ImageDecode:    src.RuleContent.ImageDecode,
			PayAction:      src.RuleContent.PayAction,
			CallBackJS:     src.RuleContent.CallBackJS,
		}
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
	base          *fetcher.HTTPFetcher
	untrustedBase *fetcher.HTTPFetcher
	src           *BookSource
	dsrc          *domain.BookSource
	memCookies    *script.MemoryCookieStore
	extraHdrs     map[string]string
}

func isSameSourceOrigin(src *BookSource, rawURL string) bool {
	if src == nil {
		return false
	}
	srcU, err := url.Parse(strings.TrimSpace(src.BookSourceURL))
	if err != nil || srcU.Scheme == "" || srcU.Host == "" {
		return false
	}
	reqU, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || reqU.Scheme == "" || reqU.Host == "" {
		return false
	}
	return netutil.SameOrigin(srcU, reqU)
}

func isHarmlessCrossOriginHeader(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "User-Agent", "Accept", "Accept-Language", "Accept-Encoding":
		return true
	default:
		return false
	}
}

func hasHeaderKey(headers map[string]string, key string) bool {
	for k := range headers {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func (f *sourceFetcher) Fetch(ctx context.Context, req domain.FetchRequest) (*domain.FetchResponse, error) {
	if req.Headers == nil {
		req.Headers = map[string]string{}
	}
	sameOrigin := isSameSourceOrigin(f.src, req.URL)
	for k, v := range f.extraHdrs {
		if !sameOrigin && !isHarmlessCrossOriginHeader(k) {
			continue
		}
		if !hasHeaderKey(req.Headers, k) {
			req.Headers[k] = v
		}
	}
	if f.dsrc != nil {
		if req.SourceKey == "" {
			req.SourceKey = script.NormalizeSourceKey(f.dsrc.BookSourceURL)
		}
		if req.ConcurrentRate == "" {
			req.ConcurrentRate = f.dsrc.ConcurrentRate
		}
		req.UseCookieJar = sameOrigin && f.dsrc.EnabledCookieJar
	} else if !sameOrigin {
		req.UseCookieJar = false
	}
	// Always inject persisted per-domain cookies into same-origin requests regardless of enabledCookieJar,
	// merging so explicit request Cookie headers take precedence (matching upstream Legado AnalyzeUrl.kt:752-768).
	// Cross-origin requests never receive source cookies.
	if sameOrigin && f.memCookies != nil {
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
	baseFetcher := f.base
	if !sameOrigin {
		req.TrustedOrigin = ""
		if f.untrustedBase != nil {
			baseFetcher = f.untrustedBase
		}
	} else if f.src != nil && f.src.IsTrusted && req.TrustedOrigin == "" {
		// Per-source origin binding (F-44): trusted exception only on the
		// source's own origin, never other trusted hosts.
		req.TrustedOrigin = f.src.BookSourceURL
	}
	// For trusted same-origin requests, allow non-2xx so we can decode structured RFC 9457 application/problem+json errors.
	wantProblemDecode := sameOrigin && f.src != nil && f.src.IsTrusted && !req.AllowNonSuccess
	if wantProblemDecode {
		// Do not bypass browser-feature URL detection when AllowNonSuccess is elevated for problem+json decoding (S7-01).
		if feat, ok := domain.DetectBrowserFeatureInText(req.URL); ok {
			return nil, mapFetchError(domain.NewUnsupportedBrowserError(feat))
		}
		req.AllowNonSuccess = true
	}

	resp, err := baseFetcher.Fetch(ctx, req)
	if err != nil {
		return nil, mapFetchError(err)
	}
	// Absorb response Set-Cookie headers ONLY when same-origin and enabledCookieJar=true.
	if sameOrigin && f.memCookies != nil && f.src != nil && f.src.EnabledCookieJar && resp.Headers != nil {
		for _, sc := range resp.Headers.Values("Set-Cookie") {
			if part, _, _ := strings.Cut(sc, ";"); strings.Contains(part, "=") {
				f.memCookies.ReplaceCookie(resp.URL, strings.TrimSpace(part))
			}
		}
	}
	if wantProblemDecode {
		retryAfter := parseRetryAfterHeader(resp.Headers.Get("Retry-After"))
		if resp.StatusCode >= 400 {
			ct := strings.ToLower(resp.Headers.Get("Content-Type"))
			if strings.Contains(ct, "problem+json") || strings.Contains(ct, "application/json") {
				var prob UpstreamProblem
				if json.Unmarshal(resp.Body, &prob) == nil && prob.Code != "" {
					if prob.Status == 0 {
						prob.Status = resp.StatusCode
					}
					if prob.RetryAfter == 0 && retryAfter > 0 {
						prob.RetryAfter = retryAfter
					}
					return nil, &prob
				}
			}
		}
		if kind, detail, ok := domain.DetectChallengeResponse(resp.StatusCode, resp.Body); ok {
			return nil, domain.NewChallengeError(kind, detail)
		}
		if !(req.AllowNotModified && resp.StatusCode == http.StatusNotModified) && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			return nil, &domain.UpstreamStatusError{StatusCode: resp.StatusCode, RetryAfter: retryAfter}
		}
	}
	return resp, nil
}

func parseRetryAfterHeader(raw string) int {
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

func mapFetchError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrUnsupportedBrowser) {
		return fmt.Errorf("%w: %v", ErrUnsupportedBrowser, err)
	}
	if errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, netutil.ErrBlocked) || errors.Is(err, domain.ErrFetchBlocked) {
		if errors.Is(err, netutil.ErrBlocked) {
			return err
		}
		return fmt.Errorf("%w: %v", netutil.ErrBlocked, err)
	}
	return err
}

// sourceRuntime bundles the migrated domain/fetcher/script session for a single engine operation.
type sourceRuntime struct {
	engine                *Engine
	src                   *BookSource
	dsrc                  *domain.BookSource
	baseURL               string
	vars                  *mapVarRepo
	sessCookies           *fetcher.SessionCookieStore
	memCookies            *script.MemoryCookieStore
	initialCookies        map[string]string
	initialVariables      map[string]string
	initialConcurrentRate string
	initialDomainCookies  map[string]string
	seededDomainKeys      map[string]string
	infoMap               *script.InfoMap
	fetcher               *sourceFetcher
	rt                    *script.Runtime
	ps                    *script.PageSession
	mainJSMu              sync.Mutex
	mainJSLoaded          bool
}

func (e *Engine) openRuntime(ctx context.Context, src *BookSource) (*sourceRuntime, error) {
	if src == nil {
		return nil, errors.New("legado: source is nil")
	}
	e.stateMu.Lock()
	snapshot := *src
	snapshot.Cookies = copyMap(src.Cookies)
	snapshot.Variables = copyMap(src.Variables)
	e.stateMu.Unlock()

	dsrc, err := toDomainSource(&snapshot)
	if err != nil {
		return nil, err
	}
	for _, rawField := range []string{snapshot.SearchURL, snapshot.ExploreURL, snapshot.Header} {
		if feat, ok := domain.DetectBrowserFeatureInText(rawField); ok {
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedBrowser, feat)
		}
	}

	vars := newMapVarRepo(snapshot.Variables)
	sessCookies := fetcher.NewSessionCookieStore()
	memCookies := script.NewMemoryCookieStore(sessCookies)
	// Always seed persisted cookies into CookieStore regardless of enabledCookieJar (matching
	// upstream Legado AnalyzeUrl.kt:752-774 & CookieStore.kt:26-39); enabledCookieJar only gates
	// automatic saving of HTTP response Set-Cookie headers.
	seededKeys := map[string]string{}
	for host, rawCookie := range snapshot.Cookies {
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
	if strings.TrimSpace(snapshot.Header) != "" {
		rawHdr := strings.TrimSpace(snapshot.Header)
		if !strings.HasPrefix(strings.ToLower(rawHdr), "@js:") && !strings.HasPrefix(strings.ToLower(rawHdr), "<js>") {
			for k, v := range urlrule.ParseHeaderObject(rawHdr) {
				extraHdrs[k] = fmt.Sprint(v)
			}
		}
	}

	sf := &sourceFetcher{
		base:          e.baseFetcherFor(src),
		untrustedBase: e.untrustedBaseFetcher(),
		src:           src,
		dsrc:          dsrc,
		memCookies:    memCookies,
		extraHdrs:     extraHdrs,
	}

	infoMap := e.infoMapStore.GetFor(ctx, script.SourceNamespaceKey(src.SourceID, src.BookSourceURL), vars)

	baseURL := sourceBaseURL(snapshot.BookSourceURL)
	rt := script.NewRuntime(script.Policy{
		AllowLog:     true,
		Timeout:      defaultJSTimeout,
		SourceKey:    snapshot.BookSourceURL, // full URL: Runtime derives F-23 namespace; rate-limit strips separately
		BaseURL:      baseURL,
		Fetcher:      sf,
		Source:       dsrc,
		Cookie:       sessCookies,
		Cache:        e.cache,
		FileCache:    e.fileCache,
		Variables:    vars,
		InfoMap:      infoMap,
		MemoryBudget: e.budget,
		ProgramCache: e.programCache,
		RewriteCache: e.rewriteCache,
	})
	ps, err := rt.NewPageSession(ctx, dsrc)
	if err != nil {
		return nil, mapScriptError(err)
	}

	// Evaluate JS-backed source.header if configured.
	if rawHdr := strings.TrimSpace(snapshot.Header); strings.HasPrefix(strings.ToLower(rawHdr), "@js:") || strings.HasPrefix(strings.ToLower(rawHdr), "<js>") {
		hdrCode := stripJSWrapper(rawHdr)
		if val, jerr := ps.EvalWithBindings(ctx, hdrCode, script.Bindings{"source": dsrc, "baseUrl": baseURL}); jerr == nil && val != nil {
			for k, v := range urlrule.ParseHeaderObject(fmt.Sprint(val)) {
				sf.extraHdrs[k] = fmt.Sprint(v)
			}
		}
	}

	return &sourceRuntime{
		engine:                e,
		src:                   src,
		dsrc:                  dsrc,
		baseURL:               baseURL,
		vars:                  vars,
		sessCookies:           sessCookies,
		memCookies:            memCookies,
		initialCookies:        snapshot.Cookies,
		initialVariables:      snapshot.Variables,
		initialConcurrentRate: snapshot.ConcurrentRate,
		initialDomainCookies:  initialDomCookies,
		seededDomainKeys:      seededKeys,
		infoMap:               infoMap,
		fetcher:               sf,
		rt:                    rt,
		ps:                    ps,
	}, nil
}

func (sr *sourceRuntime) Close(ctx context.Context) {
	if sr == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if sr.infoMap != nil && sr.vars != nil {
		_ = sr.infoMap.SaveIfNeededTo(context.WithoutCancel(ctx), sr.vars)
	}
	if sr.engine != nil && sr.src != nil {
		st := sr.snapshotState()
		sr.engine.applySourceState(sr, st)
	}
	if sr.ps != nil {
		sr.ps.Close()
	}
}

func (e *Engine) applySourceState(sr *sourceRuntime, st SourceState) {
	if sr == nil || sr.src == nil {
		return
	}
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	src := sr.src
	currentCookies := copyMap(src.Cookies)
	for k, initial := range sr.initialCookies {
		newVal, ok := st.Cookies[k]
		if !ok {
			if cur, exists := currentCookies[k]; exists && cur == initial {
				delete(currentCookies, k)
			}
			continue
		}
		if newVal != initial {
			currentCookies[k] = newVal
		}
	}
	for k, newVal := range st.Cookies {
		if _, existed := sr.initialCookies[k]; !existed {
			currentCookies[k] = newVal
		}
	}
	src.Cookies = currentCookies

	currentVars := copyMap(src.Variables)
	for k, initial := range sr.initialVariables {
		newVal, ok := st.Variables[k]
		if !ok {
			if cur, exists := currentVars[k]; exists && cur == initial {
				delete(currentVars, k)
			}
			continue
		}
		if newVal != initial {
			currentVars[k] = newVal
		}
	}
	for k, newVal := range st.Variables {
		if _, existed := sr.initialVariables[k]; !existed {
			currentVars[k] = newVal
		}
	}
	src.Variables = currentVars
	if sr.dsrc != nil && sr.dsrc.ConcurrentRate != sr.initialConcurrentRate {
		src.ConcurrentRate = sr.dsrc.ConcurrentRate
	}
}

func (sr *sourceRuntime) snapshotState() SourceState {
	cookies := copyMap(sr.initialCookies)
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

func shouldPropagateRuleError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, script.ErrScriptTimeout) || errors.Is(err, script.ErrScriptFailed) ||
		errors.Is(err, rule.ErrScriptUnavailable) || errors.Is(err, script.ErrUnsafeGlobal) ||
		errors.Is(err, script.ErrScriptUnsupported) || errors.Is(err, domain.ErrUnsupportedBrowser) {
		return true
	}
	if _, ok := apperr.As(err); ok {
		return true
	}
	return false
}

func wrapRuleFieldError(field string, err error) error {
	if !shouldPropagateRuleError(err) {
		return nil
	}
	if field == "" {
		return err
	}
	return fmt.Errorf("%s: %w", field, err)
}

func samePageURL(a, b string) bool {
	normalize := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if i := strings.IndexByte(raw, '#'); i >= 0 {
			raw = raw[:i]
		}
		return strings.TrimRight(raw, "/")
	}
	a = normalize(a)
	b = normalize(b)
	return a != "" && a == b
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
// One lazy sourceRuntime is shared across fetch + sub.JS so no VM is created unless JS exists.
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
	if sub.MaxBodyBytes > 0 && sub.MaxBodyBytes < limit {
		limit = sub.MaxBodyBytes
	} else if sub.MaxBodyBytes <= 0 && subName == "import-preview" && maxRuleSubJSBodyBytes < limit {
		limit = maxRuleSubJSBodyBytes
	}
	var extraHeaders map[string]string
	allowNotModified := false
	if etag := strings.TrimSpace(sub.ETag); etag != "" {
		extraHeaders = map[string]string{"If-None-Match": etag}
		allowNotModified = true
	}
	sr, err := e.openRuntime(ctx, dummy)
	if err != nil {
		return RuleSubFetchResult{}, err
	}
	defer sr.Close(ctx)
	resp, err := e.fetchURLResponseWithRuntime(ctx, sr, sub.URL, limit, ruleSubHTTPTimeout, extraHeaders, allowNotModified)
	if err != nil {
		return RuleSubFetchResult{}, err
	}
	if (sub.IsTrusted || sub.AutoUpdate) && resp.URL != "" {
		// Trusted/auto-updating feeds must not silently move origin or
		// downgrade https->http via redirect (F-24).
		if origin, oerr := url.Parse(strings.TrimSpace(sub.URL)); oerr == nil {
			if final, ferr := url.Parse(resp.URL); ferr == nil && final.Host != "" && !netutil.SameOrigin(origin, final) {
				return RuleSubFetchResult{}, fmt.Errorf("legado: rule sub redirect changed origin from %s to %s", netutil.SanitizeURL(sub.URL), netutil.SanitizeURL(resp.URL))
			}
		}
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
		transformed, jerr := e.evalRuleSubJSWithRuntime(ctx, sr, sub, string(raw))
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

func (e *Engine) fetchURLResponseWithPolicy(ctx context.Context, src *BookSource, rawURL string, maxBytes int64, timeout time.Duration, extraHeaders map[string]string, allowNotModified bool) (*domain.FetchResponse, error) {
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return nil, err
	}
	defer sr.Close(ctx)
	return e.fetchURLResponseWithRuntime(ctx, sr, rawURL, maxBytes, timeout, extraHeaders, allowNotModified)
}

func (e *Engine) fetchURLResponseWithRuntime(ctx context.Context, sr *sourceRuntime, rawURL string, maxBytes int64, timeout time.Duration, extraHeaders map[string]string, allowNotModified bool) (*domain.FetchResponse, error) {
	sourceKey := ""
	concurrentRate := ""
	useCookieJar := false
	if sr.dsrc != nil {
		sourceKey = script.NormalizeSourceKey(sr.dsrc.BookSourceURL)
		concurrentRate = sr.dsrc.ConcurrentRate
		useCookieJar = sr.dsrc.EnabledCookieJar
	} else if sr.src != nil {
		sourceKey = script.NormalizeSourceKey(sr.src.BookSourceURL)
		useCookieJar = sr.src.EnabledCookieJar
	}
	req, err := urlrule.BuildRequest(ctx, rawURL, sr.baseURL, domain.FetchRequest{
		Headers:          extraHeaders,
		SourceKey:        sourceKey,
		ConcurrentRate:   concurrentRate,
		UseCookieJar:     useCookieJar,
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

// ProbeResult reports domain reachability from ProbeDomain.
type ProbeResult struct {
	Reachable bool
	Status    int
	ErrorCode string
	Error     string
}

// ProbeDomain probes an origin URL through the SSRF-guarded source fetcher using
// HEAD with a GET Range: bytes=0-0 fallback, closing response bodies immediately.
func (e *Engine) ProbeDomain(ctx context.Context, src *BookSource, origin string) (ProbeResult, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return ProbeResult{ErrorCode: "invalid_origin", Error: "origin is required"}, errors.New("legado: probe origin is required")
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ProbeResult{ErrorCode: "invalid_origin", Error: "origin must be an http(s) URL"}, errors.New("legado: invalid probe origin")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req := domain.FetchRequest{
		URL:             u.String(),
		Method:          http.MethodHead,
		Headers:         map[string]string{},
		AllowNonSuccess: true,
	}
	if src != nil {
		e.stateMu.Lock()
		req.SourceKey = script.NormalizeSourceKey(src.BookSourceURL)
		req.ConcurrentRate = src.ConcurrentRate
		e.stateMu.Unlock()
	}
	base := e.baseFetcherFor(src)
	status, _, perr := base.Probe(probeCtx, req)
	if perr != nil {
		result := ProbeResult{Reachable: false, Error: perr.Error()}
		switch {
		case errors.Is(perr, netutil.ErrBlocked) || errors.Is(perr, ssrfnet.ErrBlocked) || errors.Is(perr, domain.ErrFetchBlocked):
			result.ErrorCode = string(apperr.CodeSSRFBlocked)
		case errors.Is(perr, context.DeadlineExceeded) || errors.Is(perr, context.Canceled) || strings.Contains(strings.ToLower(perr.Error()), "timeout"):
			result.ErrorCode = string(apperr.CodeTimeout)
		default:
			result.ErrorCode = string(apperr.CodeUpstreamError)
		}
		if probeCtx.Err() != nil && ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, nil
	}
	return ProbeResult{Reachable: status > 0, Status: status}, nil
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
	defer sr.Close(ctx)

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
	defer sr.Close(ctx)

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
		SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
		ConcurrentRate: sr.dsrc.ConcurrentRate,
		UseCookieJar:   sr.dsrc.EnabledCookieJar,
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
	defer sr.Close(ctx)

	if strings.TrimSpace(src.MainJS) != "" {
		return sr.callMainJSList(script.WithStage(ctx, "explore"), "getExplore", map[string]any{"url": exploreURL, "page": page})
	}
	rendered, err := sr.renderTemplateURL(ctx, exploreURL, "explore", "", page)
	if err != nil {
		return nil, err
	}
	req, err := urlrule.BuildRequest(ctx, rendered, sr.baseURL, domain.FetchRequest{
		SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
		ConcurrentRate: sr.dsrc.ConcurrentRate,
		UseCookieJar:   sr.dsrc.EnabledCookieJar,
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
	defer sr.Close(ctx)

	savedBookVar := ""
	if v, _, verr := sr.vars.GetVariable(ctx, src.BookSourceURL, "bookVar:"+bookURL); verr == nil {
		savedBookVar = v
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
		SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
		ConcurrentRate: sr.dsrc.ConcurrentRate,
		UseCookieJar:   sr.dsrc.EnabledCookieJar,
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
		MaxRegexIn:  defaultMaxRegexIn,
	})
	var input any = string(resp.Body)
	r := src.RuleBookInfo
	if r == nil {
		r = &BookInfoRule{}
	}
	stageCtx := script.WithStage(ctx, "bookInfo")
	if strings.TrimSpace(r.Init) != "" {
		initVal, ierr := analyzer.GetStringRaw(stageCtx, r.Init, input)
		if ierr != nil {
			if fe := wrapRuleFieldError("ruleBookInfo.init", ierr); fe != nil {
				return BookInfo{}, mapScriptError(fe)
			}
		} else if initVal != "" {
			input = initVal
		}
	}

	info := BookInfo{
		BookURL:    bookURL,
		SourceType: src.BookSourceType,
	}
	getString := func(field, ruleText string) (string, error) {
		v, err := analyzer.GetString(stageCtx, ruleText, input)
		if err != nil {
			if fe := wrapRuleFieldError("ruleBookInfo."+field, err); fe != nil {
				return "", mapScriptError(fe)
			}
			return "", nil
		}
		return strings.TrimSpace(v), nil
	}
	if v, err := getString("name", r.Name); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.Name = v
	}
	if v, err := getString("author", r.Author); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.Author = v
	}
	if v, err := getString("kind", r.Kind); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.Kind = v
	}
	if v, err := getString("intro", r.Intro); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.Intro = v
	}
	if v, err := getString("wordCount", r.WordCount); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.WordCount = v
	}
	if v, err := getString("lastChapter", r.LastChapter); err != nil {
		return BookInfo{}, err
	} else if v != "" {
		info.LastChapter = v
	}
	if v, err := analyzer.GetURLStrict(stageCtx, r.CoverURL, input); err != nil {
		if fe := wrapRuleFieldError("ruleBookInfo.coverUrl", err); fe != nil {
			return BookInfo{}, mapScriptError(fe)
		}
	} else if v != "" {
		if !samePageURL(v, resp.URL) && !samePageURL(v, sr.baseURL) && !samePageURL(v, bookURL) {
			info.CoverURL = v
		}
	}
	if v, err := analyzer.GetURL(stageCtx, r.TocURL, input); err != nil {
		if fe := wrapRuleFieldError("ruleBookInfo.tocUrl", err); fe != nil {
			return BookInfo{}, mapScriptError(fe)
		}
		info.TocURL = resp.URL
	} else if v != "" {
		info.TocURL = v
	} else {
		info.TocURL = resp.URL
	}
	if strings.TrimSpace(r.DownloadURLs) != "" {
		urls, err := analyzer.GetURLList(stageCtx, r.DownloadURLs, input)
		if err != nil {
			if fe := wrapRuleFieldError("ruleBookInfo.downloadUrls", err); fe != nil {
				return BookInfo{}, mapScriptError(fe)
			}
		}
		const maxDownloadURLs = 16
		for _, u := range urls {
			if len(info.DownloadURLs) >= maxDownloadURLs {
				break
			}
			if trimmed := strings.TrimSpace(u); trimmed != "" {
				info.DownloadURLs = append(info.DownloadURLs, trimmed)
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
	defer sr.Close(ctx)

	var book *BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}

	if strings.TrimSpace(src.MainJS) != "" {
		bookObj := sr.buildMainJSBookArg(ctx, book, tocURL)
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
		if len(rows) > maxTocChapters {
			return nil, fmt.Errorf("legado: toc exceeds %d chapter limit", maxTocChapters)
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

	paginationCtx, cancel := context.WithTimeout(ctx, tocPaginationBudget)
	defer cancel()
	dbook := toDomainBook(src, book, tocURL)
	visited := map[string]bool{}
	enqueued := map[string]bool{}
	var queue []string
	if startURL := strings.TrimSpace(tocURL); startURL != "" {
		queue = append(queue, startURL)
		enqueued[startURL] = true
	}
	var chapters []Chapter

	for head, page := 0, 0; head < len(queue) && page < maxTocPages; head++ {
		nextURL := queue[head]
		if nextURL == "" || visited[nextURL] {
			continue
		}
		if err := paginationCtx.Err(); err != nil {
			return nil, err
		}
		visited[nextURL] = true
		enqueued[nextURL] = true
		page++

		req, err := urlrule.BuildRequest(paginationCtx, nextURL, sr.baseURL, domain.FetchRequest{
			SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
			ConcurrentRate: sr.dsrc.ConcurrentRate,
			UseCookieJar:   sr.dsrc.EnabledCookieJar,
		}, sr.ps.Eval)
		if err != nil {
			return nil, mapScriptError(err)
		}
		resp, err := urlrule.Fetch(paginationCtx, sr.fetcher, req, sr.ps.Eval)
		if err != nil {
			return nil, mapScriptError(err)
		}
		finalURL := strings.TrimSpace(resp.URL)
		if finalURL != "" && !urlrule.HasClientOptions(nextURL) {
			if finalURL != nextURL && visited[finalURL] {
				continue
			}
			visited[finalURL] = true
			enqueued[finalURL] = true
		}

		stageCtx := script.WithStage(paginationCtx, "toc")
		analyzer := rule.NewAnalyzer(rule.Context{
			BaseURL:     resp.URL,
			RedirectURL: resp.URL,
			SourceURL:   src.BookSourceURL,
			Script:      sr.ps,
			Book:        dbook,
			Source:      sr.dsrc,
			MaxRegexIn:  defaultMaxRegexIn,
		})
		input := string(resp.Body)
		elems, err := analyzer.GetElements(stageCtx, listRule, input)
		if err != nil {
			return nil, mapScriptError(err)
		}
		for _, el := range elems {
			title, err := analyzer.GetString(stageCtx, r.ChapterName, el)
			if err != nil {
				if fe := wrapRuleFieldError("ruleToc.chapterName", err); fe != nil {
					return nil, mapScriptError(fe)
				}
			}
			title = strings.TrimSpace(title)
			if title == "" {
				continue
			}
			chURL, err := analyzer.GetURL(stageCtx, r.ChapterURL, el)
			if err != nil {
				if fe := wrapRuleFieldError("ruleToc.chapterUrl", err); fe != nil {
					return nil, mapScriptError(fe)
				}
			}
			isVol := false
			if strings.TrimSpace(r.IsVolume) != "" {
				v, err := analyzer.GetString(stageCtx, r.IsVolume, el)
				if err != nil {
					if fe := wrapRuleFieldError("ruleToc.isVolume", err); fe != nil {
						return nil, mapScriptError(fe)
					}
				}
				v = strings.TrimSpace(strings.ToLower(v))
				isVol = v == "true" || v == "1"
			}
			chapters = append(chapters, Chapter{
				Index:    len(chapters),
				Title:    title,
				URL:      chURL,
				IsVolume: isVol,
			})
			if len(chapters) > maxTocChapters {
				return nil, fmt.Errorf("legado: toc exceeds %d chapter limit", maxTocChapters)
			}
		}
		if strings.TrimSpace(r.NextTocURL) != "" {
			nextURLs, err := analyzer.GetURLList(stageCtx, r.NextTocURL, input)
			if err != nil {
				if fe := wrapRuleFieldError("ruleToc.nextTocUrl", err); fe != nil {
					return nil, mapScriptError(fe)
				}
			}
			for _, nu := range nextURLs {
				if nu == "" || visited[nu] || enqueued[nu] {
					continue
				}
				if len(queue) >= maxTocPages*2 {
					break
				}
				enqueued[nu] = true
				queue = append(queue, nu)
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
	defer sr.Close(ctx)

	var book *BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	return e.chapterWithRuntime(ctx, sr, chapterURL, nextChapterURL, book)
}

func (e *Engine) chapterWithRuntime(ctx context.Context, sr *sourceRuntime, chapterURL, nextChapterURL string, book *BookInfo) (string, error) {
	src := sr.src
	if strings.TrimSpace(src.MainJS) != "" {
		chArg := map[string]any{"url": chapterURL}
		bookArg := sr.buildMainJSBookArg(ctx, book, "")
		text, err := sr.callMainJS(script.WithStage(ctx, "content"), "getContent", chArg, bookArg, nextChapterURL)
		if err != nil {
			return "", err
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return "", &UpstreamProblem{
				Status: http.StatusBadGateway,
				Code:   ErrEmptyChapterContent.Error(),
				Detail: "book source returned empty chapter content",
			}
		}
		return trimmed, nil
	}

	r := src.RuleContent
	if r == nil || strings.TrimSpace(r.Content) == "" {
		return "", nil
	}

	paginationCtx, cancel := context.WithTimeout(ctx, contentPaginationBudget)
	defer cancel()
	dbook := toDomainBook(src, book, "")
	dch := &domain.BookChapter{URL: chapterURL, BaseURL: sr.baseURL, BookURL: dbook.BookURL}

	nextChapterBoundary := urlrule.Absolute(sr.baseURL, strings.TrimSpace(nextChapterURL))
	tocBoundary := urlrule.Absolute(sr.baseURL, strings.TrimSpace(dbook.TocURL))
	bookBoundary := urlrule.Absolute(sr.baseURL, strings.TrimSpace(dbook.BookURL))

	visited := map[string]bool{}
	enqueued := map[string]bool{}
	var pending []string
	if startURL := strings.TrimSpace(chapterURL); startURL != "" {
		pending = append(pending, startURL)
		enqueued[startURL] = true
	}
	var parts []string

	// Ordered DFS (prepend discovered sub-pages in returned order) preserves reading order
	// when a sub-page itself spawns nested sub-pages (P1 -> P2 -> P2A -> P3, S6-08).
	for page := 0; len(pending) > 0 && page < maxContentPages; {
		curURL := pending[0]
		pending = pending[1:]
		if curURL == "" || visited[curURL] {
			continue
		}
		if err := paginationCtx.Err(); err != nil {
			return "", err
		}
		visited[curURL] = true
		enqueued[curURL] = true
		page++

		req, err := urlrule.BuildRequest(paginationCtx, curURL, sr.baseURL, domain.FetchRequest{
			SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
			ConcurrentRate: sr.dsrc.ConcurrentRate,
			UseCookieJar:   sr.dsrc.EnabledCookieJar,
			// Chapter retries are coordinated at the caller layer (handlers_discover) to avoid
			// 3x3=9x retry amplification (S7-01); an explicit URL option `retry` still overrides.
			Retry: 0,
		}, sr.ps.Eval)
		if err != nil {
			return "", mapScriptError(err)
		}
		resp, err := urlrule.Fetch(paginationCtx, sr.fetcher, req, sr.ps.Eval)
		if err != nil {
			return "", mapScriptError(err)
		}
		finalURL := strings.TrimSpace(resp.URL)
		if finalURL != "" && !urlrule.HasClientOptions(curURL) {
			if finalURL != curURL && visited[finalURL] {
				continue
			}
			if page > 1 {
				if nextChapterBoundary != "" && (finalURL == nextChapterURL || samePageURL(finalURL, nextChapterBoundary)) {
					continue
				}
				if nextChapterBoundary == "" && (samePageURL(finalURL, tocBoundary) || samePageURL(finalURL, bookBoundary)) {
					continue
				}
			}
			visited[finalURL] = true
			enqueued[finalURL] = true
		}

		stageCtx := script.WithStage(paginationCtx, "content")
		analyzer := rule.NewAnalyzer(rule.Context{
			BaseURL:     resp.URL,
			RedirectURL: resp.URL,
			SourceURL:   src.BookSourceURL,
			Script:      sr.ps,
			Book:        dbook,
			Chapter:     dch,
			Source:      sr.dsrc,
			MaxRegexIn:  defaultMaxRegexIn,
		})
		input := string(resp.Body)
		rawPart, err := analyzer.GetString(stageCtx, r.Content, input)
		if err != nil {
			return "", mapScriptError(err)
		}
		cleaned := cleanChapterText(rawPart)
		if cleaned != "" {
			parts = append(parts, cleaned)
		}
		if strings.TrimSpace(r.NextContentURL) != "" {
			nextURLs, err := analyzer.GetURLList(stageCtx, r.NextContentURL, input)
			if err != nil {
				if fe := wrapRuleFieldError("ruleContent.nextContentUrl", err); fe != nil {
					return "", mapScriptError(fe)
				}
			}
			var discovered []string
			for _, nu := range nextURLs {
				if nu == "" || visited[nu] || enqueued[nu] {
					continue
				}
				if nextChapterBoundary != "" && (nu == nextChapterURL || samePageURL(nu, nextChapterBoundary)) {
					continue
				}
				if nextChapterBoundary == "" && (samePageURL(nu, tocBoundary) || samePageURL(nu, bookBoundary)) {
					continue
				}
				if len(pending)+len(discovered) >= maxContentPages*2 {
					break
				}
				enqueued[nu] = true
				discovered = append(discovered, nu)
			}
			if len(discovered) > 0 {
				pending = append(discovered, pending...)
			}
		}
	}

	text := strings.Join(parts, "\n\n")
	if rr := strings.TrimSpace(r.ReplaceRegex); rr != "" {
		text = applyInlineReplaceRegexContext(paginationCtx, text, rr)
	}
	if dbook.Variable != "" && dbook.BookURL != "" {
		_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+dbook.BookURL, dbook.Variable)
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", &UpstreamProblem{
			Status: http.StatusBadGateway,
			Code:   ErrEmptyChapterContent.Error(),
			Detail: "book source returned empty chapter content",
		}
	}
	return trimmed, nil
}

const (
	chapterBatchChunkSize   = 100
	chapterBatchWorkers     = 4
	chapterBatchMaxOutBytes = 16 << 20
	maxTocChapters          = 50000
	maxSearchBookList       = 200
)

// SetMaxConcurrentVMs aligns the shared script PageSession VM semaphore with
// the worker concurrency ceiling.
func SetMaxConcurrentVMs(n int) {
	script.SetGlobalMaxConcurrentVMs(n)
}

func jsonEscapedStringSize(s string) int {
	n := len(s)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\', '"', '\n', '\r', '\t':
			n++
		case '<', '>', '&':
			n += 5 // \u003c / \u003e / \u0026
		default:
			if c < 0x20 {
				n += 5 // \u00XX
			}
		}
	}
	return n
}

// ErrChapterBatchTooLarge reports that the batch output cap was reached;
// the returned map holds the chapters fetched before the cap (F-32).
var ErrChapterBatchTooLarge = errors.New("legado: chapter batch output exceeds size limit")

// ChapterBatch fetches multiple chapters, invoking mainJs getContents(chapters, book) when available.
// Chapters are deduplicated by URL, MainJS is called in bounded chunks, the
// fallback fetches with a bounded worker pool (one runtime per worker), and
// partial results are returned alongside per-chapter errors instead of
// discarding the whole batch on the first failure (F-32).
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
	// Deduplicate by URL: duplicate entries share one fetch and one map slot
	// instead of overwriting each other.
	uniq := make([]Chapter, 0, len(chapters))
	seen := make(map[string]bool, len(chapters))
	for _, ch := range chapters {
		if ch.URL == "" || seen[ch.URL] {
			continue
		}
		seen[ch.URL] = true
		uniq = append(uniq, ch)
	}
	chapters = uniq

	batchCtx, cancel := context.WithTimeout(ctx, chapterBatchBudget)
	defer cancel()

	out := make(map[string]string, len(chapters))
	outBytes := 2 // outer JSON braces
	add := func(url, text string) bool {
		if text == "" || out[url] != "" {
			return true
		}
		entryBytes := jsonEscapedStringSize(url) + jsonEscapedStringSize(text) + 6
		if outBytes+entryBytes > chapterBatchMaxOutBytes {
			return false
		}
		out[url] = text
		outBytes += entryBytes
		return true
	}

	if strings.TrimSpace(src.MainJS) != "" {
		sr, err := e.openRuntime(batchCtx, src)
		if err == nil {
			var batchTooLarge bool
			bookArg := sr.buildMainJSBookArg(batchCtx, book, "")
			for start := 0; start < len(chapters); start += chapterBatchChunkSize {
				chunk := chapters[start:min(start+chapterBatchChunkSize, len(chapters))]
				chArgs := make([]map[string]any, 0, len(chunk))
				for _, ch := range chunk {
					chArgs = append(chArgs, map[string]any{"index": ch.Index, "title": ch.Title, "url": ch.URL})
				}
				for _, fnName := range []string{"getContents", "getContentBatch"} {
					before := len(out)
					raw, berr := sr.callMainJSOptional(script.WithStage(batchCtx, "content"), fnName, chArgs, bookArg)
					if berr != nil || raw == "" {
						continue
					}
					var byURL map[string]string
					if json.Unmarshal([]byte(raw), &byURL) == nil {
						for _, ch := range chunk {
							if !add(ch.URL, byURL[ch.URL]) {
								batchTooLarge = true
								break
							}
						}
					} else {
						var arr []string
						// Array form is positional: accept only an exact-length
						// array for this chunk, otherwise a source returning the
						// whole book per chunk would misalign chapters (B2-05).
						if json.Unmarshal([]byte(raw), &arr) == nil && len(arr) == len(chunk) {
							for i, text := range arr {
								if i < len(chunk) && !add(chunk[i].URL, text) {
									batchTooLarge = true
									break
								}
							}
						}
					}
					if batchTooLarge {
						break
					}
					if len(out) > before {
						break
					}
				}
				if batchTooLarge {
					break
				}
				// Merge any chapter text populated via java.cacheContent(url, text).
				// Namespace key must match the JS cache isolation (F-23);
				// chunk loop + add() cap from F-32.
				sourceKey := script.SourceNamespaceKey(src.SourceID, src.BookSourceURL)
				for _, ch := range chunk {
					if out[ch.URL] == "" {
						if cached, ok := e.cache.Get(sourceKey, "chapter_cache:"+ch.URL); ok && cached != "" {
							if !add(ch.URL, cached) {
								batchTooLarge = true
								break
							}
						}
					}
				}
				if batchTooLarge {
					break
				}
			}
			// Close BEFORE spawning fallback workers and releasing the
			// PageSession VM / globalVMSem slot held for MainJS evaluation.
			sr.Close(ctx)
			if batchTooLarge {
				return out, ErrChapterBatchTooLarge
			}
		}
	}

	// Fallback: bounded parallel fetch, one runtime per worker (a runtime's
	// JS session is not safe to share concurrently). Only chapters missing
	// from MainJS batch output are fetched here; MainJS may implement some
	// chunks and leave others (or only define getContent) for per-chapter fetch.
	type job struct {
		idx int
		ch  Chapter
	}
	var missing []int
	for i, ch := range chapters {
		if out[ch.URL] == "" {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	jobs := make(chan job)
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	workers := min(chapterBatchWorkers, len(missing))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("chapter batch worker panic: %v", rec))
					mu.Unlock()
					for range jobs {
					}
				}
			}()
			sr, err := e.openRuntime(batchCtx, src)
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				for range jobs {
				}
				return
			}
			defer sr.Close(ctx)
			for j := range jobs {
				if err := batchCtx.Err(); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					continue
				}
				nextURL := ""
				if j.idx+1 < len(chapters) {
					nextURL = chapters[j.idx+1].URL
				}
				txt, err := e.chapterWithRuntime(batchCtx, sr, j.ch.URL, nextURL, book)
				mu.Lock()
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", j.ch.URL, err))
				} else if !add(j.ch.URL, txt) {
					errs = append(errs, ErrChapterBatchTooLarge)
				}
				mu.Unlock()
			}
		}()
	}
	for _, i := range missing {
		ch := chapters[i]
		select {
		case jobs <- job{idx: i, ch: ch}:
		case <-batchCtx.Done():
			mu.Lock()
			errs = append(errs, batchCtx.Err())
			mu.Unlock()
			goto drained
		}
	}
drained:
	close(jobs)
	wg.Wait()
	if len(errs) > 0 {
		return out, errors.Join(errs...)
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
	defer sr.Close(ctx)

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
	defer sr.Close(ctx)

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
			sr.mainJSMu.Lock()
			err := sr.ensureMainJS(script.WithStage(ctx, "login"))
			sr.mainJSMu.Unlock()
			if err != nil {
				return LoginActionResult{}, err
			}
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
	if sr.infoMap != nil && sr.vars != nil {
		_ = sr.infoMap.SaveNowTo(context.WithoutCancel(ctx), sr.vars)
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
	trusted := sub.IsTrusted && e.isURLTrusted(sub.URL)
	tmpSrc := &BookSource{
		BookSourceURL:  sub.URL,
		BookSourceName: sub.Name,
		IsTrusted:      trusted,
	}
	sr, err := e.openRuntime(ctx, tmpSrc)
	if err != nil {
		return "", err
	}
	defer sr.Close(ctx)
	return e.evalRuleSubJSWithRuntime(ctx, sr, sub, rawBody)
}

func (e *Engine) evalRuleSubJSWithRuntime(ctx context.Context, sr *sourceRuntime, sub RuleSub, rawBody string) (string, error) {
	code := strings.TrimSpace(sub.JS)
	if code == "" {
		return rawBody, nil
	}
	if int64(len(rawBody)) > maxRuleSubJSBodyBytes {
		return "", fmt.Errorf("rule sub js input (%d bytes) exceeds %d byte limit", len(rawBody), maxRuleSubJSBodyBytes)
	}
	trusted := sub.IsTrusted && e.isURLTrusted(sub.URL)
	if sr.src != nil {
		sr.src.IsTrusted = trusted
	}
	if sr.fetcher != nil && sr.fetcher.src != nil {
		// RuleSub dummy sources are private to this runtime; keep trust consistent with EvalRuleSubJS.
		sr.fetcher.src.IsTrusted = trusted
	}
	val, err := sr.ps.EvalWithBindings(script.WithStage(ctx, "ruleSub"), stripJSWrapper(code), script.Bindings{
		"result":  rawBody,
		"baseUrl": sub.URL,
	})
	if err != nil {
		return "", mapScriptError(err)
	}
	return scriptValToString(val), nil
}

// sniffBitmapContentType identifies jpg/png/gif/webp by magic bytes.
func sniffBitmapContentType(b []byte) (string, bool) {
	switch {
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "image/jpeg", true
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png", true
	case len(b) >= 4 && string(b[:4]) == "GIF8":
		return "image/gif", true
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp", true
	}
	return "", false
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
	defer sr.Close(ctx)

	req, err := urlrule.BuildRequest(ctx, coverURL, sr.baseURL, domain.FetchRequest{
		SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
		ConcurrentRate: sr.dsrc.ConcurrentRate,
		UseCookieJar:   sr.dsrc.EnabledCookieJar,
	}, sr.ps.Eval)
	if err != nil {
		return CoverResult{}, mapScriptError(err)
	}
	var resp *domain.FetchResponse
	sameOrigin := isSameSourceOrigin(src, req.URL)
	useTrustedChannel := sameOrigin && src.IsTrusted && e.isTrustedHostURL(req.URL)
	if sameOrigin && (!src.IsTrusted || useTrustedChannel) {
		resp, err = urlrule.Fetch(ctx, sr.fetcher, req, sr.ps.Eval)
		if err != nil {
			return CoverResult{}, mapScriptError(err)
		}
	} else {
		// Cross-origin cover (or trusted source whose cover URL is external/unlisted):
		// strict direct fetch with zero source headers, zero cookies, and strict netutil SSRF policy.
		harmless := map[string]string{}
		for k, v := range req.Headers {
			if isHarmlessCrossOriginHeader(k) {
				harmless[k] = v
			}
		}
		directReq := domain.FetchRequest{
			URL:            req.URL,
			Method:         http.MethodGet,
			Headers:        harmless,
			SourceKey:      req.SourceKey,
			ConcurrentRate: req.ConcurrentRate,
			UseCookieJar:   false,
		}
		resp, err = e.untrustedBaseFetcher().Fetch(ctx, directReq)
		if err != nil {
			return CoverResult{}, mapScriptError(mapFetchError(err))
		}
	}
	data := resp.Body

	if decodeJS := strings.TrimSpace(src.CoverDecodeJS); decodeJS != "" {
		decoded, derr := e.decodeCoverWithJS(ctx, sr, src, coverURL, data)
		if derr != nil {
			return CoverResult{}, mapScriptError(derr)
		}
		if len(decoded) > 0 {
			data = decoded
		}
	}
	// Bitmap only (F-45): never pass through upstream Content-Type. HTML/SVG
	// (script-bearing) covers are rejected; the canonical type comes from
	// magic bytes, not the upstream header.
	ct, ok := sniffBitmapContentType(data)
	if !ok {
		return CoverResult{}, fmt.Errorf("legado: cover is not a supported bitmap image")
	}
	return CoverResult{Data: data, ContentType: ct}, nil
}

func (e *Engine) decodeCoverWithJS(ctx context.Context, sr *sourceRuntime, src *BookSource, coverURL string, data []byte) ([]byte, error) {
	encodeLen := int64(base64.StdEncoding.EncodedLen(len(data)))
	if e.budget != nil {
		if err := e.budget.Acquire(encodeLen); err != nil {
			return nil, err
		}
		defer e.budget.Release(encodeLen)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	val, derr := sr.ps.EvalWithBindings(script.WithStage(ctx, "cover"), stripJSWrapper(src.CoverDecodeJS), script.Bindings{
		"src":     coverURL,
		"result":  encoded,
		"baseUrl": sr.baseURL,
		"source":  sr.dsrc,
	})
	if derr != nil {
		return nil, derr
	}
	s := strings.TrimSpace(scriptValToString(val))
	if s == "" {
		return nil, nil
	}
	decodeLen := int64(base64.StdEncoding.DecodedLen(len(s)))
	if e.budget != nil {
		if err := e.budget.Acquire(decodeLen); err != nil {
			return nil, err
		}
		defer e.budget.Release(decodeLen)
	}
	decoded, berr := base64.StdEncoding.DecodeString(s)
	if berr != nil || len(decoded) == 0 {
		return nil, nil
	}
	return decoded, nil
}

// EvalJS evaluates standalone JavaScript inside the hardened Goja sandbox (used in tests and OOM checks).
func (e *Engine) EvalJS(ctx context.Context, code string) (string, error) {
	rt := script.NewRuntime(script.Policy{
		AllowLog:     true,
		Timeout:      defaultJSTimeout,
		Cache:        e.cache,
		MemoryBudget: e.budget,
		ProgramCache: e.programCache,
		RewriteCache: e.rewriteCache,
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
		MaxRegexIn:  defaultMaxRegexIn,
	})
	input := string(raw)
	elems, err := analyzer.GetElements(ctx, listRule, input)
	if err != nil {
		return nil, mapScriptError(err)
	}
	if len(elems) > maxSearchBookList {
		elems = elems[:maxSearchBookList]
	}
	out := make([]SearchBook, 0, len(elems))
	for _, el := range elems {
		name, err := analyzer.GetString(ctx, r.Name, el)
		if err != nil {
			if fe := wrapRuleFieldError("ruleSearch.name", err); fe != nil {
				return nil, mapScriptError(fe)
			}
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		getString := func(field, ruleText string) (string, error) {
			v, err := analyzer.GetString(ctx, ruleText, el)
			if err != nil {
				if fe := wrapRuleFieldError("ruleSearch."+field, err); fe != nil {
					return "", mapScriptError(fe)
				}
				return "", nil
			}
			return v, nil
		}
		author, err := getString("author", r.Author)
		if err != nil {
			return nil, err
		}
		kind, err := getString("kind", r.Kind)
		if err != nil {
			return nil, err
		}
		intro, err := getString("intro", r.Intro)
		if err != nil {
			return nil, err
		}
		cover, err := analyzer.GetURL(ctx, r.CoverURL, el)
		if err != nil {
			if fe := wrapRuleFieldError("ruleSearch.coverUrl", err); fe != nil {
				return nil, mapScriptError(fe)
			}
			cover = ""
		}
		if cover != "" && (samePageURL(cover, baseURL) || samePageURL(cover, sr.baseURL)) {
			// A cover that points at the search/book page is a fabricated fallback, not an image.
			cover = ""
		}
		wordCount, err := getString("wordCount", r.WordCount)
		if err != nil {
			return nil, err
		}
		lastCh, err := getString("lastChapter", r.LastChapter)
		if err != nil {
			return nil, err
		}
		bookURL, err := analyzer.GetURL(ctx, r.BookURL, el)
		if err != nil {
			if fe := wrapRuleFieldError("ruleSearch.bookUrl", err); fe != nil {
				return nil, mapScriptError(fe)
			}
		}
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

	// Expand Legado `<page1,page2,...>` page-list placeholders (including multi-page lists).
	out = urlrule.ReplacePagePlaceholders(out, page)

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

// mainJSFunctionNames are captured into a host-visible table after the
// single MainJS evaluation per PageSession (F-10).
var mainJSFunctionNames = []string{
	"search", "getExplore", "explore", "getBookInfo", "getChapters",
	"getContent", "getContents", "getContentBatch", "loginUi", "doLogin",
	"login", "getLoginInfo",
}

const mainJSMissingMarker = "__brs_mainjs_missing"

// ensureMainJS evaluates MainJS exactly once per PageSession and captures
// its exported functions. Previously every call re-spliced the whole
// MainJS (50KB-1MB) plus JSON arg literals into a fresh wrapper, so the
// compile cache always missed and top-level code re-ran per chapter.
// Caller must hold mainJSMu.
func (sr *sourceRuntime) ensureMainJS(ctx context.Context) error {
	if sr.mainJSLoaded {
		return nil
	}
	var capture strings.Builder
	capture.WriteString(sr.src.MainJS)
	capture.WriteString("\n;var __brsMainJS=(function(){var __t={};")
	for _, name := range mainJSFunctionNames {
		fmt.Fprintf(&capture, "try{if(typeof %s===\"function\"){__t[%q]=%s;}}catch(e){}", name, name, name)
	}
	capture.WriteString("return __t;})();")
	if _, err := sr.ps.EvalWithBindings(ctx, capture.String(), script.Bindings{
		"source":  sr.dsrc,
		"baseUrl": sr.baseURL,
	}); err != nil {
		sr.mainJSLoaded = false
		return mapScriptError(err)
	}
	sr.mainJSLoaded = true
	return nil
}

func (sr *sourceRuntime) callMainJSMode(ctx context.Context, fnName string, optional bool, callArgs []any) (string, error) {
	sr.mainJSMu.Lock()
	defer sr.mainJSMu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		if err := sr.ensureMainJS(ctx); err != nil {
			return "", err
		}
		missing := fmt.Sprintf("throw new Error(%q);", "mainJs missing required function: "+fnName)
		if optional {
			missing = `return "";`
		}
		wrapper := fmt.Sprintf(`(function(){
  var __t = (typeof __brsMainJS !== "undefined") ? __brsMainJS : null;
  if (!__t) throw new Error(%q);
  var __f = __t[%q];
  if (typeof __f !== "function") { %s }
  var __r = __f.apply(null, __brsMainArgs);
  if (__r === null || __r === undefined) return "";
  if (typeof __r === "string") return __r;
  return JSON.stringify(__r);
})();`, mainJSMissingMarker, fnName, missing)
		val, err := sr.ps.EvalWithBindings(ctx, wrapper, script.Bindings{
			"source":        sr.dsrc,
			"baseUrl":       sr.baseURL,
			"__brsMainArgs": callArgs,
		})
		if err != nil {
			if attempt == 0 && strings.Contains(err.Error(), mainJSMissingMarker) {
				// VM was discarded (taint) after MainJS load: reload once.
				sr.mainJSLoaded = false
				continue
			}
			return "", mapScriptError(err)
		}
		return scriptValToString(val), nil
	}
	return "", fmt.Errorf("mainJs %s: function table unavailable", fnName)
}

// callMainJS invokes an exported function from Legado-MD3 / Legado-E `mainJs` inside the full Goja sandbox.
func (sr *sourceRuntime) callMainJS(ctx context.Context, fnName string, callArgs ...any) (string, error) {
	return sr.callMainJSMode(ctx, fnName, false, callArgs)
}

// callMainJSOptional invokes an optional mainJs function (returning "", nil if not defined).
func (sr *sourceRuntime) callMainJSOptional(ctx context.Context, fnName string, callArgs ...any) (string, error) {
	return sr.callMainJSMode(ctx, fnName, true, callArgs)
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

func (sr *sourceRuntime) buildMainJSBookArg(ctx context.Context, book *BookInfo, fallbackTocURL string) map[string]any {
	src := sr.src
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
		if book.Variable == "" && book.BookURL != "" && sr.vars != nil {
			if v, ok, err := sr.vars.GetVariable(ctx, src.BookSourceURL, "bookVar:"+book.BookURL); err == nil && ok {
				arg["variable"] = v
			}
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
	return applyInlineReplaceRegexContext(context.Background(), text, ruleSpec)
}

func applyInlineReplaceRegexContext(ctx context.Context, text, ruleSpec string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	for _, seg := range strings.Split(ruleSpec, "\n") {
		if ctx.Err() != nil {
			break
		}
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		var pat, repl string
		if strings.HasPrefix(seg, "##") {
			rest := seg[2:]
			parts := strings.SplitN(rest, "##", 3)
			pat = parts[0]
			if len(parts) >= 2 {
				repl = parts[1]
			}
		} else if strings.Contains(seg, "##") {
			parts := strings.SplitN(seg, "##", 3)
			pat = parts[0]
			repl = parts[1]
		} else {
			continue
		}
		if pat == "" || isScriptReplacement(repl) {
			continue
		}
		text = ApplyReplaceRulesContext(ctx, text, []ReplaceRule{{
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
