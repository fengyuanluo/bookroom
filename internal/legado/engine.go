package legado

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"

	"bookroom/internal/netutil"
)

var (
	browserFeatureRe = regexp.MustCompile(`(?i)(<webjs>|@webjs:|"webview"\s*:\s*(?:true|1)|'webview'\s*:\s*(?:true|1)|\bwebview\s*:\s*(?:true|1)|\bjava\.(?:webView|webViewGetSource|webViewGetOverrideUrl|startBrowser|startBrowserAwait|getVerificationCode)\s*\()`)
	templateExprRe   = regexp.MustCompile(`\{\{([^}]+)\}\}`)
)

// Engine executes Legado 3.x / MD3 / Sigma text book-source operations inside legado-worker.
type Engine struct {
	publicGuard  *netutil.Guard
	trustedGuard *netutil.Guard
	httpTimeout  time.Duration
	jsTimeout    time.Duration
}

// NewEngine creates an Engine with strict public SSRF guard and an explicit TrustedHosts allowlist
// used ONLY for sources flagged IsTrusted (subscribed from BOOKROOM_TRUSTED_SOURCE_HOSTS).
func NewEngine(trustedHosts []string) *Engine {
	pub := netutil.MustGuard(netutil.Policy{
		AllowPrivate:  false,
		AllowLoopback: false,
		DialTimeout:   10 * time.Second,
	})
	tr := netutil.MustGuard(netutil.Policy{
		AllowPrivate:         false,
		AllowLoopback:        false,
		AllowTrustedInternal: true,
		TrustedHosts:         trustedHosts,
		DialTimeout:          10 * time.Second,
	})
	return &Engine{
		publicGuard:  pub,
		trustedGuard: tr,
		httpTimeout:  25 * time.Second,
		jsTimeout:    5 * time.Second,
	}
}

func (e *Engine) guardFor(src *BookSource) *netutil.Guard {
	if src != nil && src.IsTrusted {
		return e.trustedGuard
	}
	return e.publicGuard
}

func detectBrowserFeature(texts ...string) error {
	for _, t := range texts {
		if t != "" && browserFeatureRe.MatchString(t) {
			return fmt.Errorf("%w: source requires WebView/browser execution", ErrUnsupportedBrowser)
		}
	}
	return nil
}

type fetchResult struct {
	Body        []byte
	ContentType string
	StatusCode  int
	FinalURL    string
	Headers     http.Header
}

