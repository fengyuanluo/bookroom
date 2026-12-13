// Ported source check phases, invalid-group markers, batch actions and import preview/commit
// workflows from 阅读Sigma (legado-E): CheckSourceService.kt, BookSourceActivity.kt,
// ImportBookSourceViewModel.kt, ReplaceRuleActivity.kt
// (https://github.com/Luoyacheng/legado-E, GPL-3.0).
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/searchrank"
)

func (s *Server) GetDiscoverBookInfo(ctx context.Context, r api.GetDiscoverBookInfoRequestObject) (api.GetDiscoverBookInfoResponseObject, error) {
	rctx := rc(ctx)
	userID := currentUser(ctx).ID
	sourceID := strings.TrimSpace(r.Params.Source)
	bookURL := strings.TrimSpace(r.Params.Url)
	if sourceID == "" || bookURL == "" {
		return nil, apperr.BadRequest("source and url query parameters are required")
	}
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	src, err := s.Legado.GetSource(rctx, sourceID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	info, err := s.Worker.BookInfo(rctx, src, bookURL)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	s.backfillBookInfo(rctx, src, bookURL, &info)

	resp := map[string]any{
		"sourceId":    src.SourceID,
		"sourceName":  src.BookSourceName,
		"sourceType":  src.BookSourceType,
		"bookUrl":     bookURL,
		"name":        info.Name,
		"author":      info.Author,
		"kind":        info.Kind,
		"intro":       info.Intro,
		"coverUrl":    info.CoverURL,
		"wordCount":   info.WordCount,
		"lastChapter": info.LastChapter,
		"inLibrary":   false,
	}

	// Annotate library membership by normalized work key against the current user's library.
	if s.Lib != nil && strings.TrimSpace(info.Name) != "" {
		targetKey := searchrank.WorkKey(info.Name, info.Author)
		bp, lerr := s.Lib.List(rctx, userID, library.ListQuery{Q: info.Name, Limit: 30, Desc: true})
		if lerr == nil {
			for _, b := range bp.Items {
				author := strings.Join(b.Authors, ", ")
				if searchrank.WorkKey(b.Title, author) != targetKey {
					continue
				}
				wid := ""
				if b.WorkId != nil {
					wid = *b.WorkId
				}
				isSer := s.Serial != nil && wid != "" && strings.EqualFold(string(b.Format), "EPUB") && s.Serial.IsSerialWork(rctx, wid)
				resp["inLibrary"] = true
				resp["bookHash"] = b.Hash
				if wid != "" {
					resp["workId"] = wid
				}
				resp["format"] = string(b.Format)
				resp["isSerial"] = isSer
				break
			}
		}
	}

	return jsonDiscoverResp(http.StatusOK, resp), nil
}

// bookInfoBackfillTimeout bounds the recovery search triggered by an empty detail payload.
const bookInfoBackfillTimeout = 20 * time.Second

// backfillBookInfo recovers detail metadata when an upstream JSON detail endpoint returns a
// partial payload with an empty name. BOOK2API · Z-Library does exactly this whenever its mirror
// scrape fails (200 with only id/downloadUrls), while the same book keeps full metadata in the
// search feed. We therefore re-query search by the title slug embedded in the book URL and merge
// ONLY an exact book-URL match, never an approximate one.
func (s *Server) backfillBookInfo(ctx context.Context, src *legado.BookSource, bookURL string, info *legado.BookInfo) {
	if s == nil || s.Worker == nil || src == nil || info == nil || strings.TrimSpace(info.Name) != "" {
		return
	}
	query := bookTitleHint(bookURL)
	if query == "" {
		return
	}
	bctx, cancel := context.WithTimeout(ctx, bookInfoBackfillTimeout)
	defer cancel()
	books, err := s.Worker.Search(bctx, src, query, 1)
	if err != nil {
		return
	}
	want := bookURLKey(bookURL, 0)
	if want == "" {
		return
	}
	for _, b := range books {
		if bookURLKey(b.BookURL, 0) != want {
			continue
		}
		if info.Name == "" {
			info.Name = strings.TrimSpace(b.Name)
		}
		if info.Author == "" {
			info.Author = strings.TrimSpace(b.Author)
		}
		if info.Kind == "" {
			info.Kind = strings.TrimSpace(b.Kind)
		}
		if info.Intro == "" {
			info.Intro = strings.TrimSpace(b.Intro)
		}
		if info.CoverURL == "" {
			info.CoverURL = strings.TrimSpace(b.CoverURL)
		}
		if info.WordCount == "" {
			info.WordCount = strings.TrimSpace(b.WordCount)
		}
		if info.LastChapter == "" {
			info.LastChapter = strings.TrimSpace(b.LastChapter)
		}
		return
	}
}

// bookURLKey canonicalizes a book URL for equality. Channel wrappers such as
// /c/zlib/book?id=<upstream-url> compare by the wrapped URL, so a host/prefix difference in the
// wrapper never defeats the match. query is cleared to ignore tracking parameters.
func bookURLKey(raw string, depth int) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || depth > 2 {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if id := strings.TrimSpace(u.Query().Get("id")); isHTTPURL(id) && id != raw {
		return bookURLKey(id, depth+1)
	}
	u.Fragment = ""
	u.RawQuery = ""
	return strings.TrimRight(u.String(), "/")
}

// bookTitleHint extracts a human-readable title from a book URL's last path segment, peeling one
// level of channel-wrapper `?id=` indirection (e.g. book2api /c/zlib/book?id=https://.../<title>.html).
// It returns "" for identifier-only slugs and opaque route leaves so we never search for "12345"
// or "book".
func bookTitleHint(raw string) string {
	raw = strings.TrimSpace(raw)
	for depth := 0; depth < 3 && raw != ""; depth++ {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if id := strings.TrimSpace(u.Query().Get("id")); isHTTPURL(id) && id != raw {
			raw = id
			continue
		}
		base := path.Base(u.Path)
		if decoded, derr := url.PathUnescape(base); derr == nil {
			base = decoded
		}
		base = strings.TrimSuffix(base, path.Ext(base))
		base = strings.NewReplacer("-", " ", "_", " ", "+", " ").Replace(base)
		base = strings.Join(strings.Fields(base), " ")
		if !hasTitleLetters(base) || isOpaqueRouteLeaf(base) {
			return ""
		}
		return base
	}
	return ""
}

func isHTTPURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func hasTitleLetters(s string) bool {
	letters := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters >= 2
}

// isOpaqueRouteLeaf reports API route terminators that name the endpoint, not the book.
// Channel wrappers such as book2api /c/tg_soshu_shenqi/book?id=<opaque id> expose the title
// only inside the id (or nowhere), so treating "book" as a title would fire a garbage
// backfill search for the literal word "book".
func isOpaqueRouteLeaf(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "book", "books", "bookinfo", "detail", "details", "info", "read", "chapter", "content":
		return true
	}
	return false
}

