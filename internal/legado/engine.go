package legado

import (
	"context"
	"encoding/base64"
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

	"github.com/PaesslerAG/jsonpath"
	"github.com/PuerkitoBio/goquery"
	"github.com/dop251/goja"

	"bookroom/internal/netutil"
)

var browserFeatureRe = regexp.MustCompile(`(?i)(<webjs>|@webjs:|"webview"\s*:\s*(?:true|1)|'webview'\s*:\s*(?:true|1)|\bwebview\s*:\s*(?:true|1)|\bjava\.(?:webView|webViewGetSource|webViewGetOverrideUrl|startBrowser|startBrowserAwait|getVerificationCode)\s*\()`)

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

// FetchURL executes an SSRF-guarded HTTP GET/POST for src and returns body bytes + Content-Type.
func (e *Engine) FetchURL(ctx context.Context, src *BookSource, rawURL string, maxBytes int64) ([]byte, string, error) {
	if err := detectBrowserFeature(rawURL); err != nil {
		return nil, "", err
	}
	method := http.MethodGet
	var bodyReader io.Reader
	extraHeaders := map[string]string{}

	cleanURL := strings.TrimSpace(rawURL)
	if idx := strings.Index(cleanURL, ",{"); idx > 0 {
		optStr := cleanURL[idx+1:]
		cleanURL = strings.TrimSpace(cleanURL[:idx])
		var opt struct {
			Method  string            `json:"method"`
			Body    string            `json:"body"`
			Headers map[string]string `json:"headers"`
			WebView any               `json:"webView"`
		}
		if json.Unmarshal([]byte(optStr), &opt) == nil {
			if opt.WebView == true || fmt.Sprint(opt.WebView) == "true" || fmt.Sprint(opt.WebView) == "1" {
				return nil, "", fmt.Errorf("%w: webView=true", ErrUnsupportedBrowser)
			}
			if m := strings.ToUpper(strings.TrimSpace(opt.Method)); m != "" {
				method = m
			}
			if opt.Body != "" {
				bodyReader = strings.NewReader(opt.Body)
			}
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
		return nil, "", err
	}
	guard := e.guardFor(src)
	if err := guard.ValidateURL(u); err != nil {
		return nil, "", err
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return nil, "", err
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
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	cl := guard.NewHTTPClient(e.httpTimeout)
	resp, err := cl.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, "", err
	}
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode >= 400 {
		if strings.Contains(strings.ToLower(ct), "application/problem+json") {
			var prob UpstreamProblem
			if json.Unmarshal(raw, &prob) == nil && prob.Code != "" {
				if prob.Status == 0 {
					prob.Status = resp.StatusCode
				}
				return nil, ct, &prob
			}
		}
		return nil, ct, fmt.Errorf("upstream HTTP %d from %s", resp.StatusCode, netutil.SanitizeURL(u.String()))
	}
	return raw, ct, nil
}

// ExploreKinds parses a source's exploreUrl (JSON array, "Title::URL" lines, or @js:/<js>).
func (e *Engine) ExploreKinds(ctx context.Context, src *BookSource) ([]ExploreKind, error) {
	if src == nil || strings.TrimSpace(src.ExploreURL) == "" {
		return nil, nil
	}
	raw := strings.TrimSpace(src.ExploreURL)
	if strings.HasPrefix(strings.ToLower(raw), "@js:") {
		res, err := e.evalSourceJS(ctx, src, raw[4:], nil)
		if err != nil {
			return nil, err
		}
		raw = strings.TrimSpace(res)
	} else if strings.HasPrefix(strings.ToLower(raw), "<js>") {
		if end := strings.LastIndex(strings.ToLower(raw), "</js>"); end > 4 {
			res, err := e.evalSourceJS(ctx, src, raw[4:end], nil)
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
	reqURL := expandTemplateURL(src.SearchURL, key, page)
	raw, _, err := e.FetchURL(ctx, src, reqURL, 8<<20)
	if err != nil {
		return nil, err
	}
	return parseBookList(raw, reqURL, src, src.RuleSearch)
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
	reqURL := expandTemplateURL(exploreURL, "", page)
	raw, _, err := e.FetchURL(ctx, src, reqURL, 8<<20)
	if err != nil {
		return nil, err
	}
	rule := src.RuleExplore
	if rule == nil || strings.TrimSpace(rule.BookList) == "" {
		rule = src.RuleSearch
	}
	return parseBookList(raw, reqURL, src, rule)
}

// BookInfo fetches and parses book detail metadata (including tocUrl or downloadUrls).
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
	info.Name = evalField(raw, r.Name)
	info.Author = evalField(raw, r.Author)
	info.Kind = evalField(raw, r.Kind)
	info.Intro = evalField(raw, r.Intro)
	info.WordCount = evalField(raw, r.WordCount)
	info.LastChapter = evalField(raw, r.LastChapter)
	if cov := evalField(raw, r.CoverURL); cov != "" {
		info.CoverURL = resolveAbsURL(bookURL, cov)
	}
	if src.BookSourceType == SourceTypeFile {
		for _, u := range evalFieldList(raw, r.DownloadURLs) {
			info.DownloadURLs = append(info.DownloadURLs, resolveAbsURL(bookURL, u))
		}
	} else {
		toc := evalField(raw, r.TocURL)
		if toc == "" {
			toc = bookURL
		} else {
			toc = resolveAbsURL(bookURL, toc)
		}
		info.TocURL = toc
	}
	return info, nil
}

// Toc fetches chapter entries for a chapter-type source (bookSourceType = 0).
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
	raw, _, err := e.FetchURL(ctx, src, tocURL, 8<<20)
	if err != nil {
		return nil, err
	}
	if src.RuleToc == nil || strings.TrimSpace(src.RuleToc.ChapterList) == "" {
		return nil, errors.New("ruleToc.chapterList is empty")
	}
	items := evalList(raw, src.RuleToc.ChapterList)
	out := make([]Chapter, 0, len(items))
	for i, item := range items {
		title := strings.TrimSpace(evalField(item, src.RuleToc.ChapterName))
		chURL := strings.TrimSpace(evalField(item, src.RuleToc.ChapterURL))
		if title == "" {
			continue
		}
		if chURL != "" {
			chURL = resolveAbsURL(tocURL, chURL)
		}
		isVol := strings.EqualFold(strings.TrimSpace(evalField(item, src.RuleToc.IsVolume)), "true")
		out = append(out, Chapter{Index: i, Title: title, URL: chURL, IsVolume: isVol})
	}
	return out, nil
}

// Chapter fetches and parses one chapter's text content.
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
	raw, _, err := e.FetchURL(ctx, src, chapterURL, 8<<20)
	if err != nil {
		return "", err
	}
	if src.RuleContent == nil || strings.TrimSpace(src.RuleContent.Content) == "" {
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(evalField(raw, src.RuleContent.Content)), nil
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
		})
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
	return e.evalSourceJS(ctx, nil, code, nil)
}