func (e *Engine) fetchDetail(ctx context.Context, src *BookSource, rawURL string, maxBytes int64) (fetchResult, error) {
	if err := detectBrowserFeature(rawURL); err != nil {
		return fetchResult{}, err
	}
	method := http.MethodGet
	var bodyReader io.Reader
	extraHeaders := map[string]string{}
	explicitCharset := ""

	cleanURL := strings.TrimSpace(rawURL)
	if idx := strings.Index(cleanURL, ",{"); idx > 0 {
		optStr := cleanURL[idx+1:]
		cleanURL = strings.TrimSpace(cleanURL[:idx])
		var opt struct {
			Method  string            `json:"method"`
			Body    string            `json:"body"`
			Headers map[string]string `json:"headers"`
			Charset string            `json:"charset"`
			WebView any               `json:"webView"`
		}
		if json.Unmarshal([]byte(optStr), &opt) == nil {
			if opt.WebView == true || fmt.Sprint(opt.WebView) == "true" || fmt.Sprint(opt.WebView) == "1" {
				return fetchResult{}, fmt.Errorf("%w: webView=true", ErrUnsupportedBrowser)
			}
			if m := strings.ToUpper(strings.TrimSpace(opt.Method)); m != "" {
				method = m
			}
			if opt.Body != "" {
				bodyReader = strings.NewReader(opt.Body)
			}
			explicitCharset = opt.Charset
			for k, v := range opt.Headers {
				extraHeaders[k] = v
			}
		}
	}
	if src != nil && !strings.HasPrefix(cleanURL, "http://") && !strings.HasPrefix(cleanURL, "https://") {
		cleanURL = resolveAbsURL(src.BookSourceURL, cleanURL)
	}
	u, err := url.Parse(cleanURL)
	if err != nil {
		return fetchResult{}, err
	}
	guard := e.guardFor(src)
	if err := guard.ValidateURL(u); err != nil {
		return fetchResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return fetchResult{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14) BookRoom/2.0")
	if src != nil && strings.TrimSpace(src.Header) != "" {
		var hdrs map[string]string
		if json.Unmarshal([]byte(src.Header), &hdrs) == nil {
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
		}
	}
	// Inject persisted cookies for this host when cookie jar is enabled or present.
	if src != nil && len(src.Cookies) > 0 && req.Header.Get("Cookie") == "" {
		if ck := lookupCookieForHost(src.Cookies, u.Hostname()); ck != "" {
			req.Header.Set("Cookie", ck)
		}
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	cl := guard.NewHTTPClient(e.httpTimeout)
	resp, err := cl.Do(req)
	if err != nil {
		return fetchResult{}, err
	}
	defer resp.Body.Close()

	// Capture response Set-Cookie into src.Cookies when enabledCookieJar is set.
	if src != nil && src.EnabledCookieJar {
		if setCookies := resp.Cookies(); len(setCookies) > 0 {
			if src.Cookies == nil {
				src.Cookies = map[string]string{}
			}
			var pairs []string
			if existing := src.Cookies[u.Hostname()]; existing != "" {
				pairs = append(pairs, existing)
			}
			for _, sc := range setCookies {
				pairs = append(pairs, sc.Name+"="+sc.Value)
			}
			src.Cookies[u.Hostname()] = strings.Join(pairs, "; ")
		}
	}

	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return fetchResult{}, err
	}
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode >= 400 {
		if strings.Contains(strings.ToLower(ct), "application/problem+json") {
			var prob UpstreamProblem
			if json.Unmarshal(raw, &prob) == nil && prob.Code != "" {
				if prob.Status == 0 {
					prob.Status = resp.StatusCode
				}
				return fetchResult{}, &prob
			}
		}
		return fetchResult{}, fmt.Errorf("upstream HTTP %d from %s", resp.StatusCode, netutil.SanitizeURL(u.String()))
	}
	if !strings.HasPrefix(strings.ToLower(ct), "image/") && !strings.HasPrefix(strings.ToLower(ct), "application/octet-stream") {
		raw = decodeBodyCharset(raw, ct, explicitCharset)
	}
	return fetchResult{
		Body:        raw,
		ContentType: ct,
		StatusCode:  resp.StatusCode,
		FinalURL:    resp.Request.URL.String(),
		Headers:     resp.Header.Clone(),
	}, nil
}

// FetchURL executes an SSRF-guarded HTTP GET/POST for src and returns body bytes + Content-Type.
func (e *Engine) FetchURL(ctx context.Context, src *BookSource, rawURL string, maxBytes int64) ([]byte, string, error) {
	fr, err := e.fetchDetail(ctx, src, rawURL, maxBytes)
	if err != nil {
		return nil, "", err
	}
	return fr.Body, fr.ContentType, nil
}

func lookupCookieForHost(cookies map[string]string, host string) string {
	if v := cookies[host]; v != "" {
		return v
	}
	for k, v := range cookies {
		if strings.HasSuffix(host, "."+k) && v != "" {
			return v
		}
	}
	return cookies["*"]
}

// ExploreKinds parses a source's exploreUrl (JSON array, "Title::URL" lines, or @js:/<js>).
func (e *Engine) ExploreKinds(ctx context.Context, src *BookSource) ([]ExploreKind, error) {
	if src == nil || strings.TrimSpace(src.ExploreURL) == "" {
		return nil, nil
	}
	raw := strings.TrimSpace(src.ExploreURL)
	if strings.HasPrefix(strings.ToLower(raw), "@js:") {
		res, err := e.evalSourceJS(ctx, src, raw[4:], nil, nil)
		if err != nil {
			return nil, err
		}
		raw = strings.TrimSpace(res)
	} else if strings.HasPrefix(strings.ToLower(raw), "<js>") {
		if end := strings.LastIndex(strings.ToLower(raw), "</js>"); end > 4 {
			res, err := e.evalSourceJS(ctx, src, raw[4:end], nil, nil)
			if err != nil {
				return nil, err
			}
			raw = strings.TrimSpace(res)
		}
	}
	if strings.HasPrefix(raw, "[") {
		var kinds []ExploreKind
		if err := json.Unmarshal([]byte(raw), &kinds); err != nil {
			return nil, err
		}
		for i := range kinds {
			if kinds[i].Type == "" {
				kinds[i].Type = "url"
			}
		}
		return kinds, nil
	}
	var kinds []ExploreKind
	for _, line := range strings.Split(raw, "\n") {
		for _, part := range strings.Split(line, "&&") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			title, u, ok := strings.Cut(part, "::")
			if !ok {
				kinds = append(kinds, ExploreKind{Title: part, Type: "text"})
				continue
			}
			kinds = append(kinds, ExploreKind{Title: strings.TrimSpace(title), URL: strings.TrimSpace(u), Type: "url"})
		}
	}
	return kinds, nil
}