// ───────────────────────── BookSource selection, groups, import preview/commit ─────────────────────────

func (s *Server) ExportSelectedLegadoSources(ctx context.Context, r api.ExportSelectedLegadoSourcesRequestObject) (api.ExportSelectedLegadoSourcesResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	items, err := s.Legado.ListSourcesByIDs(rc(ctx), r.Body.Ids)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, items, [2]string{"Content-Disposition", `attachment; filename="bookSource.json"`}), nil
}

func (s *Server) ListLegadoSourceGroups(ctx context.Context, _ api.ListLegadoSourceGroupsRequestObject) (api.ListLegadoSourceGroupsResponseObject, error) {
	items, err := s.Legado.ListSourceGroups(rc(ctx))
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"items": items}), nil
}

func (s *Server) RenameLegadoSourceGroup(ctx context.Context, r api.RenameLegadoSourceGroupRequestObject) (api.RenameLegadoSourceGroupResponseObject, error) {
	if r.Body == nil || strings.TrimSpace(r.Body.From) == "" || strings.TrimSpace(r.Body.To) == "" {
		return nil, apperr.BadRequest("from and to are required")
	}
	n, err := s.Legado.RenameSourceGroup(rc(ctx), r.Body.From, r.Body.To)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) RemoveLegadoSourceGroup(ctx context.Context, r api.RemoveLegadoSourceGroupRequestObject) (api.RemoveLegadoSourceGroupResponseObject, error) {
	if r.Body == nil || strings.TrimSpace(r.Body.Name) == "" {
		return nil, apperr.BadRequest("name is required")
	}
	n, err := s.Legado.RemoveSourceGroup(rc(ctx), r.Body.Name)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) BatchLegadoSources(ctx context.Context, r api.BatchLegadoSourcesRequestObject) (api.BatchLegadoSourcesResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	n, err := s.Legado.BatchSources(rc(ctx), r.Body.Ids, string(r.Body.Action), derefStr(r.Body.Group))
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	for _, id := range r.Body.Ids {
		s.kindsCache.delete(id)
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) resolveImportPreviewBytes(ctx context.Context, body *api.LegadoImportPreviewRequest) ([]byte, error) {
	if body == nil {
		return nil, apperr.BadRequest("text or url is required")
	}
	text := strings.TrimSpace(derefStr(body.Text))
	rawURL := strings.TrimSpace(derefStr(body.Url))
	if (text == "" && rawURL == "") || (text != "" && rawURL != "") {
		return nil, apperr.BadRequest("exactly one of text or url must be provided")
	}
	if text != "" {
		return []byte(text), nil
	}
	if s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, apperr.BadRequest("url must be a valid http or https URL")
	}
	// SSRF-guarded plain fetch inside isolated worker (never trusted, never executes JS).
	raw, err := s.Worker.FetchRuleSub(ctx, legado.RuleSub{
		Name:      "import-preview",
		URL:       rawURL,
		IsTrusted: false,
	})
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	return raw, nil
}

