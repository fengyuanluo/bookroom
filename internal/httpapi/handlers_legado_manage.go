// Ported source check phases, invalid-group markers, batch actions and import preview/commit
// workflows from 阅读Sigma (legado-E): CheckSourceService.kt, BookSourceActivity.kt,
// ImportBookSourceViewModel.kt, ReplaceRuleActivity.kt
// (https://github.com/Luoyacheng/legado-E, GPL-3.0).
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/singleflight"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/netutil"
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
	bookURL = stripClientURLOptions(bookURL)
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, err
	}
	if s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	infoCtx, infoCancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	info, err := s.Worker.BookInfo(infoCtx, src, bookURL)
	infoCancel()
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

	// Annotate library membership by normalized work key against the current user's library (isolated by media type).
	if s.Lib != nil && strings.TrimSpace(info.Name) != "" {
		targetKey := searchrank.WorkKeyForMedia(info.Name, info.Author, src.BookSourceType)
		lq := library.ListQuery{Q: info.Name, Limit: 30, Desc: true}
		if src.BookSourceType == legado.SourceTypeAudio {
			lq.WorkType = string(model.WorkTypeAudiobook)
		} else {
			lq.ExcludeWorkType = string(model.WorkTypeAudiobook)
		}
		bp, lerr := s.Lib.List(rctx, userID, lq)
		if lerr == nil {
			for _, b := range bp.Items {
				author := strings.Join(b.Authors, ", ")
				candType := 0
				if b.WorkType == model.WorkTypeAudiobook || b.Format == model.BookFormatLEGADOAUDIO {
					candType = legado.SourceTypeAudio
				}
				if searchrank.WorkKeyForMedia(b.Title, author, candType) != targetKey {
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
const (
	bookInfoBackfillTimeout = 20 * time.Second
	discoverHitCacheTTL     = 10 * time.Minute
	discoverHitCacheCap     = 4096
)

type cachedDiscoverHit struct {
	book      legado.SearchBook
	expiresAt time.Time
}

type discoverHitCache struct {
	mu  sync.Mutex
	lru *lru.Cache[string, cachedDiscoverHit]
}

func newDiscoverHitCache() *discoverHitCache {
	c, _ := lru.New[string, cachedDiscoverHit](discoverHitCacheCap)
	return &discoverHitCache{lru: c}
}

func (c *discoverHitCache) key(sourceID, bookURL string) string {
	k := bookURLKey(bookURL, 0)
	if sourceID == "" || k == "" {
		return ""
	}
	return sourceID + "\x00" + k
}

func (c *discoverHitCache) recordHits(sourceID string, hits []legado.SearchBook) {
	if c == nil || c.lru == nil || sourceID == "" || len(hits) == 0 {
		return
	}
	exp := time.Now().Add(discoverHitCacheTTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, h := range hits {
		k := c.key(sourceID, h.BookURL)
		if k == "" {
			continue
		}
		c.lru.Add(k, cachedDiscoverHit{book: h, expiresAt: exp})
	}
}

func (c *discoverHitCache) lookup(sourceID, bookURL string) (legado.SearchBook, bool) {
	if c == nil || c.lru == nil {
		return legado.SearchBook{}, false
	}
	k := c.key(sourceID, bookURL)
	if k == "" {
		return legado.SearchBook{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.lru.Get(k)
	if !ok {
		return legado.SearchBook{}, false
	}
	if time.Now().After(ent.expiresAt) {
		c.lru.Remove(k)
		return legado.SearchBook{}, false
	}
	return ent.book, true
}

func (s *Server) recordDiscoverHits(sourceID string, hits []legado.SearchBook) {
	if s != nil && s.hitCache != nil {
		s.hitCache.recordHits(sourceID, hits)
	}
}

func bookInfoNeedsBackfill(info *legado.BookInfo) bool {
	if info == nil {
		return false
	}
	return strings.TrimSpace(info.Name) == "" ||
		strings.TrimSpace(info.Author) == "" ||
		strings.TrimSpace(info.Intro) == "" ||
		strings.TrimSpace(info.CoverURL) == "" ||
		strings.TrimSpace(info.Kind) == ""
}

func mergeSearchBookIntoInfo(info *legado.BookInfo, b legado.SearchBook) {
	if strings.TrimSpace(info.Name) == "" {
		info.Name = strings.TrimSpace(b.Name)
	}
	if strings.TrimSpace(info.Author) == "" {
		info.Author = strings.TrimSpace(b.Author)
	}
	if strings.TrimSpace(info.Kind) == "" {
		info.Kind = strings.TrimSpace(b.Kind)
	}
	if strings.TrimSpace(info.Intro) == "" {
		info.Intro = strings.TrimSpace(b.Intro)
	}
	if strings.TrimSpace(info.CoverURL) == "" {
		info.CoverURL = strings.TrimSpace(b.CoverURL)
	}
	if strings.TrimSpace(info.WordCount) == "" {
		info.WordCount = strings.TrimSpace(b.WordCount)
	}
	if strings.TrimSpace(info.LastChapter) == "" {
		info.LastChapter = strings.TrimSpace(b.LastChapter)
	}
}

// backfillBookInfo recovers detail metadata when an upstream JSON detail endpoint returns a
// partial payload (missing name/author/intro/coverUrl/kind), checking the 10-minute search-hit cache
// first and otherwise re-querying search with exact bookURLKey matching.
func (s *Server) backfillBookInfo(ctx context.Context, src *legado.BookSource, bookURL string, info *legado.BookInfo) {
	if s == nil || src == nil || !bookInfoNeedsBackfill(info) {
		return
	}
	if s.hitCache != nil {
		if hit, ok := s.hitCache.lookup(src.SourceID, bookURL); ok {
			mergeSearchBookIntoInfo(info, hit)
			if !bookInfoNeedsBackfill(info) {
				return
			}
		}
	}
	if s.Worker == nil {
		return
	}
	query := strings.TrimSpace(info.Name)
	if query == "" {
		query = bookTitleHint(bookURL)
	}
	if query == "" {
		return
	}
	bctx, cancel := context.WithTimeout(ctx, bookInfoBackfillTimeout)
	defer cancel()
	books, err := s.Worker.Search(bctx, src, query, 1)
	if err != nil {
		return
	}
	s.recordDiscoverHits(src.SourceID, books)
	want := bookURLKey(bookURL, 0)
	if want == "" {
		return
	}
	for _, b := range books {
		if bookURLKey(b.BookURL, 0) != want {
			continue
		}
		mergeSearchBookIntoInfo(info, b)
		return
	}
}

var trackingQueryParams = map[string]bool{
	"utm_source":   true,
	"utm_medium":   true,
	"utm_campaign": true,
	"utm_term":     true,
	"utm_content":  true,
	"fbclid":       true,
	"gclid":        true,
	"spm":          true,
	"from":         true,
	"ref":          true,
	"t":            true,
	"_":            true,
	"timestamp":    true,
}

// bookURLKey canonicalizes a book URL for equality while keeping book-distinguishing query
// parameters (such as id/book/tid/bid/aid) and stripping tracking parameters.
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
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			low := strings.ToLower(k)
			if trackingQueryParams[low] || strings.HasPrefix(low, "utm_") {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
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
	fctx, cancel := context.WithTimeout(ctx, discoverSingleCallTimeout)
	defer cancel()
	raw, err := s.Worker.FetchRuleSub(fctx, legado.RuleSub{
		Name:         "import-preview",
		URL:          rawURL,
		IsTrusted:    false,
		MaxBodyBytes: resolveImportPreviewMaxBytes,
	})
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	if len(raw) > resolveImportPreviewMaxBytes {
		return nil, apperr.TooLarge("preview payload exceeds 16 MiB limit")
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

const (
	maxCheckSourceIDs        = 5000
	defaultCheckConcurrency  = 16
	defaultCheckHostConcur   = 3
	checkDomainTimeout       = 3 * time.Second
	checkSearchTimeout       = 15 * time.Second
	checkExploreKindsTimeout = 10 * time.Second
	checkExploreTimeout      = 15 * time.Second
	checkInfoTimeout         = 10 * time.Second
	checkTocTimeout          = 15 * time.Second
	checkContentTimeout      = 10 * time.Second
)

type sourceCheckOptions struct {
	Keyword           string
	Timeout           time.Duration
	CheckDomain       bool
	CheckSearch       bool
	CheckDiscovery    bool
	CheckInfo         bool
	CheckCategory     bool
	CheckContent      bool
	Mode              string
	Concurrency       int
	HostFailThreshold int
	TotalBudget       time.Duration
}

func legadoCheckTotalBudget() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("BOOKROOM_LEGADO_CHECK_TOTAL_BUDGET")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return min(max(d, time.Minute), 60*time.Minute)
		}
	}
	return 30 * time.Minute
}

// checkWorkerCount bounds source-check workers by RPC chains, not sources:
// when search and discovery chains run in parallel one source occupies two
// worker slots, so the worker count is halved to keep the reserve intact
// for interactive search/import (F-08).
func checkWorkerCount(workerMax, requested, chains, total int) int {
	if chains < 1 {
		chains = 1
	}
	reserve := max(4, workerMax/4)
	limit := (workerMax - reserve) / chains
	workers := requested
	if workers > limit {
		workers = limit
	}
	if workers < 1 {
		workers = 1
	}
	if workers > total {
		workers = total
	}
	return workers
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
		Mode:           "deep",
		// Server-side total budget by default (F-08): omitting
		// totalBudgetSeconds must not let 5000 sources occupy the worker
		// pool for hours. BOOKROOM_LEGADO_CHECK_TOTAL_BUDGET (group 3 lands
		// it in config) overrides, clamped to [1m, 60m].
		TotalBudget: legadoCheckTotalBudget(),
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
	if b.Mode != nil {
		switch strings.ToLower(strings.TrimSpace(string(*b.Mode))) {
		case "quick":
			opt.Mode = "quick"
		case "search_only":
			opt.Mode = "search_only"
		case "deep":
			opt.Mode = "deep"
		}
	}
	if b.Concurrency != nil && *b.Concurrency > 0 {
		opt.Concurrency = min(max(*b.Concurrency, 1), 32)
	}
	if b.HostFailThreshold != nil {
		opt.HostFailThreshold = min(max(*b.HostFailThreshold, 0), 50)
	} else if opt.Mode == "quick" {
		opt.HostFailThreshold = 3
	}
	if b.TotalBudgetSeconds != nil && *b.TotalBudgetSeconds > 0 {
		sec := min(max(*b.TotalBudgetSeconds, 1), 3600)
		opt.TotalBudget = time.Duration(sec) * time.Second
	}
	switch opt.Mode {
	case "search_only":
		opt.CheckSearch = true
		opt.CheckDiscovery = false
		opt.CheckInfo = false
		opt.CheckCategory = false
		opt.CheckContent = false
	case "quick":
		opt.CheckSearch = true
		opt.CheckInfo = true
		opt.CheckCategory = true
		opt.CheckDiscovery = false
		opt.CheckContent = false
	}
	return opt
}

func (s *Server) checkConcurrencyDefault() int {
	n := 0
	if s.Cfg != nil {
		n = s.Cfg.LegadoCheckConcurrency
	}
	if n <= 0 {
		n = defaultCheckConcurrency
	}
	return min(max(n, 1), 32)
}

func (s *Server) checkHostConcurrencyDefault() int {
	n := 0
	if s.Cfg != nil {
		n = s.Cfg.LegadoCheckHostConcurrency
	}
	if n <= 0 {
		n = defaultCheckHostConcur
	}
	return min(max(n, 1), 16)
}

func (s *Server) CheckLegadoSourcesSSE(ctx context.Context, r api.CheckLegadoSourcesSSERequestObject) (api.CheckLegadoSourcesSSEResponseObject, error) {
	if r.Body == nil || len(r.Body.Ids) == 0 {
		return nil, apperr.BadRequest("ids must not be empty")
	}
	if len(r.Body.Ids) > maxCheckSourceIDs {
		return nil, apperr.BadRequest("ids must not exceed 5000 entries")
	}
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	rctx := rc(ctx)
	opt := parseSourceCheckOptions(r.Body)
	if r.Body.TotalBudgetSeconds == nil || *r.Body.TotalBudgetSeconds <= 0 {
		opt.TotalBudget = s.legadoCheckBudget()
	}
	sources, err := s.Legado.ListSourcesByIDs(rctx, r.Body.Ids)
	if err != nil {
		return nil, err
	}
	// Duplicate ids would check (and persist) the same source twice, with
	// the later delta overwriting the earlier one (F-08).
	{
		seen := make(map[string]bool, len(sources))
		deduped := sources[:0]
		for _, src := range sources {
			if seen[src.SourceID] {
				continue
			}
			seen[src.SourceID] = true
			deduped = append(deduped, src)
		}
		sources = deduped
	}
	release, err := s.acquireLongTask(rctx, currentUser(ctx).ID, longTaskWeightCheck)
	if err != nil {
		return nil, err
	}

	return discoverWriter(func(w http.ResponseWriter) error {
		defer release()
		streamCtx, cancelStream := context.WithCancel(rctx)
		defer cancelStream()
		stream := newSSEStream(w)
		defer func() {
			if rctx.Err() != nil {
				stream.abort()
			} else {
				stream.close()
			}
		}()
		stopKeepalive := stream.startKeepalive(streamCtx, sseKeepAliveInterval, cancelStream)
		defer stopKeepalive()
		logWriteErr := func(where string, werr error) {
			if werr != nil && s.Log != nil {
				s.Log.Warn("legado check SSE write failed", "where", where, "err", werr)
			}
		}

		total := len(sources)
		if err := stream.eventCtx(streamCtx, "progress", map[string]any{"done": 0, "total": total}); err != nil {
			logWriteErr("progress", err)
			cancelStream()
			return nil
		}

		parent := legadoworker.WithSkipStateChange(streamCtx)
		if opt.TotalBudget <= 0 {
			opt.TotalBudget = s.legadoCheckBudget()
		}
		checkBase, cancelBudget := context.WithTimeout(parent, opt.TotalBudget)
		defer cancelBudget()

		workerMax := s.Worker.MaxConcurrency()
		requested := opt.Concurrency
		if requested <= 0 {
			requested = s.checkConcurrencyDefault()
		}
		chains := 0
		if opt.CheckSearch {
			chains++
		}
		if opt.CheckDiscovery {
			chains++
		}
		workers := checkWorkerCount(workerMax, requested, chains, total)

		hostSem := newHostSemaphore(s.checkHostConcurrencyDefault())
		breaker := newHostBreaker(opt.HostFailThreshold)
		var probeGroup singleflight.Group
		probeDomain := func(src *legado.BookSource, origin string, pctx context.Context) (legadoworker.ProbeDomainResult, error) {
			key := origin + "\x00" + strconv.FormatBool(src.IsTrusted)
			ch := probeGroup.DoChan(key, func() (any, error) {
				// Detached leader ctx (F-41): one source's timeout must not
				// poison other sources sharing this domain probe.
				sfCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), checkDomainTimeout)
				defer cancel()
				res, perr := s.Worker.ProbeDomain(sfCtx, origin, src.IsTrusted)
				return res, perr
			})
			select {
			case res := <-ch:
				if res.Err != nil {
					return legadoworker.ProbeDomainResult{}, res.Err
				}
				r, _ := res.Val.(legadoworker.ProbeDomainResult)
				return r, nil
			case <-pctx.Done():
				return legadoworker.ProbeDomainResult{}, pctx.Err()
			}
		}

		var doneCount, passedCount, failedCount atomic.Int32
		// Incremental persistence (F-08): results are flushed in batches as
		// they complete instead of being held in memory until the end, so a
		// budget expiry or disconnect keeps the work already done and a
		// concurrent check cannot be overwritten by a stale full-run delta.
		var failedPersist atomic.Int32
		persistCh := make(chan singleCheckResult, 128)
		persistDone := make(chan struct{})
		go func() {
			defer close(persistDone)
			defer func() {
				if rec := recover(); rec != nil && s.Log != nil {
					s.Log.Error("source check persist goroutine panic", "panic", rec)
				}
			}()
			batch := make([]singleCheckResult, 0, 50)
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			flush := func() {
				if len(batch) > 0 {
					failedPersist.Add(int32(s.flushSourceCheckResults(batch)))
					batch = batch[:0]
				}
			}
			for {
				select {
				case res, ok := <-persistCh:
					if !ok {
						flush()
						return
					}
					batch = append(batch, res)
					if len(batch) >= 50 {
						flush()
					}
				case <-ticker.C:
					flush()
				}
			}
		}()

		jobs := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil && s.Log != nil {
						s.Log.Error("source check worker panic", "panic", rec)
					}
				}()
				for idx := range jobs {
					if checkBase.Err() != nil {
						continue
					}
					src := &sources[idx]
					host := sourceHostKey(src)
					release, aerr := hostSem.acquire(checkBase, host)
					if aerr != nil {
						continue
					}
					var res singleCheckResult
					func() {
						defer release()
						if breaker.isTripped(host) {
							start := time.Now()
							group := legado.AddGroupTokens(legado.RemoveInvalidGroupTokens(src.BookSourceGroup), "网站失效")
							res = buildCheckResult(src, group, start)
							breaker.record(host, res)
							return
						}
						res = s.checkSingleLegadoSource(checkBase, src, opt, probeDomain)
						breaker.record(host, res)
					}()
					if checkBase.Err() != nil {
						continue
					}
					if rctx.Err() != nil || stream.failed() {
						continue
					}
					select {
					case persistCh <- res:
					case <-checkBase.Done():
						continue
					}
					if res.Ok {
						passedCount.Add(1)
					} else {
						failedCount.Add(1)
					}
					doneNum := int(doneCount.Add(1))
					if err := stream.eventCtx(streamCtx, "result", res); err != nil {
						logWriteErr("result", err)
						cancelStream()
						return
					}
					if err := stream.eventCtx(streamCtx, "progress", map[string]any{
						"done":       doneNum,
						"total":      total,
						"sourceId":   src.SourceID,
						"sourceName": src.BookSourceName,
					}); err != nil {
						logWriteErr("progress", err)
						cancelStream()
						return
					}
				}
			}()
		}
	feed:
		for i := range sources {
			select {
			case jobs <- i:
			case <-checkBase.Done():
				break feed
			}
		}
		close(jobs)
		wg.Wait()
		close(persistCh)
		<-persistDone

		remaining := total - int(doneCount.Load())
		if remaining < 0 {
			remaining = 0
		}

		if rctx.Err() == nil && !stream.failed() {
			truncated := remaining > 0 || errors.Is(checkBase.Err(), context.DeadlineExceeded)
			donePayload := map[string]any{
				"total":  total,
				"passed": int(passedCount.Load()),
				"failed": int(failedCount.Load()),
			}
			if truncated {
				donePayload["truncated"] = true
				donePayload["remaining"] = remaining
			}
			if fp := int(failedPersist.Load()); fp > 0 {
				donePayload["failedPersist"] = fp
			}
			if err := stream.eventCtx(streamCtx, "done", donePayload); err != nil {
				logWriteErr("done", err)
				cancelStream()
			}
		}
		return nil
	}), nil
}

// flushSourceCheckResults persists completed check results in original source order with
// bounded per-write contexts. Centralizing this here keeps the eventual Repo.UpdateSourceCheckResults
// batch helper a drop-in replacement.
func (s *Server) flushSourceCheckResults(results []singleCheckResult) int {
	if len(results) == 0 {
		return 0
	}
	updates := make([]legado.SourceCheckUpdate, 0, len(results))
	for _, res := range results {
		updates = append(updates, legado.SourceCheckUpdate{
			SourceID:    res.SourceID,
			Group:       res.Group,
			RespondTime: res.RespondTime,
		})
	}
	pctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Legado.UpdateSourceCheckResults(pctx, updates); err == nil {
		return 0
	} else if s.Log != nil {
		s.Log.Warn("batch persist legado source check results failed, falling back per-source", "count", len(updates), "err", err)
	}
	failed := 0
	for _, res := range results {
		rctx, rcancel := context.WithTimeout(pctx, 5*time.Second)
		err := s.Legado.UpdateSourceCheckResult(rctx, res.SourceID, res.Group, res.RespondTime)
		rcancel()
		if err != nil {
			failed++
			if s.Log != nil {
				s.Log.Warn("persist legado source check result failed", "sourceId", res.SourceID, "err", err)
			}
		}
	}
	return failed
}

type singleCheckResult struct {
	SourceID      string   `json:"sourceId"`
	SourceName    string   `json:"sourceName"`
	Ok            bool     `json:"ok"`
	InvalidGroups []string `json:"invalidGroups"`
	Group         string   `json:"group"`
	RespondTime   int64    `json:"respondTime"`
}

func buildCheckResult(src *legado.BookSource, group string, start time.Time) singleCheckResult {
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

type domainProbeFunc func(src *legado.BookSource, origin string, ctx context.Context) (legadoworker.ProbeDomainResult, error)

func sourceHostKey(src *legado.BookSource) string {
	if src == nil {
		return ""
	}
	raw := strings.SplitN(strings.TrimSpace(src.BookSourceURL), "#", 2)[0]
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

type hostSemaphore struct {
	mu    sync.Mutex
	limit int
	sems  map[string]chan struct{}
}

func newHostSemaphore(limit int) *hostSemaphore {
	if limit <= 0 {
		limit = 1
	}
	return &hostSemaphore{limit: limit, sems: make(map[string]chan struct{})}
}

func (h *hostSemaphore) acquire(ctx context.Context, host string) (func(), error) {
	h.mu.Lock()
	sem := h.sems[host]
	if sem == nil {
		sem = make(chan struct{}, h.limit)
		h.sems[host] = sem
	}
	h.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const defaultHostBreakerCooldown = 30 * time.Second

type hostBreaker struct {
	mu          sync.Mutex
	threshold   int
	cooldown    time.Duration
	now         func() time.Time
	consecutive map[string]int
	trippedAt   map[string]time.Time
	probing     map[string]bool
}

func newHostBreaker(threshold int) *hostBreaker {
	return &hostBreaker{
		threshold:   threshold,
		cooldown:    defaultHostBreakerCooldown,
		now:         time.Now,
		consecutive: make(map[string]int),
		trippedAt:   make(map[string]time.Time),
		probing:     make(map[string]bool),
	}
}

func normalizeBreakerHost(host string) string {
	return strings.TrimSpace(strings.ToLower(host))
}

func (b *hostBreaker) isTripped(host string) bool {
	if b == nil || b.threshold <= 0 {
		return false
	}
	host = normalizeBreakerHost(host)
	if host == "" {
		// Never fold empty/invalid URL hosts into a shared "" bucket (S7-09).
		return false
	}
	nowFn := b.now
	if nowFn == nil {
		nowFn = time.Now
	}
	cooldown := b.cooldown
	if cooldown <= 0 {
		cooldown = defaultHostBreakerCooldown
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.consecutive[host] < b.threshold {
		return false
	}
	// Half-open cooldown recovery: after cooldown expires, admit one probe request.
	if tripped, ok := b.trippedAt[host]; ok && nowFn().Sub(tripped) >= cooldown {
		if !b.probing[host] {
			b.probing[host] = true
			return false
		}
	}
	return true
}

func (b *hostBreaker) record(host string, res singleCheckResult) {
	if b == nil || b.threshold <= 0 {
		return
	}
	host = normalizeBreakerHost(host)
	if host == "" {
		return
	}
	networkFailure := false
	for _, tok := range res.InvalidGroups {
		switch tok {
		case "网站失效", "域名失效", "校验超时":
			networkFailure = true
		}
	}
	nowFn := b.now
	if nowFn == nil {
		nowFn = time.Now
	}
	b.mu.Lock()
	delete(b.probing, host)
	if networkFailure {
		b.consecutive[host]++
		if b.consecutive[host] >= b.threshold {
			b.trippedAt[host] = nowFn()
		}
	} else {
		b.consecutive[host] = 0
		delete(b.trippedAt, host)
	}
	b.mu.Unlock()
}

type checkInvalidCollector struct {
	mu     sync.Mutex
	seen   map[string]struct{}
	tokens []string
}

func newCheckInvalidCollector() *checkInvalidCollector {
	return &checkInvalidCollector{seen: make(map[string]struct{})}
}

func (c *checkInvalidCollector) add(tok string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[tok]; ok {
		return
	}
	c.seen[tok] = struct{}{}
	c.tokens = append(c.tokens, tok)
}

func (c *checkInvalidCollector) classify(err error) {
	classifyCheckError(err, c.add)
}

func (c *checkInvalidCollector) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.tokens...)
}

func classifyCheckError(err error, addInvalid func(string)) {
	if err == nil {
		return
	}
	var prob *legado.UpstreamProblem
	if errors.As(err, &prob) {
		if prob.Code == "timeout" || prob.Status == http.StatusRequestTimeout || prob.Status == http.StatusGatewayTimeout {
			addInvalid("校验超时")
			return
		}
		if prob.Code == "unsupported_browser_capability" || prob.Code == "js_error" {
			addInvalid("js失效")
			return
		}
		addInvalid("网站失效")
		return
	}
	if errors.Is(err, legado.ErrUnsupportedBrowser) {
		addInvalid("js失效")
		return
	}
	if netutil.IsBlocked(err) {
		addInvalid("网站失效")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		addInvalid("校验超时")
		return
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		addInvalid("校验超时")
	case strings.Contains(lower, "script") || strings.Contains(lower, "goja") || strings.Contains(lower, "js:") || strings.Contains(lower, "js "):
		addInvalid("js失效")
	default:
		addInvalid("网站失效")
	}
}

func cloneSourceForCheck(src *legado.BookSource) *legado.BookSource {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Cookies != nil {
		cp.Cookies = maps.Clone(src.Cookies)
	}
	if src.Variables != nil {
		cp.Variables = maps.Clone(src.Variables)
	}
	return &cp
}

func (s *Server) checkSingleLegadoSource(parentCtx context.Context, src *legado.BookSource, opt sourceCheckOptions, probe domainProbeFunc) singleCheckResult {
	start := time.Now()
	domainInv := newCheckInvalidCollector()
	searchInv := newCheckInvalidCollector()
	discoveryInv := newCheckInvalidCollector()

	checkCtx, cancel := context.WithTimeout(parentCtx, opt.Timeout)
	defer cancel()

	// Phase 1: domain reachability via the lightweight probe_domain RPC.
	domainFailed := false
	if opt.CheckDomain {
		rawURL := strings.SplitN(strings.TrimSpace(src.BookSourceURL), "#", 2)[0]
		u, uerr := url.Parse(rawURL)
		if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			domainInv.add("域名失效")
			domainFailed = true
		} else {
			origin := u.Scheme + "://" + u.Host
			dctx, dcancel := context.WithTimeout(checkCtx, checkDomainTimeout)
			var (
				pres legadoworker.ProbeDomainResult
				derr error
			)
			if probe != nil {
				pres, derr = probe(src, origin, dctx)
			} else {
				pres, derr = s.Worker.ProbeDomain(dctx, origin, src.IsTrusted)
			}
			dcancel()
			if derr != nil || !pres.Reachable {
				domainInv.add("域名失效")
				domainFailed = true
			}
		}
	}

	// Phase 2 & 3: search chain and discovery chain run in parallel when both are enabled.
	if !domainFailed && checkCtx.Err() == nil {
		searchCopy := cloneSourceForCheck(src)
		discoveryCopy := cloneSourceForCheck(src)

		runSearch := func(inv *checkInvalidCollector) {
			if !opt.CheckSearch {
				return
			}
			if strings.TrimSpace(searchCopy.SearchURL) == "" && strings.TrimSpace(searchCopy.MainJS) == "" {
				inv.add("搜索链接规则为空")
				return
			}
			kw := opt.Keyword
			if searchCopy.RuleSearch != nil && strings.TrimSpace(searchCopy.RuleSearch.CheckKeyWord) != "" {
				kw = strings.TrimSpace(strings.SplitN(searchCopy.RuleSearch.CheckKeyWord, "::", 2)[0])
			}
			sctx, scancel := context.WithTimeout(checkCtx, checkSearchTimeout)
			hits, err := s.Worker.Search(sctx, searchCopy, kw, 1)
			scancel()
			if err != nil {
				inv.classify(err)
				return
			}
			if len(hits) == 0 {
				inv.add("搜索失效")
				return
			}
			s.checkSourceBook(checkCtx, searchCopy, hits[0].BookURL, true, opt, inv)
		}

		runDiscovery := func(inv *checkInvalidCollector) {
			if !opt.CheckDiscovery || strings.TrimSpace(discoveryCopy.ExploreURL) == "" {
				return
			}
			var kinds []legado.ExploreKind
			if staticKinds, ok := legado.ParseStaticExploreKinds(discoveryCopy.ExploreURL); ok {
				kinds = staticKinds
			} else {
				kctx, kcancel := context.WithTimeout(checkCtx, checkExploreKindsTimeout)
				var kerr error
				kinds, kerr = s.evalOrGetDynamicExploreKinds(kctx, discoveryCopy, false)
				kcancel()
				if kerr != nil {
					inv.classify(kerr)
					return
				}
			}
			firstURL := ""
			for _, k := range kinds {
				if strings.TrimSpace(k.URL) != "" {
					firstURL = strings.TrimSpace(k.URL)
					break
				}
			}
			if firstURL == "" {
				inv.add("发现规则为空")
				return
			}
			ectx, ecancel := context.WithTimeout(checkCtx, checkExploreTimeout)
			hits, err := s.Worker.Explore(ectx, discoveryCopy, firstURL, 1)
			ecancel()
			if err != nil {
				inv.classify(err)
				return
			}
			if len(hits) == 0 {
				inv.add("发现失效")
				return
			}
			s.checkSourceBook(checkCtx, discoveryCopy, hits[0].BookURL, false, opt, inv)
		}

		if opt.CheckSearch && opt.CheckDiscovery && strings.TrimSpace(discoveryCopy.ExploreURL) != "" {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil {
						slog.ErrorContext(checkCtx, "legado source check search panic", "source_id", src.SourceID, "panic", rec)
						searchInv.add("搜索检查异常")
					}
				}()
				runSearch(searchInv)
			}()
			go func() {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil {
						slog.ErrorContext(checkCtx, "legado source check discovery panic", "source_id", src.SourceID, "panic", rec)
						discoveryInv.add("发现检查异常")
					}
				}()
				runDiscovery(discoveryInv)
			}()
			wg.Wait()
		} else {
			runSearch(searchInv)
			runDiscovery(discoveryInv)
		}
	}

	if errors.Is(checkCtx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil {
		switch {
		case opt.CheckSearch:
			searchInv.add("校验超时")
		case opt.CheckDiscovery:
			discoveryInv.add("校验超时")
		default:
			domainInv.add("校验超时")
		}
	}

	group := legado.RemoveInvalidGroupTokens(src.BookSourceGroup)
	invalids := make([]string, 0)
	seen := make(map[string]struct{})
	for _, inv := range []*checkInvalidCollector{domainInv, searchInv, discoveryInv} {
		for _, tok := range inv.list() {
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			invalids = append(invalids, tok)
			group = legado.AddGroupTokens(group, tok)
		}
	}
	elapsed := time.Since(start).Milliseconds()
	if elapsed <= 0 {
		elapsed = 1
	}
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
	inv *checkInvalidCollector,
) {
	bookType := "搜索"
	if !isSearch {
		bookType = "发现"
	}
	if strings.TrimSpace(bookURL) == "" {
		inv.add(bookType + "失效")
		return
	}
	if !opt.CheckInfo && !opt.CheckCategory && !opt.CheckContent {
		return
	}
	var info legado.BookInfo
	if opt.CheckInfo {
		ictx, icancel := context.WithTimeout(ctx, checkInfoTimeout)
		fetched, err := s.Worker.BookInfo(ictx, src, bookURL)
		icancel()
		if err != nil {
			inv.classify(err)
			return
		}
		info = fetched
	}
	if !opt.CheckCategory && !opt.CheckContent {
		return
	}
	if src.BookSourceType == legado.SourceTypeFile {
		return
	}
	tocURL := strings.TrimSpace(info.TocURL)
	if tocURL == "" {
		tocURL = bookURL
	}
	tctx, tcancel := context.WithTimeout(ctx, checkTocTimeout)
	chs, err := s.Worker.Toc(tctx, src, tocURL, &info)
	tcancel()
	if err != nil {
		inv.classify(err)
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
		inv.add(bookType + "目录失效")
		return
	}
	if !opt.CheckContent {
		return
	}
	nextURL := filtered[0].URL
	if len(filtered) > 1 {
		nextURL = filtered[1].URL
	}
	if src.BookSourceType == legado.SourceTypeAudio {
		cctx, ccancel := context.WithTimeout(ctx, checkContentTimeout)
		audioRes, err := s.Worker.AudioChapter(cctx, src, filtered[0].URL, nextURL, &info)
		ccancel()
		if err != nil {
			inv.classify(err)
			return
		}
		if strings.TrimSpace(audioRes.AudioURL) == "" {
			inv.add(bookType + "音频失效")
		}
		return
	}
	cctx, ccancel := context.WithTimeout(ctx, checkContentTimeout)
	content, err := s.Worker.Chapter(cctx, src, filtered[0].URL, nextURL, &info)
	ccancel()
	if err != nil {
		var prob *legado.UpstreamProblem
		if errors.Is(err, legado.ErrEmptyChapterContent) || (errors.As(err, &prob) && prob.Code == legado.ErrEmptyChapterContent.Error()) {
			inv.add(bookType + "正文失效")
			return
		}
		inv.classify(err)
		return
	}
	if strings.TrimSpace(content) == "" {
		inv.add(bookType + "正文失效")
	}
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