// Search executes a Legado book search (supporting both mainJs and ruleSearch).
func (e *Engine) Search(ctx context.Context, src *BookSource, key string, page int) ([]SearchBook, error) {
	if src == nil {
		return nil, errors.New("nil book source")
	}
	if page < 1 {
		page = 1
	}
	if strings.TrimSpace(src.MainJS) != "" {
		return e.mainJsList(ctx, src, "search", map[string]any{"key": key, "page": page})
	}
	if strings.TrimSpace(src.SearchURL) == "" {
		return nil, errors.New("searchUrl is empty")
	}
	if err := detectBrowserFeature(src.SearchURL); err != nil {
		return nil, err
	}
	reqURL := e.expandURL(ctx, src, src.SearchURL, key, page)
	raw, _, err := e.FetchURL(ctx, src, reqURL, 8<<20)
	if err != nil {
		return nil, err
	}
	return e.parseBookList(ctx, raw, reqURL, src, src.RuleSearch)
}

// Explore fetches one explore category page (supporting mainJs and ruleExplore).
func (e *Engine) Explore(ctx context.Context, src *BookSource, exploreURL string, page int) ([]SearchBook, error) {
	if src == nil {
		return nil, errors.New("nil book source")
	}
	if page < 1 {
		page = 1
	}
	if strings.TrimSpace(src.MainJS) != "" {
		return e.mainJsList(ctx, src, "explore", map[string]any{"url": exploreURL, "page": page})
	}
	reqURL := e.expandURL(ctx, src, exploreURL, "", page)
	raw, _, err := e.FetchURL(ctx, src, reqURL, 8<<20)
	if err != nil {
		return nil, err
	}
	rule := src.RuleExplore
	if rule == nil || strings.TrimSpace(rule.BookList) == "" {
		rule = src.RuleSearch
	}
	return e.parseBookList(ctx, raw, reqURL, src, rule)
}

// BookInfo fetches and parses book detail metadata (including tocUrl, downloadUrls, and relatedBooks).
func (e *Engine) BookInfo(ctx context.Context, src *BookSource, bookURL string) (BookInfo, error) {
	if src == nil {
		return BookInfo{}, errors.New("nil book source")
	}
	if strings.TrimSpace(src.MainJS) != "" {
		resStr, err := e.callMainJS(ctx, src, "getBookInfo", map[string]any{"book": map[string]any{"bookUrl": bookURL}})
		if err != nil {
			return BookInfo{}, err
		}
		var info BookInfo
		if err := json.Unmarshal([]byte(resStr), &info); err != nil {
			return BookInfo{}, err
		}
		info.BookURL = bookURL
		info.SourceType = src.BookSourceType
		if info.TocURL != "" {
			info.TocURL = resolveAbsURL(bookURL, info.TocURL)
		}
		if info.CoverURL != "" {
			info.CoverURL = resolveAbsURL(bookURL, info.CoverURL)
		}
		for i, du := range info.DownloadURLs {
			info.DownloadURLs[i] = resolveAbsURL(bookURL, du)
		}
		return info, nil
	}
	raw, _, err := e.FetchURL(ctx, src, bookURL, 8<<20)
	if err != nil {
		return BookInfo{}, err
	}
	info := BookInfo{BookURL: bookURL, SourceType: src.BookSourceType}
	r := src.RuleBookInfo
	if r == nil {
		return info, nil
	}
	vars := map[string]string{}
	if strings.TrimSpace(r.Init) != "" {
		if initItems := e.evalRuleList(ctx, src, raw, r.Init, vars); len(initItems) > 0 {
			raw = initItems[0]
		}
	}
	info.Name = e.evalRuleField(ctx, src, raw, r.Name, vars)
	info.Author = e.evalRuleField(ctx, src, raw, r.Author, vars)
	info.Kind = e.evalRuleField(ctx, src, raw, r.Kind, vars)
	info.Intro = e.evalRuleField(ctx, src, raw, r.Intro, vars)
	info.WordCount = e.evalRuleField(ctx, src, raw, r.WordCount, vars)
	info.LastChapter = e.evalRuleField(ctx, src, raw, r.LastChapter, vars)
	if cov := e.evalRuleField(ctx, src, raw, r.CoverURL, vars); cov != "" {
		info.CoverURL = resolveAbsURL(bookURL, cov)
	}
	if src.BookSourceType == SourceTypeFile || strings.TrimSpace(r.DownloadURLs) != "" {
		for _, u := range e.evalRuleFieldList(ctx, src, raw, r.DownloadURLs, vars) {
			for _, line := range strings.Split(u, "\n") {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					info.DownloadURLs = append(info.DownloadURLs, resolveAbsURL(bookURL, trimmed))
				}
			}
		}
	}
	if src.BookSourceType != SourceTypeFile {
		toc := e.evalRuleField(ctx, src, raw, r.TocURL, vars)
		if toc == "" {
			toc = bookURL
		} else {
			toc = resolveAbsURL(bookURL, toc)
		}
		info.TocURL = toc
	}
	return info, nil
}