func (s *Server) PreviewLegadoSourceImport(ctx context.Context, r api.PreviewLegadoSourceImportRequestObject) (api.PreviewLegadoSourceImportResponseObject, error) {
	rctx := rc(ctx)
	raw, err := s.resolveImportPreviewBytes(rctx, r.Body)
	if err != nil {
		return nil, err
	}
	preview, err := s.Legado.PreviewSourceImport(rctx, raw)
	if err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	return jsonDiscoverResp(http.StatusOK, preview), nil
}

func (s *Server) CommitLegadoSourceImport(ctx context.Context, r api.CommitLegadoSourceImportRequestObject) (api.CommitLegadoSourceImportResponseObject, error) {
	if r.Body == nil || len(r.Body.Sources) == 0 {
		return nil, apperr.BadRequest("sources must not be empty")
	}
	// Round-trip through JSON so OpenAPI additionalProperties (rule objects, mainJs, etc.) are preserved verbatim.
	raw, err := json.Marshal(r.Body.Sources)
	if err != nil {
		return nil, apperr.BadRequest("invalid sources payload")
	}
	var sources []legado.BookSource
	if err := json.Unmarshal(raw, &sources); err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	saved, itemErrs, err := s.Legado.CommitSourceImport(rc(ctx), legado.SourceImportCommitOptions{
		Sources:     sources,
		CustomGroup: derefStr(r.Body.CustomGroup),
		AppendGroup: derefBool(r.Body.AppendGroup),
		KeepName:    derefBool(r.Body.KeepName),
		KeepGroup:   derefBool(r.Body.KeepGroup),
		KeepEnabled: derefBool(r.Body.KeepEnabled),
	})
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	for _, out := range saved {
		s.kindsCache.delete(out.SourceID)
	}
	resp := map[string]any{"items": saved, "imported": len(saved), "failed": len(itemErrs)}
	if len(itemErrs) > 0 {
		resp["errors"] = itemErrs
	}
	return jsonDiscoverResp(http.StatusCreated, resp), nil
}

// ───────────────────────── CheckSource SSE (Legado CheckSourceService parity) ─────────────────────────

type sourceCheckOptions struct {
	Keyword        string
	Timeout        time.Duration
	CheckDomain    bool
	CheckSearch    bool
	CheckDiscovery bool
	CheckInfo      bool
	CheckCategory  bool
	CheckContent   bool
}

func parseSourceCheckOptions(b *api.LegadoSourceCheckRequest) sourceCheckOptions {
	opt := sourceCheckOptions{
		Keyword:        "我的",
		Timeout:        180 * time.Second,
		CheckDomain:    false,
		CheckSearch:    true,
		CheckDiscovery: true,
		CheckInfo:      true,
		CheckCategory:  true,
		CheckContent:   true,
	}
	if b == nil {
		return opt
	}
	if kw := strings.TrimSpace(derefStr(b.Keyword)); kw != "" {
		opt.Keyword = kw
	}
	if b.TimeoutSeconds != nil {
		sec := *b.TimeoutSeconds
		if sec < 10 {
			sec = 10
		}
		if sec > 600 {
			sec = 600
		}
		opt.Timeout = time.Duration(sec) * time.Second
	}
	if b.CheckDomain != nil {
		opt.CheckDomain = *b.CheckDomain
	}
	if b.CheckSearch != nil {
		opt.CheckSearch = *b.CheckSearch
	}
	if b.CheckDiscovery != nil {
		opt.CheckDiscovery = *b.CheckDiscovery
	}
	if b.CheckInfo != nil {
		opt.CheckInfo = *b.CheckInfo
	}
	if b.CheckCategory != nil {
		opt.CheckCategory = *b.CheckCategory
	}
	if b.CheckContent != nil {
		opt.CheckContent = *b.CheckContent
	}
	return opt
}