func (e *Engine) evalSourceJS(ctx context.Context, src *BookSource, code string, vars map[string]any) (string, error) {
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
	go func() {
		<-ctx.Done()
		vm.Interrupt("context canceled")
	}()

	javaObj := map[string]any{
		"ajax": func(rawURL string) string {
			b, _, err := e.FetchURL(ctx, src, rawURL, 4<<20)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return string(b)
		},
		"base64Encode": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
		"base64Decode": func(s string) string {
			b, _ := base64.StdEncoding.DecodeString(s)
			return string(b)
		},
	}
	_ = vm.Set("java", javaObj)
	for k, v := range vars {
		_ = vm.Set(k, v)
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
		return "", nil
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
	return e.evalSourceJS(ctx, src, script, args)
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

func parseBookList(raw []byte, baseURL string, src *BookSource, r *SearchRule) ([]SearchBook, error) {
	if r == nil || strings.TrimSpace(r.BookList) == "" {
		return nil, nil
	}
	items := evalList(raw, r.BookList)
	out := make([]SearchBook, 0, len(items))
	for _, it := range items {
		name := strings.TrimSpace(evalField(it, r.Name))
		if name == "" {
			continue
		}
		bURL := strings.TrimSpace(evalField(it, r.BookURL))
		if bURL != "" {
			bURL = resolveAbsURL(baseURL, bURL)
		}
		cov := strings.TrimSpace(evalField(it, r.CoverURL))
		if cov != "" {
			cov = resolveAbsURL(baseURL, cov)
		}
		out = append(out, SearchBook{
			Name:        name,
			Author:      strings.TrimSpace(evalField(it, r.Author)),
			Kind:        strings.TrimSpace(evalField(it, r.Kind)),
			Intro:       strings.TrimSpace(evalField(it, r.Intro)),
			CoverURL:    cov,
			WordCount:   strings.TrimSpace(evalField(it, r.WordCount)),
			LastChapter: strings.TrimSpace(evalField(it, r.LastChapter)),
			BookURL:     bURL,
			SourceID:    src.SourceID,
			SourceName:  src.BookSourceName,
			SourceType:  src.BookSourceType,
		})
	}
	return out, nil
}

func evalList(raw []byte, rule string) [][]byte {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	if strings.HasPrefix(rule, "$.") || strings.HasPrefix(rule, "$[") || strings.HasPrefix(rule, "@json:") {
		expr := strings.TrimPrefix(rule, "@json:")
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		v, err := jsonpath.Get(expr, doc)
		if err != nil {
			return nil
		}
		arr, ok := v.([]any)
		if !ok {
			b, err := json.Marshal(v)
			if err != nil {
				return nil
			}
			return [][]byte{b}
		}
		out := make([][]byte, 0, len(arr))
		for _, elem := range arr {
			if b, err := json.Marshal(elem); err == nil {
				out = append(out, b)
			}
		}
		return out
	}
	// CSS selector via goquery
	sel := strings.TrimPrefix(rule, "@css:")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(raw)))
	if err != nil {
		return nil
	}
	var out [][]byte
	doc.Find(sel).Each(func(_ int, s *goquery.Selection) {
		if h, herr := goquery.OuterHtml(s); herr == nil {
			out = append(out, []byte(h))
		}
	})
	return out
}