// Toc fetches chapter entries for a chapter-type source (bookSourceType = 0), including nextTocUrl paging.
func (e *Engine) Toc(ctx context.Context, src *BookSource, tocURL string) ([]Chapter, error) {
	if src == nil {
		return nil, errors.New("nil book source")
	}
	if strings.TrimSpace(src.MainJS) != "" {
		// Upstream LegadoTeam/legado JsSourceBook.kt:97 calls "getChapters".
		resStr, err := e.callMainJS(ctx, src, "getChapters", map[string]any{"book": map[string]any{"tocUrl": tocURL, "bookUrl": tocURL}})
		if err != nil {
			return nil, err
		}
		var rawItems []struct {
			Title    string `json:"title"`
			Name     string `json:"name"`
			URL      string `json:"url"`
			IsVolume bool   `json:"isVolume"`
		}
		if err := json.Unmarshal([]byte(resStr), &rawItems); err != nil {
			return nil, err
		}
		out := make([]Chapter, 0, len(rawItems))
		for i, it := range rawItems {
			title := it.Title
			if title == "" {
				title = it.Name
			}
			out = append(out, Chapter{Index: i, Title: title, URL: resolveAbsURL(tocURL, it.URL), IsVolume: it.IsVolume})
		}
		return out, nil
	}
	if src.RuleToc == nil || strings.TrimSpace(src.RuleToc.ChapterList) == "" {
		return nil, errors.New("ruleToc.chapterList is empty")
	}
	visited := map[string]bool{}
	curURL := tocURL
	var out []Chapter
	const maxTocPages = 30
	for page := 0; curURL != "" && page < maxTocPages; page++ {
		if visited[curURL] {
			break
		}
		visited[curURL] = true
		raw, _, err := e.FetchURL(ctx, src, curURL, 8<<20)
		if err != nil {
			if len(out) > 0 {
				break
			}
			return nil, err
		}
		vars := map[string]string{}
		items := e.evalRuleList(ctx, src, raw, src.RuleToc.ChapterList, vars)
		for _, item := range items {
			title := strings.TrimSpace(e.evalRuleField(ctx, src, item, src.RuleToc.ChapterName, vars))
			chURL := strings.TrimSpace(e.evalRuleField(ctx, src, item, src.RuleToc.ChapterURL, vars))
			if title == "" {
				continue
			}
			if chURL != "" {
				chURL = resolveAbsURL(curURL, chURL)
			}
			isVol := strings.EqualFold(strings.TrimSpace(e.evalRuleField(ctx, src, item, src.RuleToc.IsVolume, vars)), "true")
			out = append(out, Chapter{Index: len(out), Title: title, URL: chURL, IsVolume: isVol})
		}
		nextURL := ""
		if strings.TrimSpace(src.RuleToc.NextTocURL) != "" {
			if nu := strings.TrimSpace(e.evalRuleField(ctx, src, raw, src.RuleToc.NextTocURL, vars)); nu != "" {
				nextURL = resolveAbsURL(curURL, nu)
			}
		}
		curURL = nextURL
	}
	return out, nil
}

// Chapter fetches and parses one chapter's text content, following nextContentUrl and applying ruleContent.replaceRegex.
func (e *Engine) Chapter(ctx context.Context, src *BookSource, chapterURL, nextChapterURL string) (string, error) {
	if src == nil {
		return "", errors.New("nil book source")
	}
	if strings.TrimSpace(src.MainJS) != "" {
		return e.callMainJS(ctx, src, "getContent", map[string]any{
			"chapter":        map[string]any{"url": chapterURL},
			"book":           map[string]any{"bookUrl": chapterURL},
			"nextChapterUrl": nextChapterURL,
		})
	}
	visited := map[string]bool{}
	curURL := chapterURL
	var chunks []string
	const maxContentPages = 15
	for page := 0; curURL != "" && page < maxContentPages; page++ {
		if visited[curURL] || (nextChapterURL != "" && curURL == nextChapterURL) {
			break
		}
		visited[curURL] = true
		raw, _, err := e.FetchURL(ctx, src, curURL, 8<<20)
		if err != nil {
			if len(chunks) > 0 {
				break
			}
			return "", err
		}
		var text string
		vars := map[string]string{}
		if src.RuleContent == nil || strings.TrimSpace(src.RuleContent.Content) == "" {
			text = strings.TrimSpace(string(raw))
		} else {
			text = strings.TrimSpace(e.evalRuleField(ctx, src, raw, src.RuleContent.Content, vars))
		}
		if text != "" {
			chunks = append(chunks, text)
		}
		nextURL := ""
		if src.RuleContent != nil && strings.TrimSpace(src.RuleContent.NextContentURL) != "" {
			if nu := strings.TrimSpace(e.evalRuleField(ctx, src, raw, src.RuleContent.NextContentURL, vars)); nu != "" {
				nextURL = resolveAbsURL(curURL, nu)
			}
		}
		curURL = nextURL
	}
	out := strings.Join(chunks, "\n\n")
	if src.RuleContent != nil && strings.TrimSpace(src.RuleContent.ReplaceRegex) != "" {
		_, pat, repl, firstOnly := splitRegexSuffix("x" + src.RuleContent.ReplaceRegex)
		if pat == "" {
			pat = src.RuleContent.ReplaceRegex
		}
		out = applyInlineRegex(out, pat, repl, firstOnly)
	}
	return strings.TrimSpace(out), nil
}