func (s *Server) CheckLegadoSourcesSSE(ctx context.Context, r api.CheckLegadoSourcesSSERequestObject) (api.CheckLegadoSourcesSSEResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	rctx := rc(ctx)
	opt := parseSourceCheckOptions(r.Body)
	sources, err := s.Legado.ListSourcesByIDs(rctx, r.Body.Ids)
	if err != nil {
		return nil, err
	}

	return discoverWriter(func(w http.ResponseWriter) error {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		var writeMu sync.Mutex
		sendEvent := func(event string, payload any) {
			raw, err := json.Marshal(payload)
			if err != nil {
				return
			}
			writeMu.Lock()
			defer writeMu.Unlock()
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
			if flusher != nil {
				flusher.Flush()
			}
		}

		total := len(sources)
		sendEvent("progress", map[string]any{"done": 0, "total": total})

		var doneCount, passedCount, failedCount atomic.Int32
		const maxWorkers = 4
		sem := make(chan struct{}, maxWorkers)
		var wg sync.WaitGroup

		for _, src := range sources {
			if rctx.Err() != nil {
				break
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(src legado.BookSource) {
				defer wg.Done()
				defer func() { <-sem }()
				if rctx.Err() != nil {
					return
				}
				res := s.checkSingleLegadoSource(rctx, &src, opt)
				if rctx.Err() != nil {
					return
				}
				_ = s.Legado.UpdateSourceCheckResult(rctx, src.SourceID, res.Group, res.RespondTime)
				if res.Ok {
					passedCount.Add(1)
				} else {
					failedCount.Add(1)
				}
				done := int(doneCount.Add(1))
				sendEvent("result", res)
				sendEvent("progress", map[string]any{
					"done":       done,
					"total":      total,
					"sourceId":   src.SourceID,
					"sourceName": src.BookSourceName,
				})
			}(src)
		}
		wg.Wait()

		sendEvent("done", map[string]any{
			"total":  total,
			"passed": int(passedCount.Load()),
			"failed": int(failedCount.Load()),
		})
		return nil
	}), nil
}

type singleCheckResult struct {
	SourceID      string   `json:"sourceId"`
	SourceName    string   `json:"sourceName"`
	Ok            bool     `json:"ok"`
	InvalidGroups []string `json:"invalidGroups"`
	Group         string   `json:"group"`
	RespondTime   int64    `json:"respondTime"`
}

func (s *Server) checkSingleLegadoSource(parentCtx context.Context, src *legado.BookSource, opt sourceCheckOptions) singleCheckResult {
	start := time.Now()
	group := legado.RemoveInvalidGroupTokens(src.BookSourceGroup)
	addInvalid := func(tok string) {
		group = legado.AddGroupTokens(group, tok)
	}
	classifyUnexpected := func(err error) {
		if err == nil {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			addInvalid("校验超时")
			return
		}
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") {
			addInvalid("校验超时")
			return
		}
		if strings.Contains(lower, "script") || strings.Contains(lower, "goja") || strings.Contains(lower, "js:") || strings.Contains(lower, "js ") {
			addInvalid("js失效")
			return
		}
		addInvalid("网站失效")
	}

	checkCtx, cancel := context.WithTimeout(parentCtx, opt.Timeout)
	defer cancel()

	// Phase 1: domain reachability (SSRF-guarded via isolated worker).
	domainFailed := false
	if opt.CheckDomain {
		rawURL := strings.SplitN(strings.TrimSpace(src.BookSourceURL), "#", 2)[0]
		u, uerr := url.Parse(rawURL)
		if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			addInvalid("域名失效")
			domainFailed = true
		} else {
			origin := u.Scheme + "://" + u.Host
			dctx, dcancel := context.WithTimeout(checkCtx, 3*time.Second)
			_, derr := s.Worker.FetchRuleSub(dctx, legado.RuleSub{
				Name:      src.BookSourceName,
				URL:       origin,
				IsTrusted: src.IsTrusted,
			})
			dcancel()
			if derr != nil && !isDomainReachableErr(derr) {
				addInvalid("域名失效")
				domainFailed = true
			}
		}
	}

	// Phase 2: search -> info -> toc -> content
	if !domainFailed && opt.CheckSearch && checkCtx.Err() == nil {
		if strings.TrimSpace(src.SearchURL) == "" && strings.TrimSpace(src.MainJS) == "" {
			addInvalid("搜索链接规则为空")
		} else {
			kw := opt.Keyword
			if src.RuleSearch != nil && strings.TrimSpace(src.RuleSearch.CheckKeyWord) != "" {
				kw = strings.TrimSpace(strings.SplitN(src.RuleSearch.CheckKeyWord, "::", 2)[0])
			}
			hits, err := s.Worker.Search(checkCtx, src, kw, 1)
			if err != nil {
				classifyUnexpected(err)
			} else if len(hits) == 0 {
				addInvalid("搜索失效")
			} else {
				s.checkSourceBook(checkCtx, src, hits[0].BookURL, true, opt, addInvalid, classifyUnexpected)
			}
		}
	}

	// Phase 3: discovery -> info -> toc -> content
	if !domainFailed && opt.CheckDiscovery && strings.TrimSpace(src.ExploreURL) != "" && checkCtx.Err() == nil {
		kinds, kerr := s.evalOrGetDynamicExploreKinds(checkCtx, src, true)
		if kerr != nil {
			classifyUnexpected(kerr)
		} else {
			firstURL := ""
			for _, k := range kinds {
				if strings.TrimSpace(k.URL) != "" {
					firstURL = strings.TrimSpace(k.URL)
					break
				}
			}
			if firstURL == "" {
				addInvalid("发现规则为空")
			} else {
				hits, err := s.Worker.Explore(checkCtx, src, firstURL, 1)
				if err != nil {
					classifyUnexpected(err)
				} else if len(hits) == 0 {
					addInvalid("发现失效")
				} else {
					s.checkSourceBook(checkCtx, src, hits[0].BookURL, false, opt, addInvalid, classifyUnexpected)
				}
			}
		}
	}

	if errors.Is(checkCtx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil {
		addInvalid("校验超时")
	}

	elapsed := time.Since(start).Milliseconds()
	if elapsed <= 0 {
		elapsed = 1
	}
	invalids := legado.InvalidGroupTokens(group)
	return singleCheckResult{
		SourceID:      src.SourceID,
		SourceName:    src.BookSourceName,
		Ok:            len(invalids) == 0,
		InvalidGroups: invalids,
		Group:         group,
		RespondTime:   elapsed,
	}
}