func evalField(raw []byte, rule string) string {
	list := evalFieldList(raw, rule)
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func evalFieldList(raw []byte, rule string) []string {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	if strings.HasPrefix(rule, "$.") || strings.HasPrefix(rule, "$[") || strings.HasPrefix(rule, "@json:") {
		expr := strings.TrimPrefix(rule, "@json:")
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		v, err := jsonpath.Get(expr, doc)
		if err != nil || v == nil {
			return nil
		}
		switch t := v.(type) {
		case []any:
			out := make([]string, 0, len(t))
			for _, elem := range t {
				if s := strings.TrimSpace(fmt.Sprint(elem)); s != "" && s != "<nil>" {
					out = append(out, s)
				}
			}
			return out
		default:
			s := strings.TrimSpace(fmt.Sprint(t))
			if s == "" || s == "<nil>" {
				return nil
			}
			return []string{s}
		}
	}
	// Simple CSS / @attr extractor (e.g. "@css:a@href" or "h1@text")
	expr := strings.TrimPrefix(rule, "@css:")
	sel, attr, hasAttr := strings.Cut(expr, "@")
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(raw)))
	if err != nil {
		return nil
	}
	var out []string
	target := doc.Selection
	if strings.TrimSpace(sel) != "" {
		target = doc.Find(strings.TrimSpace(sel))
	}
	target.Each(func(_ int, s *goquery.Selection) {
		var val string
		if !hasAttr || attr == "text" || attr == "textNodes" {
			val = strings.TrimSpace(s.Text())
		} else if attr == "html" {
			val, _ = s.Html()
		} else {
			val = strings.TrimSpace(s.AttrOr(attr, ""))
		}
		if val != "" {
			out = append(out, val)
		}
	})
	return out
}

func expandTemplateURL(tmpl, key string, page int) string {
	out := strings.ReplaceAll(tmpl, "{{key}}", url.QueryEscape(key))
	out = strings.ReplaceAll(out, "{{page}}", strconv.Itoa(page))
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