// ChapterBatch fetches multiple chapters using mainJs getContentBatch(chapters, book) + java.cacheContent
// when defined, falling back cleanly to per-chapter Chapter() calls.
func (e *Engine) ChapterBatch(ctx context.Context, src *BookSource, bookURL string, chapters []Chapter) (map[string]string, error) {
	if src == nil {
		return nil, errors.New("nil book source")
	}
	out := make(map[string]string, len(chapters))
	if strings.TrimSpace(src.MainJS) != "" && strings.Contains(src.MainJS, "getContentBatch") {
		cached := map[string]string{}
		chObjs := make([]map[string]any, 0, len(chapters))
		for _, ch := range chapters {
			chObjs = append(chObjs, map[string]any{"index": ch.Index, "title": ch.Title, "url": ch.URL})
		}
		script := src.MainJS + "\n;(typeof getContentBatch === 'function' ? JSON.stringify(getContentBatch(chapters, book) || {}) : '');"
		resStr, err := e.evalSourceJSWithCache(ctx, src, script, map[string]any{
			"chapters": chObjs,
			"book":     map[string]any{"bookUrl": bookURL},
		}, nil, cached)
		if err == nil {
			for k, v := range cached {
				if v != "" {
					out[k] = v
				}
			}
			if strings.HasPrefix(strings.TrimSpace(resStr), "{") {
				var retMap map[string]string
				if json.Unmarshal([]byte(resStr), &retMap) == nil {
					for k, v := range retMap {
						if v != "" {
							out[k] = v
						}
					}
				}
			}
		}
	}
	for i, ch := range chapters {
		if ch.URL == "" || out[ch.URL] != "" {
			continue
		}
		nextURL := ""
		if i+1 < len(chapters) {
			nextURL = chapters[i+1].URL
		}
		txt, err := e.Chapter(ctx, src, ch.URL, nextURL)
		if err != nil {
			return nil, err
		}
		out[ch.URL] = txt
	}
	return out, nil
}

// LoginUI parses src.LoginUI (JSON array or @js:/<js>) or calls mainJs loginUi() to return dynamic RowUI[].
func (e *Engine) LoginUI(ctx context.Context, src *BookSource) (LoginUIResult, error) {
	if src == nil {
		return LoginUIResult{}, errors.New("nil book source")
	}
	infoMap := copyMap(src.Variables)
	raw := strings.TrimSpace(src.LoginUI)
	if raw == "" && strings.TrimSpace(src.MainJS) != "" && strings.Contains(src.MainJS, "loginUi") {
		res, err := e.evalSourceJS(ctx, src, src.MainJS+"\n;(typeof loginUi === 'function' ? JSON.stringify(loginUi()) : '[]');", nil, nil)
		if err != nil {
			return LoginUIResult{}, err
		}
		raw = strings.TrimSpace(res)
	}
	if raw == "" {
		return LoginUIResult{Rows: []RowUI{}, InfoMap: infoMap}, nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "@js:") {
		res, err := e.evalSourceJS(ctx, src, raw[4:], nil, nil)
		if err != nil {
			return LoginUIResult{}, err
		}
		raw = strings.TrimSpace(res)
	} else if strings.HasPrefix(strings.ToLower(raw), "<js>") {
		if end := strings.LastIndex(strings.ToLower(raw), "</js>"); end > 4 {
			res, err := e.evalSourceJS(ctx, src, raw[4:end], nil, nil)
			if err != nil {
				return LoginUIResult{}, err
			}
			raw = strings.TrimSpace(res)
		}
	}
	var rows []RowUI
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return LoginUIResult{}, fmt.Errorf("invalid loginUi JSON: %w", err)
	}
	return LoginUIResult{Rows: rows, InfoMap: infoMap}, nil
}