func (s *Server) checkSourceBook(
	ctx context.Context,
	src *legado.BookSource,
	bookURL string,
	isSearch bool,
	opt sourceCheckOptions,
	addInvalid func(string),
	classifyUnexpected func(error),
) {
	if !opt.CheckInfo || strings.TrimSpace(bookURL) == "" {
		return
	}
	bookType := "搜索"
	if !isSearch {
		bookType = "发现"
	}
	info, err := s.Worker.BookInfo(ctx, src, bookURL)
	if err != nil {
		classifyUnexpected(err)
		return
	}
	if !opt.CheckCategory || src.BookSourceType == legado.SourceTypeFile {
		return
	}
	tocURL := strings.TrimSpace(info.TocURL)
	if tocURL == "" {
		tocURL = bookURL
	}
	chs, err := s.Worker.Toc(ctx, src, tocURL, &info)
	if err != nil {
		classifyUnexpected(err)
		return
	}
	filtered := make([]legado.Chapter, 0, 2)
	for _, ch := range chs {
		if ch.IsVolume && strings.HasPrefix(ch.URL, ch.Title) {
			continue
		}
		filtered = append(filtered, ch)
		if len(filtered) >= 2 {
			break
		}
	}
	if len(filtered) == 0 {
		addInvalid(bookType + "目录失效")
		return
	}
	if !opt.CheckContent {
		return
	}
	nextURL := filtered[0].URL
	if len(filtered) > 1 {
		nextURL = filtered[1].URL
	}
	content, err := s.Worker.Chapter(ctx, src, filtered[0].URL, nextURL, &info)
	if err != nil {
		classifyUnexpected(err)
		return
	}
	if strings.TrimSpace(content) == "" {
		addInvalid(bookType + "正文失效")
	}
}