// RunLoginAction merges infoMap into src.Variables and runs actionJS (or loginUrl/loginCheckJs)
// in the sandboxed VM, returning updated Cookies & Variables for persistence.
func (e *Engine) RunLoginAction(ctx context.Context, src *BookSource, infoMap map[string]string, actionJS string) (LoginActionResult, error) {
	if src == nil {
		return LoginActionResult{}, errors.New("nil book source")
	}
	if src.Variables == nil {
		src.Variables = map[string]string{}
	}
	for k, v := range infoMap {
		src.Variables[k] = v
	}
	code := strings.TrimSpace(actionJS)
	if code == "" {
		code = strings.TrimSpace(src.LoginCheckJS)
	}
	if code == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(src.LoginURL)), "@js:") {
		code = strings.TrimSpace(src.LoginURL)[4:]
	}
	msg := ""
	if code != "" {
		if strings.HasPrefix(strings.ToLower(code), "@js:") {
			code = code[4:]
		}
		if strings.TrimSpace(src.MainJS) != "" {
			code = src.MainJS + "\n;" + code
		}
		res, err := e.evalSourceJS(ctx, src, code, map[string]any{"result": infoMap}, nil)
		if err != nil {
			return LoginActionResult{}, err
		}
		msg = strings.TrimSpace(res)
	}
	return LoginActionResult{
		Message: msg,
		State: SourceState{
			Cookies:   copyMap(src.Cookies),
			Variables: copyMap(src.Variables),
		},
	}, nil
}

// EvalRuleSubJS evaluates a RuleSub's optional pre/post-processing JS script on fetched bytes.
func (e *Engine) EvalRuleSubJS(ctx context.Context, sub RuleSub, rawBody string) (string, error) {
	if strings.TrimSpace(sub.JS) == "" {
		return rawBody, nil
	}
	dummy := &BookSource{BookSourceURL: sub.URL, IsTrusted: sub.IsTrusted}
	code := strings.TrimSpace(sub.JS)
	if strings.HasPrefix(strings.ToLower(code), "@js:") {
		code = code[4:]
	}
	return e.evalSourceJS(ctx, dummy, code, map[string]any{"result": rawBody, "baseUrl": sub.URL}, nil)
}

// FetchCover downloads a cover image via SSRF guard and executes src.CoverDecodeJS when present.
func (e *Engine) FetchCover(ctx context.Context, src *BookSource, coverURL string) (CoverResult, error) {
	data, ct, err := e.FetchURL(ctx, src, coverURL, 8<<20)
	if err != nil {
		return CoverResult{}, err
	}
	if src != nil && strings.TrimSpace(src.CoverDecodeJS) != "" {
		decodedB64, err := e.evalSourceJS(ctx, src, src.CoverDecodeJS, map[string]any{
			"result": base64.StdEncoding.EncodeToString(data),
			"src":    coverURL,
		}, nil)
		if err != nil {
			return CoverResult{}, fmt.Errorf("coverDecodeJs: %w", err)
		}
		if dec, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(decodedB64)); decErr == nil && len(dec) > 0 {
			data = dec
		}
	}
	if ct == "" || !strings.HasPrefix(strings.ToLower(ct), "image/") {
		ct = http.DetectContentType(data)
	}
	if !strings.HasPrefix(strings.ToLower(ct), "image/") {
		return CoverResult{}, errors.New("upstream cover is not an image")
	}
	return CoverResult{Data: data, ContentType: ct}, nil
}

// EvalJS runs arbitrary JS inside the sandboxed Goja VM (used by rules and OOM/watchdog tests).
func (e *Engine) EvalJS(ctx context.Context, code string) (string, error) {
	return e.evalSourceJS(ctx, nil, code, nil, nil)
}

func (e *Engine) evalSourceJS(ctx context.Context, src *BookSource, code string, args map[string]any, ruleVars map[string]string) (string, error) {
	return e.evalSourceJSWithCache(ctx, src, code, args, ruleVars, nil)
}

func (e *Engine) evalSourceJSWithCache(ctx context.Context, src *BookSource, code string, args map[string]any, ruleVars map[string]string, contentCache map[string]string) (string, error) {
	if err := detectBrowserFeature(code); err != nil {
		return "", err
	}
	vm := goja.New()
	vm.SetMaxCallStackSize(256)

	timeout := e.jsTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	timer := time.AfterFunc(timeout, func() { vm.Interrupt("script timeout") })
	defer timer.Stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt("context canceled")
		case <-done:
		}
	}()

	if ruleVars == nil {
		ruleVars = map[string]string{}
	}
	if contentCache == nil {
		contentCache = map[string]string{}
	}
	if src != nil && src.Variables == nil {
		src.Variables = map[string]string{}
	}
	if src != nil && src.Cookies == nil {
		src.Cookies = map[string]string{}
	}

	var toastMsg string
	javaObj := map[string]any{
		"ajax": func(rawURL string) string {
			b, _, err := e.FetchURL(ctx, src, rawURL, 4<<20)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return string(b)
		},
		"connect": func(rawURL string) map[string]any {
			fr, err := e.fetchDetail(ctx, src, rawURL, 4<<20)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return map[string]any{
				"body":   func() string { return string(fr.Body) },
				"code":   func() int { return fr.StatusCode },
				"url":    func() string { return fr.FinalURL },
				"header": func(k string) string { return fr.Headers.Get(k) },
			}
		},
		"get": func(rawURL string, hdrs map[string]any) map[string]any {
			if len(hdrs) > 0 {
				hmap := map[string]string{}
				for k, v := range hdrs {
					hmap[k] = fmt.Sprint(v)
				}
				hb, _ := json.Marshal(map[string]any{"headers": hmap})
				rawURL = rawURL + "," + string(hb)
			}
			fr, err := e.fetchDetail(ctx, src, rawURL, 4<<20)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return map[string]any{"body": func() string { return string(fr.Body) }, "code": func() int { return fr.StatusCode }}
		},
		"post": func(rawURL, body string, hdrs map[string]any) map[string]any {
			hmap := map[string]string{}
			for k, v := range hdrs {
				hmap[k] = fmt.Sprint(v)
			}
			opt, _ := json.Marshal(map[string]any{"method": "POST", "body": body, "headers": hmap})
			fr, err := e.fetchDetail(ctx, src, rawURL+","+string(opt), 4<<20)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return map[string]any{"body": func() string { return string(fr.Body) }, "code": func() int { return fr.StatusCode }}
		},
		"put":              func(k, v string) string { ruleVars[k] = v; return v },
		"getVar":           func(k string) string { return ruleVars[k] },
		"base64Encode":     func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
		"base64Decode":     func(s string) string { b, _ := base64.StdEncoding.DecodeString(s); return string(b) },
		"hexDecodeToString": func(s string) string { b, _ := hex.DecodeString(s); return string(b) },
		"md5Encode":        func(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) },
		"md5Encode16":      func(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:])[8:24] },
		"encodeURI":        func(s string) string { return url.QueryEscape(s) },
		"cacheContent":     func(u, content string) { contentCache[u] = content },
		"getCachedContent": func(u string) string { return contentCache[u] },
		"toast":            func(s string) { toastMsg = s },
		"log":              func(s any) {},
	}
	sourceObj := map[string]any{
		"getKey": func() string {
			if src != nil {
				return src.BookSourceURL
			}
			return ""
		},
		"getVariable": func() string {
			if src != nil {
				return src.Variables["_sourceVariable"]
			}
			return ""
		},
		"setVariable": func(v string) {
			if src != nil {
				src.Variables["_sourceVariable"] = v
			}
		},
		"getLoginInfoMap": func() map[string]string {
			if src != nil {
				return copyMap(src.Variables)
			}
			return map[string]string{}
		},
		"putLoginInfo": func(raw string) {
			if src == nil {
				return
			}
			var m map[string]any
			if json.Unmarshal([]byte(raw), &m) == nil {
				for k, v := range m {
					src.Variables[k] = fmt.Sprint(v)
				}
			}
		},
		"getLoginHeader": func() string {
			if src != nil {
				return src.Variables["_loginHeader"]
			}
			return ""
		},
		"putLoginHeader": func(v string) {
			if src != nil {
				src.Variables["_loginHeader"] = v
			}
		},
	}
	cookieObj := map[string]any{
		"getCookie": func(rawURL string) string {
			if src == nil {
				return ""
			}
			if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
				return lookupCookieForHost(src.Cookies, u.Hostname())
			}
			return src.Cookies[rawURL]
		},
		"setCookie": func(rawURL, ck string) {
			if src == nil {
				return
			}
			host := rawURL
			if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
				host = u.Hostname()
			}
			src.Cookies[host] = ck
		},
		"removeCookie": func(rawURL string) {
			if src == nil {
				return
			}
			host := rawURL
			if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
				host = u.Hostname()
			}
			delete(src.Cookies, host)
		},
	}
	_ = vm.Set("java", javaObj)
	_ = vm.Set("source", sourceObj)
	_ = vm.Set("cookie", cookieObj)
	for k, v := range args {
		_ = vm.Set(k, v)
	}
	// Inject book.getVariable / book.putVariable helper if book isn't overridden or wrap map.
	if bArg, ok := args["book"].(map[string]any); ok {
		bArg["getVariable"] = func(k string) string { return ruleVars["book:"+k] }
		bArg["putVariable"] = func(k, v string) { ruleVars["book:"+k] = v }
		_ = vm.Set("book", bArg)
	}
	if src != nil && strings.TrimSpace(src.JSLib) != "" {
		if _, err := vm.RunString(src.JSLib); err != nil {
			return "", err
		}
	}
	val, err := vm.RunString(code)
	if err != nil {
		return "", err
	}
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return toastMsg, nil
	}
	return val.String(), nil
}