// isDomainReachableErr returns true when the upstream host responded over HTTP (even with 4xx/5xx),
// proving the domain itself is reachable.
func isDomainReachableErr(err error) bool {
	if err == nil {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unexpected status:") || strings.Contains(lower, "http 4") || strings.Contains(lower, "http 5")
}

// ───────────────────────── ReplaceRule selection, groups, import preview/commit ─────────────────────────

func (s *Server) ExportSelectedLegadoReplaceRules(ctx context.Context, r api.ExportSelectedLegadoReplaceRulesRequestObject) (api.ExportSelectedLegadoReplaceRulesResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	items, err := s.Legado.ListReplaceRulesByIDs(rc(ctx), r.Body.Ids)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, items, [2]string{"Content-Disposition", `attachment; filename="replaceRule.json"`}), nil
}

func (s *Server) ListLegadoReplaceRuleGroups(ctx context.Context, _ api.ListLegadoReplaceRuleGroupsRequestObject) (api.ListLegadoReplaceRuleGroupsResponseObject, error) {
	items, err := s.Legado.ListReplaceRuleGroups(rc(ctx))
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"items": items}), nil
}

func (s *Server) RenameLegadoReplaceRuleGroup(ctx context.Context, r api.RenameLegadoReplaceRuleGroupRequestObject) (api.RenameLegadoReplaceRuleGroupResponseObject, error) {
	if r.Body == nil || strings.TrimSpace(r.Body.From) == "" || strings.TrimSpace(r.Body.To) == "" {
		return nil, apperr.BadRequest("from and to are required")
	}
	n, err := s.Legado.RenameReplaceRuleGroup(rc(ctx), r.Body.From, r.Body.To)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) RemoveLegadoReplaceRuleGroup(ctx context.Context, r api.RemoveLegadoReplaceRuleGroupRequestObject) (api.RemoveLegadoReplaceRuleGroupResponseObject, error) {
	if r.Body == nil || strings.TrimSpace(r.Body.Name) == "" {
		return nil, apperr.BadRequest("name is required")
	}
	n, err := s.Legado.RemoveReplaceRuleGroup(rc(ctx), r.Body.Name)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) BatchLegadoReplaceRules(ctx context.Context, r api.BatchLegadoReplaceRulesRequestObject) (api.BatchLegadoReplaceRulesResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	n, err := s.Legado.BatchReplaceRules(rc(ctx), r.Body.Ids, string(r.Body.Action), derefStr(r.Body.Group))
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"affected": n}), nil
}

func (s *Server) PreviewLegadoReplaceRuleImport(ctx context.Context, r api.PreviewLegadoReplaceRuleImportRequestObject) (api.PreviewLegadoReplaceRuleImportResponseObject, error) {
	rctx := rc(ctx)
	raw, err := s.resolveImportPreviewBytes(rctx, r.Body)
	if err != nil {
		return nil, err
	}
	preview, err := s.Legado.PreviewReplaceRuleImport(rctx, raw)
	if err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	return jsonDiscoverResp(http.StatusOK, preview), nil
}

func (s *Server) CommitLegadoReplaceRuleImport(ctx context.Context, r api.CommitLegadoReplaceRuleImportRequestObject) (api.CommitLegadoReplaceRuleImportResponseObject, error) {
	if r.Body == nil || len(r.Body.Rules) == 0 {
		return nil, apperr.BadRequest("rules must not be empty")
	}
	raw, err := json.Marshal(r.Body.Rules)
	if err != nil {
		return nil, apperr.BadRequest("invalid replace rules payload")
	}
	var rules []legado.ReplaceRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	saved, itemErrs, err := s.Legado.CommitReplaceRuleImport(rc(ctx), rules, derefStr(r.Body.CustomGroup), derefBool(r.Body.AppendGroup))
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	resp := map[string]any{"items": saved, "imported": len(saved), "failed": len(itemErrs)}
	if len(itemErrs) > 0 {
		resp["errors"] = itemErrs
	}
	return jsonDiscoverResp(http.StatusCreated, resp), nil
}