func (e *Engine) callMainJS(ctx context.Context, src *BookSource, fnName string, args map[string]any) (string, error) {
	if err := detectBrowserFeature(src.MainJS); err != nil {
		return "", err
	}
	var callExpr string
	switch fnName {
	case "search":
		callExpr = `JSON.stringify(search(key, page))`
	case "explore":
		callExpr = `JSON.stringify(explore(url, page))`
	case "getBookInfo":
		callExpr = `typeof getBookInfo === 'function' ? JSON.stringify(getBookInfo(book)) : JSON.stringify(book)`
	case "getChapters":
		callExpr = `JSON.stringify(getChapters(book))`
	case "getContent":
		callExpr = `String(getContent(chapter, book, nextChapterUrl))`
	default:
		return "", fmt.Errorf("unknown mainJs function %q", fnName)
	}
	script := src.MainJS + "\n;(" + callExpr + ");"
	return e.evalSourceJS(ctx, src, script, args, nil)
}

func (e *Engine) mainJsList(ctx context.Context, src *BookSource, fnName string, args map[string]any) ([]SearchBook, error) {
	resStr, err := e.callMainJS(ctx, src, fnName, args)
	if err != nil {
		return nil, err
	}
	var items []SearchBook
	if err := json.Unmarshal([]byte(resStr), &items); err != nil {
		return nil, err
	}
	for i := range items {
		items[i].SourceID = src.SourceID
		items[i].SourceName = src.BookSourceName
		items[i].SourceType = src.BookSourceType
		if items[i].BookURL != "" {
			items[i].BookURL = resolveAbsURL(src.BookSourceURL, items[i].BookURL)
		}
		if items[i].CoverURL != "" {
			items[i].CoverURL = resolveAbsURL(src.BookSourceURL, items[i].CoverURL)
		}
	}
	return items, nil
}

func (e *Engine) parseBookList(ctx context.Context, raw []byte, baseURL string, src *BookSource, r *SearchRule) ([]SearchBook, error) {
	if r == nil || strings.TrimSpace(r.BookList) == "" {
		return nil, nil
	}
	vars := map[string]string{}
	items := e.evalRuleList(ctx, src, raw, r.BookList, vars)
	out := make([]SearchBook, 0, len(items))
	for _, it := range items {
		itemVars := copyMap(vars)
		name := strings.TrimSpace(e.evalRuleField(ctx, src, it, r.Name, itemVars))
		if name == "" {
			continue
		}
		bURL := strings.TrimSpace(e.evalRuleField(ctx, src, it, r.BookURL, itemVars))
		if bURL != "" {
			bURL = resolveAbsURL(baseURL, bURL)
		}
		cov := strings.TrimSpace(e.evalRuleField(ctx, src, it, r.CoverURL, itemVars))
		if cov != "" {
			cov = resolveAbsURL(baseURL, cov)
		}
		out = append(out, SearchBook{
			Name:        name,
			Author:      strings.TrimSpace(e.evalRuleField(ctx, src, it, r.Author, itemVars)),
			Kind:        strings.TrimSpace(e.evalRuleField(ctx, src, it, r.Kind, itemVars)),
			Intro:       strings.TrimSpace(e.evalRuleField(ctx, src, it, r.Intro, itemVars)),
			CoverURL:    cov,
			WordCount:   strings.TrimSpace(e.evalRuleField(ctx, src, it, r.WordCount, itemVars)),
			LastChapter: strings.TrimSpace(e.evalRuleField(ctx, src, it, r.LastChapter, itemVars)),
			BookURL:     bURL,
			SourceID:    src.SourceID,
			SourceName:  src.BookSourceName,
			SourceType:  src.BookSourceType,
		})
	}
	return out, nil
}

func (e *Engine) expandURL(ctx context.Context, src *BookSource, tmpl, key string, page int) string {
	trimmed := strings.TrimSpace(tmpl)
	if strings.HasPrefix(strings.ToLower(trimmed), "@js:") {
		if res, err := e.evalSourceJS(ctx, src, trimmed[4:], map[string]any{"key": key, "page": page}, nil); err == nil {
			return strings.TrimSpace(res)
		}
	}
	out := templateExprRe.ReplaceAllStringFunc(trimmed, func(m string) string {
		expr := strings.TrimSpace(m[2 : len(m)-2])
		switch expr {
		case "key":
			return url.QueryEscape(key)
		case "page":
			return strconv.Itoa(page)
		default:
			if res, err := e.evalSourceJS(ctx, src, expr, map[string]any{"key": key, "page": page}, nil); err == nil {
				return res
			}
			return m
		}
	})
	return out
}

func resolveAbsURL(baseStr, refStr string) string {
	refStr = strings.TrimSpace(refStr)
	if refStr == "" || strings.HasPrefix(refStr, "http://") || strings.HasPrefix(refStr, "https://") {
		return refStr
	}
	bu, err := url.Parse(baseStr)
	if err != nil {
		return refStr
	}
	ru, err := url.Parse(refStr)
	if err != nil {
		return refStr
	}
	return bu.ResolveReference(ru).String()
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
