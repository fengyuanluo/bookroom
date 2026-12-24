package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	lru "github.com/hashicorp/golang-lru/v2"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/netutil"
	"bookroom/internal/packager"
	"bookroom/internal/searchrank"
	"bookroom/internal/serial"
)

// discoverWriter adapts a custom http.ResponseWriter callback to every Discover/Legado/Serial
// StrictServerInterface response interface while remaining 100% OpenAPI-routed and spec-authenticated.
type discoverWriter func(http.ResponseWriter) error

func jsonDiscoverResp(status int, payload any, extraHeaders ...[2]string) discoverWriter {
	return func(w http.ResponseWriter) error {
		for _, kv := range extraHeaders {
			w.Header().Set(kv[0], kv[1])
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return nil
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		return json.NewEncoder(w).Encode(payload)
	}
}

func (f discoverWriter) VisitGetDiscoverCatalogResponse(w http.ResponseWriter) error     { return f(w) }
func (f discoverWriter) VisitGetDiscoverSourceKindsResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitListDiscoverBooksResponse(w http.ResponseWriter) error      { return f(w) }
func (f discoverWriter) VisitDiscoverSearchSSEResponse(w http.ResponseWriter) error      { return f(w) }
func (f discoverWriter) VisitGetDiscoverCoverResponse(w http.ResponseWriter) error       { return f(w) }
func (f discoverWriter) VisitImportDiscoverBookResponse(w http.ResponseWriter) error     { return f(w) }
func (f discoverWriter) VisitCheckSerialWorkUpdateResponse(w http.ResponseWriter) error  { return f(w) }
func (f discoverWriter) VisitRescrapeSerialWorkResponse(w http.ResponseWriter) error     { return f(w) }
func (f discoverWriter) VisitListLegadoSourcesResponse(w http.ResponseWriter) error      { return f(w) }
func (f discoverWriter) VisitListLegadoSourcesSummaryResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitListLegadoSourceIDsResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitGetLegadoSourceResponse(w http.ResponseWriter) error        { return f(w) }
func (f discoverWriter) VisitExportLegadoSourcesResponse(w http.ResponseWriter) error    { return f(w) }
func (f discoverWriter) VisitImportLegadoSourcesResponse(w http.ResponseWriter) error    { return f(w) }
func (f discoverWriter) VisitPatchLegadoSourceResponse(w http.ResponseWriter) error      { return f(w) }
func (f discoverWriter) VisitDeleteLegadoSourceResponse(w http.ResponseWriter) error     { return f(w) }
func (f discoverWriter) VisitTestLegadoSourceResponse(w http.ResponseWriter) error       { return f(w) }
func (f discoverWriter) VisitGetLegadoLoginUIResponse(w http.ResponseWriter) error       { return f(w) }
func (f discoverWriter) VisitRunLegadoLoginActionResponse(w http.ResponseWriter) error   { return f(w) }
func (f discoverWriter) VisitListLegadoRuleSubsResponse(w http.ResponseWriter) error     { return f(w) }
func (f discoverWriter) VisitUpsertLegadoRuleSubResponse(w http.ResponseWriter) error    { return f(w) }
func (f discoverWriter) VisitRefreshLegadoRuleSubResponse(w http.ResponseWriter) error   { return f(w) }
func (f discoverWriter) VisitDeleteLegadoRuleSubResponse(w http.ResponseWriter) error    { return f(w) }
func (f discoverWriter) VisitListLegadoReplaceRulesResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitExportLegadoReplaceRulesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitImportLegadoReplaceRulesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitPatchLegadoReplaceRuleResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitDeleteLegadoReplaceRuleResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitGetDiscoverBookInfoResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitExportSelectedLegadoSourcesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitListLegadoSourceGroupsResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitRenameLegadoSourceGroupResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitRemoveLegadoSourceGroupResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitBatchLegadoSourcesResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitPreviewLegadoSourceImportResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitCommitLegadoSourceImportResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitCheckLegadoSourcesSSEResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitExportSelectedLegadoReplaceRulesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitListLegadoReplaceRuleGroupsResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitRenameLegadoReplaceRuleGroupResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitRemoveLegadoReplaceRuleGroupResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitBatchLegadoReplaceRulesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitPreviewLegadoReplaceRuleImportResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitCommitLegadoReplaceRuleImportResponse(w http.ResponseWriter) error {
	return f(w)
}

type discoverSourceDTO struct {
	ID             string               `json:"id"`
	Name           string               `json:"name"`
	Group          string               `json:"group"`
	SourceType     int                  `json:"sourceType"`
	Builtin        bool                 `json:"builtin,omitempty"`
	EnabledExplore bool                 `json:"enabledExplore"`
	NeedsKindsLoad bool                 `json:"needsKindsLoad,omitempty"`
	Kinds          []legado.ExploreKind `json:"kinds,omitempty"`
	ExploreScreen  string               `json:"exploreScreen,omitempty"`
	HasLoginUI     bool                 `json:"hasLoginUi,omitempty"`
}

const (
	exploreKindsCacheTTL                    = 30 * time.Minute
	exploreKindsNegativeCacheTTL            = 3 * time.Minute
	exploreKindsCacheMaxEntries             = 2048
	exploreKindsCatalogEagerLimit           = 6
	exploreKindsCatalogMaxWarmup            = 6
	exploreKindsCatalogStaticDeferThreshold = 24
	// 0 = no cap; a positive Deps.DiscoverSearchMaxSources is only an operator safety ceiling.
	defaultDiscoverSearchTimeout          = 10 * time.Minute
	defaultDiscoverSearchPerSourceTimeout = 30 * time.Second
	defaultDiscoverSearchConcurrency      = 16 // bounded below legadoworker's default 32-slot pool
	defaultDiscoverImportConcurrency      = 16
	maxDiscoverImportConcurrency          = 64
	discoverSingleCallTimeout             = 25 * time.Second
	resolveImportPreviewMaxBytes          = 16 << 20
	discoverImportTotalBudget             = 30 * time.Minute
	discoverRuleSubRefreshTimeout         = 2 * time.Minute
	// discoverChapterImportAttempts is the total per-chapter budget: initial try + 4 replays.
	// Fetcher-level chapter Retry is 0 so total attempts stay bounded at 5 instead of 3x3=9 (S7-01).
	discoverChapterImportAttempts = 5
	// discoverChapterRetryBase scales 400ms → 1200ms; each step adds up to 25% jitter.
	discoverChapterRetryBase = 400 * time.Millisecond
)

type cachedExploreKinds struct {
	ruleHash  string
	kinds     []legado.ExploreKind // treated immutable once cached
	errMsg    string
	errCode   string
	errStatus int
	expiresAt time.Time
}

type exploreKindsCache struct {
	mu  sync.Mutex
	lru *lru.Cache[string, cachedExploreKinds]
	// hashMemo avoids re-hashing multi-MB jsLib/header strings on every
	// catalog/search request (F-33); keyed by the exact rule strings.
	hashMemo map[[3]string]string
}

// ruleHash returns hashExploreRule memoized by the exact inputs.
func (c *exploreKindsCache) ruleHash(exploreURL, jsLib, header string) string {
	key := [3]string{exploreURL, jsLib, header}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hashMemo == nil {
		c.hashMemo = map[[3]string]string{}
	}
	if h, ok := c.hashMemo[key]; ok {
		return h
	}
	h := hashExploreRule(exploreURL, jsLib, header)
	if len(c.hashMemo) >= 4096 {
		clear(c.hashMemo)
	}
	c.hashMemo[key] = h
	return h
}

func (c *exploreKindsCache) ensureInit() {
	if c.lru == nil {
		c.lru, _ = lru.New[string, cachedExploreKinds](exploreKindsCacheMaxEntries)
	}
}

func hashExploreRule(exploreURL, jsLib, header string) string {
	h := sha256.New()
	for _, part := range []string{exploreURL, jsLib, header} {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func (c *exploreKindsCache) get(sourceID, exploreURL, jsLib, header string) (cachedExploreKinds, bool) {
	now := time.Now()
	wantHash := c.ruleHash(exploreURL, jsLib, header)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lru == nil {
		return cachedExploreKinds{}, false
	}
	ent, ok := c.lru.Get(sourceID)
	if !ok {
		return cachedExploreKinds{}, false
	}
	if ent.ruleHash != wantHash || !now.Before(ent.expiresAt) {
		c.lru.Remove(sourceID)
		return cachedExploreKinds{}, false
	}
	return ent, true
}

func (c *exploreKindsCache) setSuccess(sourceID, exploreURL, jsLib, header string, kinds []legado.ExploreKind) {
	now := time.Now()
	ruleHash := c.ruleHash(exploreURL, jsLib, header)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInit()
	c.lru.Add(sourceID, cachedExploreKinds{
		ruleHash:  ruleHash,
		kinds:     append([]legado.ExploreKind(nil), kinds...),
		expiresAt: now.Add(exploreKindsCacheTTL),
	})
}

func (c *exploreKindsCache) setFailure(sourceID, exploreURL, jsLib, header string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// A caller/leader timeout is not evidence the source is broken;
		// negative-caching it poisoned the source for 3 minutes (F-41).
		return
	}
	mapped := mapWorkerErr(err)
	status, code, msg := http.StatusBadGateway, "upstream_error", err.Error()
	var ae *apperr.Error
	if errors.As(mapped, &ae) {
		status = ae.Status
		code = ae.Code
		msg = ae.Detail
	}
	now := time.Now()
	ruleHash := c.ruleHash(exploreURL, jsLib, header)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInit()
	c.lru.Add(sourceID, cachedExploreKinds{
		ruleHash:  ruleHash,
		errStatus: status,
		errCode:   code,
		errMsg:    msg,
		expiresAt: now.Add(exploreKindsNegativeCacheTTL),
	})
}

func (c *exploreKindsCache) delete(sourceID string) {
	c.mu.Lock()
	if c.lru != nil {
		c.lru.Remove(sourceID)
	}
	c.mu.Unlock()
}

func (c *exploreKindsCache) clear() {
	c.mu.Lock()
	if c.lru != nil {
		c.lru.Purge()
	}
	c.mu.Unlock()
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefIntPtr[T ~int](p *T) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

func mapWorkerErr(err error) error {
	if err == nil {
		return nil
	}
	var prob *legado.UpstreamProblem
	if errors.As(err, &prob) {
		status := prob.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		code := strings.TrimSpace(prob.Code)
		if code == "" {
			code = upstreamErrorCode(status)
		}
		return apperr.New(status, code, cleanUpstreamDetail(prob.Detail, status))
	}
	if errors.Is(err, legado.ErrUnsupportedBrowser) {
		return apperr.New(http.StatusUnprocessableEntity, "unsupported_browser_capability", err.Error())
	}
	if netutil.IsBlocked(err) {
		return apperr.New(http.StatusForbidden, "ssrf_blocked", dedupeSSRFBlockedDetail(err.Error()))
	}
	return apperr.New(http.StatusBadGateway, "upstream_error", err.Error())
}

func dedupeSSRFBlockedDetail(detail string) string {
	cleaned := strings.TrimSpace(detail)
	for {
		trimmed := cleaned
		for _, prefix := range []string{
			netutil.ErrBlocked.Error() + ":",
			"ssrfnet: target address not allowed:",
			"fetch blocked:",
		} {
			if strings.HasPrefix(trimmed, prefix) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			}
		}
		if trimmed == cleaned {
			break
		}
		cleaned = trimmed
	}
	if cleaned == "" {
		return netutil.ErrBlocked.Error()
	}
	return netutil.ErrBlocked.Error() + ": " + cleaned
}

// upstreamErrorCode is the closed-set fallback for upstream problems that arrive without a code.
func upstreamErrorCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "auth_required"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound, http.StatusGone:
		return "not_found"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout"
	case http.StatusTooManyRequests:
		return "rate_limited"
	default:
		if status >= 500 {
			return "upstream_error"
		}
		return "bad_request"
	}
}

// cleanUpstreamDetail replaces raw transport text ("unexpected status: 517") with an operator- and
// user-safe sentence while preserving deliberate upstream problem details.
func cleanUpstreamDetail(detail string, status int) string {
	detail = strings.TrimSpace(detail)
	lower := strings.ToLower(detail)
	raw := detail == "" || strings.HasPrefix(lower, "unexpected status") || strings.Contains(lower, "net/http:")
	if !raw {
		return detail
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "the upstream book source requires a valid session"
	case http.StatusNotFound, http.StatusGone:
		return "the upstream book source has no such book"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "the upstream book source timed out"
	case http.StatusTooManyRequests:
		return "the upstream book source is rate limited"
	default:
		if status >= 500 {
			return "the upstream book source is unavailable"
		}
		return "the upstream book source rejected the request"
	}
}

func convertLibraryExploreKinds(libKinds []model.ExploreKind) []legado.ExploreKind {
	out := make([]legado.ExploreKind, 0, len(libKinds))
	for _, k := range libKinds {
		var st *legado.FlexChildStyle
		if k.Style != nil {
			wrap := k.Style.LayoutWrapBefore != nil && *k.Style.LayoutWrapBefore
			st = &legado.FlexChildStyle{
				LayoutFlexGrow:         k.Style.LayoutFlexGrow,
				LayoutFlexShrink:       k.Style.LayoutFlexShrink,
				LayoutFlexBasisPercent: k.Style.LayoutFlexBasisPercent,
				LayoutWrapBefore:       wrap,
			}
		}
		typ := string(k.Type)
		if typ == "" {
			typ = "url"
		}
		out = append(out, legado.ExploreKind{
			Title: k.Title,
			URL:   k.Id,
			Type:  typ,
			Style: st,
		})
	}
	return out
}

func (s *Server) evalOrGetDynamicExploreKinds(ctx context.Context, src *legado.BookSource, forceRefresh bool) ([]legado.ExploreKind, error) {
	if !forceRefresh {
		if ent, ok := s.kindsCache.get(src.SourceID, src.ExploreURL, src.JSLib, src.Header); ok {
			if ent.errMsg != "" {
				return nil, apperr.New(ent.errStatus, ent.errCode, ent.errMsg)
			}
			return ent.kinds, nil
		}
	}
	if s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	sfKey := fmt.Sprintf("%s:%s:%v", src.SourceID, s.kindsCache.ruleHash(src.ExploreURL, src.JSLib, src.Header), forceRefresh)
	ch := s.kindsGroup.DoChan(sfKey, func() (any, error) {
		// Detach from the leader's ctx: a 4s catalog warmup budget or a
		// leader disconnect must not fail followers sharing this call or
		// negative-cache the source (F-41). The call has its own budget.
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		kinds, kerr := s.Worker.ExploreKinds(kctx, src)
		if kerr != nil {
			s.kindsCache.setFailure(src.SourceID, src.ExploreURL, src.JSLib, src.Header, kerr)
			return nil, mapWorkerErr(kerr)
		}
		s.kindsCache.setSuccess(src.SourceID, src.ExploreURL, src.JSLib, src.Header, kinds)
		return kinds, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		kinds, _ := res.Val.([]legado.ExploreKind)
		return kinds, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// serialWorkSet resolves IsSerialWork for many works in chunked IN queries
// instead of one query per row (F-33).
func (s *Server) serialWorkSet(ctx context.Context, workIDs []string) map[string]bool {
	out := map[string]bool{}
	if s.Serial == nil || s.Store == nil || len(workIDs) == 0 {
		return out
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(workIDs))
	for _, id := range workIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.Store.R.QueryContext(ctx,
			`SELECT work_id FROM serial_sources WHERE work_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return out
		}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				out[id] = true
			}
		}
		_ = rows.Close()
	}
	return out
}

// enabledSourcesSnapshot caches the full enabled-source list keyed by the
// SQLite data_version, so repeated searches do not re-decode every source's
// rules/JS while any write (import, patch, check result, cookie state)
// invalidates the snapshot immediately (F-33). Callers get copies.
var sourceSnapshot struct {
	mu      sync.Mutex
	store   any
	version int64
	sources []legado.BookSource
}

func (s *Server) enabledSourcesSnapshot(ctx context.Context) ([]legado.BookSource, error) {
	var version int64
	var versionErr error
	if s.Store != nil {
		version, versionErr = s.Store.DataVersion(ctx)
	}
	if versionErr == nil && s.Store != nil {
		sourceSnapshot.mu.Lock()
		if sourceSnapshot.store == any(s.Store) && sourceSnapshot.version == version && sourceSnapshot.sources != nil {
			cached := cloneBookSources(sourceSnapshot.sources)
			sourceSnapshot.mu.Unlock()
			return cached, nil
		}
		sourceSnapshot.mu.Unlock()
	}
	all, err := s.Legado.ListSources(ctx, true)
	if err != nil {
		return nil, err
	}
	// Batch trust revalidation before caching (B2-02): stale is_trusted
	// must not ride the snapshot into search fan-out.
	s.revalidateSourcesTrust(ctx, all)
	if versionErr == nil && s.Store != nil {
		sourceSnapshot.mu.Lock()
		sourceSnapshot.store = any(s.Store)
		sourceSnapshot.version = version
		sourceSnapshot.sources = cloneBookSources(all)
		sourceSnapshot.mu.Unlock()
	}
	return all, nil
}

func cloneBookSources(in []legado.BookSource) []legado.BookSource {
	out := make([]legado.BookSource, len(in))
	for i, src := range in {
		src.Cookies = maps.Clone(src.Cookies)
		src.Variables = maps.Clone(src.Variables)
		out[i] = src
	}
	return out
}

func (s *Server) GetDiscoverCatalog(ctx context.Context, _ api.GetDiscoverCatalogRequestObject) (api.GetDiscoverCatalogResponseObject, error) {
	rctx := rc(ctx)
	user := currentUser(ctx)

	// Library kinds and the catalog projection are independent; fetch both
	// concurrently instead of serialising two DB round-trips (F-33).
	type libKindsResult struct {
		kinds []model.ExploreKind
		err   error
	}
	libCh := make(chan libKindsResult, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				libCh <- libKindsResult{err: fmt.Errorf("library explore kinds panic: %v", rec)}
			}
		}()
		kinds, err := s.Lib.ExploreKinds(rctx, user.ID)
		libCh <- libKindsResult{kinds, err}
	}()
	var catalogList []legado.CatalogSourceMeta
	var catalogErr error
	if s.Legado != nil {
		catalogList, catalogErr = s.Legado.ListCatalogSources(rctx, true)
	}
	libRes := <-libCh
	libKinds, libErr := libRes.kinds, libRes.err
	if libErr != nil && s.Log != nil {
		s.Log.WarnContext(rctx, "discover catalog: library explore kinds unavailable", "err", truncateErrorDetail(libErr.Error(), 512))
	}
	sources := []discoverSourceDTO{{
		ID:             library.LibrarySourceID,
		Name:           "BookRoom 书库",
		Group:          "本地书库",
		SourceType:     0,
		Builtin:        true,
		EnabledExplore: true,
		Kinds:          convertLibraryExploreKinds(libKinds),
		NeedsKindsLoad: libErr != nil,
	}}

	// 2. Enabled Legado sources (lightweight column projection; avoids decoding full source JSON).
	// When many explore sources are enabled, static exploreUrl entries also defer to lazy /kinds.
	if s.Legado != nil {
		list, err := catalogList, catalogErr
		if err != nil {
			return nil, err
		}
		exploreCount := 0
		for _, m := range list {
			if m.EnabledExplore && strings.TrimSpace(m.ExploreURL) != "" {
				exploreCount++
			}
		}
		deferStatic := exploreCount > exploreKindsCatalogStaticDeferThreshold

		baseIdx := len(sources)
		dynamicPending := make([]int, 0)
		untrustedDynamic := 0
		for i, m := range list {
			var kinds []legado.ExploreKind
			enabledExplore := false
			needsLoad := false
			if m.EnabledExplore && strings.TrimSpace(m.ExploreURL) != "" {
				if !legado.IsDynamicExploreURL(m.ExploreURL) {
					if deferStatic {
						enabledExplore = true
						needsLoad = true
					} else {
						staticKinds, _ := legado.ParseStaticExploreKinds(m.ExploreURL)
						kinds = staticKinds
						enabledExplore = len(kinds) > 0
					}
				} else if ent, ok := s.kindsCache.get(m.SourceID, m.ExploreURL, m.JSLib, m.Header); ok {
					if ent.errMsg == "" {
						kinds = ent.kinds
						enabledExplore = len(kinds) > 0
					} else {
						// Negative cache hit: avoid burning worker slots on repeated catalog loads.
						enabledExplore = true
						needsLoad = true
					}
				} else if s.Worker != nil {
					enabledExplore = true
					needsLoad = true
					dynamicPending = append(dynamicPending, i)
					if !m.IsTrusted {
						untrustedDynamic++
					}
				}
			}
			sources = append(sources, discoverSourceDTO{
				ID:             m.SourceID,
				Name:           m.BookSourceName,
				Group:          m.BookSourceGroup,
				SourceType:     m.BookSourceType,
				EnabledExplore: enabledExplore,
				NeedsKindsLoad: needsLoad,
				Kinds:          kinds,
				ExploreScreen:  m.ExploreScreen,
				HasLoginUI:     m.HasLoginUI,
			})
		}

		// Warm up to exploreKindsCatalogMaxWarmup dynamic sources within a bounded 4s budget.
		var toWarm []int
		for _, idx := range dynamicPending {
			m := list[idx]
			if m.IsTrusted || untrustedDynamic <= exploreKindsCatalogEagerLimit {
				toWarm = append(toWarm, idx)
				if len(toWarm) >= exploreKindsCatalogMaxWarmup {
					break
				}
			}
		}
		if len(toWarm) > 0 && s.Worker != nil {
			warmCtx, warmCancel := context.WithTimeout(rctx, 4*time.Second)
			defer warmCancel()
			var wg sync.WaitGroup
			sem := make(chan struct{}, 6)
			for _, idx := range toWarm {
				wg.Add(1)
				go func(listIdx int) {
					defer wg.Done()
					defer func() {
						if rec := recover(); rec != nil && s.Log != nil {
							s.Log.Error("discover catalog warmup panic", "panic", rec)
						}
					}()
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-warmCtx.Done():
						return
					}
					meta := list[listIdx]
					fullSrc, serr := s.Legado.GetSource(warmCtx, meta.SourceID)
					if serr != nil || fullSrc == nil {
						return
					}
					s.revalidateSourceTrust(warmCtx, fullSrc)
					kinds, kerr := s.evalOrGetDynamicExploreKinds(warmCtx, fullSrc, false)
					if kerr == nil {
						sources[baseIdx+listIdx].Kinds = kinds
						sources[baseIdx+listIdx].NeedsKindsLoad = false
						sources[baseIdx+listIdx].EnabledExplore = len(kinds) > 0
					}
				}(idx)
			}
			wg.Wait()
		}
	}

	return jsonDiscoverResp(http.StatusOK, map[string]any{"sources": sources}), nil
}

func (s *Server) GetDiscoverSourceKinds(ctx context.Context, r api.GetDiscoverSourceKindsRequestObject) (api.GetDiscoverSourceKindsResponseObject, error) {
	rctx := rc(ctx)
	forceRefresh := r.Params.Refresh != nil && *r.Params.Refresh
	if forceRefresh && !currentUser(ctx).IsAdmin {
		return nil, apperr.Forbidden("admin privileges required to refresh source kinds")
	}
	sourceID := strings.TrimSpace(r.SourceId)
	if sourceID == library.LibrarySourceID {
		libKinds, err := s.Lib.ExploreKinds(rctx, currentUser(ctx).ID)
		if err != nil {
			return nil, err
		}
		return jsonDiscoverResp(http.StatusOK, map[string]any{
			"sourceId": library.LibrarySourceID,
			"kinds":    convertLibraryExploreKinds(libKinds),
		}), nil
	}
	if s.Legado == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized")
	}
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, err
	}
	if !src.EnabledExplore || strings.TrimSpace(src.ExploreURL) == "" {
		return jsonDiscoverResp(http.StatusOK, map[string]any{"sourceId": src.SourceID, "kinds": []legado.ExploreKind{}}), nil
	}
	if staticKinds, isStatic := legado.ParseStaticExploreKinds(src.ExploreURL); isStatic {
		if staticKinds == nil {
			staticKinds = []legado.ExploreKind{}
		}
		return jsonDiscoverResp(http.StatusOK, map[string]any{"sourceId": src.SourceID, "kinds": staticKinds}), nil
	}
	kinds, err := s.evalOrGetDynamicExploreKinds(rctx, src, forceRefresh)
	if err != nil {
		return nil, err
	}
	if kinds == nil {
		kinds = []legado.ExploreKind{}
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"sourceId": src.SourceID, "kinds": kinds}), nil
}

func (s *Server) ListDiscoverBooks(ctx context.Context, r api.ListDiscoverBooksRequestObject) (api.ListDiscoverBooksResponseObject, error) {
	rctx := rc(ctx)
	sourceID := derefStr(r.Params.Source)
	if sourceID == "" {
		sourceID = derefStr(r.Params.SourceId)
	}
	if sourceID == "" {
		sourceID = library.LibrarySourceID
	}
	page := 1
	if r.Params.Page != nil && *r.Params.Page >= 1 {
		page = *r.Params.Page
	}
	exploreURL := derefStr(r.Params.Url)

	if sourceID == library.LibrarySourceID {
		lq := library.ListQuery{Limit: 30, Desc: true}
		if page > 1 {
			lq.Cursor = library.EncodeCursor((page - 1) * lq.Limit)
		}
		if exploreURL != "" {
			_ = library.DecodeExploreKindID(exploreURL, &lq, false)
		}
		bp, err := s.Lib.List(rctx, currentUser(ctx).ID, lq)
		if err != nil {
			return nil, err
		}
		workIDs := make([]string, 0, len(bp.Items))
		for _, b := range bp.Items {
			if b.WorkId != nil {
				workIDs = append(workIDs, *b.WorkId)
			}
		}
		serialSet := s.serialWorkSet(rctx, workIDs)
		items := make([]searchrank.MergedWork, 0, len(bp.Items))
		for _, b := range bp.Items {
			wid := ""
			if b.WorkId != nil {
				wid = *b.WorkId
			}
			isSer := wid != "" && strings.EqualFold(string(b.Format), "EPUB") && serialSet[wid]
			author := strings.Join(b.Authors, ", ")
			cov := ""
			if b.HasCover {
				cov = "/api/v1/books/" + b.Hash + "/cover"
			}
			srcType := 0
			if b.WorkType == model.WorkTypeAudiobook || b.Format == model.BookFormatLEGADOAUDIO {
				srcType = legado.SourceTypeAudio
			}
			items = append(items, searchrank.MergedWork{
				Key:        searchrank.WorkKeyForMedia(b.Title, author, srcType),
				Name:       b.Title,
				Author:     author,
				Kind:       strings.Join(b.Tags, ","),
				CoverURL:   cov,
				SourceType: srcType,
				InLibrary:  true,
				BookHash:   b.Hash,
				WorkID:     wid,
				Format:     string(b.Format),
				IsSerial:   isSer,
				Origins: []searchrank.OriginHit{{
					SourceID:   library.LibrarySourceID,
					SourceName: "BookRoom 书库",
					SourceType: srcType,
					InLibrary:  true,
					BookHash:   b.Hash,
					WorkID:     wid,
				}},
			})
		}
		return jsonDiscoverResp(http.StatusOK, map[string]any{
			"sourceId": sourceID,
			"page":     page,
			"total":    bp.Total,
			"hasMore":  bp.NextCursor != nil,
			"items":    items,
		}), nil
	}

	src, err := s.getEnabledSource(rctx, sourceID, true)
	if err != nil {
		return nil, err
	}
	if s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized")
	}
	exploreURL = strings.TrimSpace(derefStr(r.Params.Url))
	if exploreURL == "" {
		return nil, apperr.BadRequest("url query parameter is required")
	}
	if err := s.validateClientExploreURL(rctx, exploreURL, src); err != nil {
		return nil, err
	}
	exploreURL = stripClientURLOptions(exploreURL)
	if exploreURL == "" {
		return nil, apperr.BadRequest("url query parameter is required")
	}
	ectx, ecancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	hits, err := s.Worker.Explore(ectx, src, exploreURL, page)
	ecancel()
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	items := make([]searchrank.MergedWork, 0, len(hits))
	s.recordDiscoverHits(src.SourceID, hits)
	for _, h := range hits {
		items = append(items, searchrank.MergedWork{
			Key:         searchrank.WorkKeyForMedia(h.Name, h.Author, src.BookSourceType),
			Name:        h.Name,
			Author:      h.Author,
			Kind:        h.Kind,
			Intro:       h.Intro,
			CoverURL:    h.CoverURL,
			WordCount:   h.WordCount,
			LastChapter: h.LastChapter,
			SourceType:  src.BookSourceType,
			Origins: []searchrank.OriginHit{{
				SourceID:    src.SourceID,
				SourceName:  src.BookSourceName,
				SourceType:  src.BookSourceType,
				BookURL:     h.BookURL,
				Name:        h.Name,
				Author:      h.Author,
				Kind:        h.Kind,
				Intro:       h.Intro,
				WordCount:   h.WordCount,
				LastChapter: h.LastChapter,
				CoverURL:    h.CoverURL,
			}},
		})
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{
		"sourceId": sourceID,
		"page":     page,
		"hasMore":  len(items) > 0,
		"items":    items,
	}), nil
}

// maxSearchSources returns the operator safety ceiling; 0 or negative means every enabled source is searched.
func (s *Server) maxSearchSources() int { return max(s.DiscoverSearchMaxSources, 0) }

func (s *Server) searchTimeout() time.Duration {
	if s.DiscoverSearchTimeout > 0 {
		return s.DiscoverSearchTimeout
	}
	return defaultDiscoverSearchTimeout
}

func (s *Server) perSourceSearchTimeout() time.Duration {
	if s.DiscoverSearchPerSourceTimeout > 0 {
		return s.DiscoverSearchPerSourceTimeout
	}
	return defaultDiscoverSearchPerSourceTimeout
}

func (s *Server) searchConcurrency() int {
	n := s.DiscoverSearchConcurrency
	if n == 0 {
		n = defaultDiscoverSearchConcurrency
	}
	if s.Worker != nil {
		if cap := s.Worker.MaxConcurrency(); cap > 0 && n > cap {
			n = cap
		}
	}
	return min(max(n, 1), defaultDiscoverSearchConcurrency)
}

func (s *Server) importConcurrency() int {
	n := s.DiscoverImportConcurrency
	if n == 0 {
		n = defaultDiscoverImportConcurrency
	}
	return min(max(n, 1), maxDiscoverImportConcurrency)
}

// chapterRetryDelay returns the wait before retry attempt n (0-based): 400ms then 1200ms,
// each with up to 25% jitter. Deps.DiscoverImportRetryBackoff overrides it for tests.
func (s *Server) chapterRetryDelay(attempt int) time.Duration {
	if s.DiscoverImportRetryBackoff != nil {
		return s.DiscoverImportRetryBackoff(attempt)
	}
	base := discoverChapterRetryBase
	for range attempt {
		base *= 3
	}
	return base + rand.N(base/4+1)
}

// transientChapterError reports whether a chapter failure is worth replaying. Only upstream
// blips qualify (5xx, 408, 429, timeout, worker crash, transport reset). Client and policy
// errors are permanent and must fail fast instead of burning the retry budget.
func transientChapterError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, legado.ErrUnsupportedBrowser) || netutil.IsBlocked(err) {
		return false
	}
	if errors.Is(err, legadoworker.ErrWorkerCrashed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, legado.ErrEmptyChapterContent) {
		return true
	}
	var prob *legado.UpstreamProblem
	if errors.As(err, &prob) {
		switch prob.Code {
		case "not_found", "auth_required", "forbidden", "bad_request",
			"unsupported_browser_capability", "ssrf_blocked", "challenge_required",
			"script_failed", "canceled":
			return false
		case "upstream_error", "timeout", "rate_limited", "worker_error", "chapter_empty":
			return true
		}
		switch {
		case prob.Status == http.StatusRequestTimeout,
			prob.Status == http.StatusTooManyRequests,
			prob.Status >= 500:
			return true
		case prob.Status >= 400:
			return false
		}
		return false
	}
	// Unclassified worker RPC failures are transport-level (EOF, reset, TLS, deadline).
	return true
}

// fetchChapterWithRetry replays a chapter fetch up to discoverChapterImportAttempts times on
// transient upstream failures. Context cancellation aborts both the backoff and the fetch.
func (s *Server) fetchChapterWithRetry(ctx context.Context, src *legado.BookSource, chapterURL, nextURL string, info *legado.BookInfo) (string, error) {
	var lastErr error
	for attempt := range discoverChapterImportAttempts {
		if attempt > 0 {
			if delay := s.chapterRetryDelay(attempt - 1); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return "", ctx.Err()
				case <-timer.C:
				}
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		text, err := s.Worker.Chapter(ctx, src, chapterURL, nextURL, info)
		if err == nil && strings.TrimSpace(text) != "" {
			return text, nil
		}
		if err == nil {
			err = &legado.UpstreamProblem{
				Status: http.StatusBadGateway,
				Code:   legado.ErrEmptyChapterContent.Error(),
				Detail: "book source returned empty chapter content",
			}
		}
		lastErr = err
		if !transientChapterError(err) {
			return "", err
		}
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
	}
	return "", lastErr
}

func (s *Server) DiscoverSearchSSE(ctx context.Context, r api.DiscoverSearchSSERequestObject) (api.DiscoverSearchSSEResponseObject, error) {
	rctx := rc(ctx)
	userID := currentUser(ctx).ID
	q := strings.TrimSpace(r.Params.Q)
	if q == "" {
		return nil, apperr.BadRequest("q query parameter is required")
	}
	precision := r.Params.Precision != nil && *r.Params.Precision
	scope := derefStr(r.Params.Scope)
	mediaType := "all"
	if r.Params.MediaType != nil && strings.TrimSpace(string(*r.Params.MediaType)) != "" {
		mediaType = strings.ToLower(strings.TrimSpace(string(*r.Params.MediaType)))
	}
	sourceTypeFilter := derefIntPtr(r.Params.SourceType)
	matchesMedia := func(st int) bool {
		if sourceTypeFilter != nil && st != *sourceTypeFilter {
			return false
		}
		switch mediaType {
		case "audio":
			return st == legado.SourceTypeAudio
		case "text":
			return st != legado.SourceTypeAudio
		default:
			return true
		}
	}
	mediaConflict := (mediaType == "audio" && sourceTypeFilter != nil && *sourceTypeFilter != legado.SourceTypeAudio) ||
		(mediaType == "text" && sourceTypeFilter != nil && *sourceTypeFilter == legado.SourceTypeAudio)
	wantAudioOnly := !mediaConflict && (mediaType == "audio" || (sourceTypeFilter != nil && *sourceTypeFilter == legado.SourceTypeAudio))
	wantTextOnly := !mediaConflict && (mediaType == "text" || (sourceTypeFilter != nil && *sourceTypeFilter != legado.SourceTypeAudio))
	page := 1
	if r.Params.Page != nil && *r.Params.Page >= 1 {
		page = *r.Params.Page
	}

	maxSources := s.maxSearchSources()
	searchTimeout := s.searchTimeout()

	// Global + per-user admission before opening the stream, so overload is
	// a clean 429 rather than N unbounded 16-way fan-outs (F-07).
	release, err := s.acquireLongTask(rctx, userID, longTaskWeightSearch)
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
		emit := func(event string, payload any) error {
			err := stream.eventCtx(streamCtx, event, payload)
			if err != nil {
				if s.Log != nil {
					s.Log.Warn("discover search SSE write failed", "event", event, "err", err)
				}
				cancelStream()
			}
			return err
		}

		// Preload shelved audiobook works matching q so external audio hits always carry library state.
		shelvedAudio := map[string]model.Book{}
		if !mediaConflict && !wantTextOnly {
			if ap, aerr := s.Lib.List(streamCtx, userID, library.ListQuery{
				Q:        q,
				WorkType: string(model.WorkTypeAudiobook),
				Limit:    100,
				Desc:     true,
			}); aerr == nil {
				for _, ab := range ap.Items {
					ak := searchrank.WorkKeyForMedia(ab.Title, strings.Join(ab.Authors, ", "), legado.SourceTypeAudio)
					if _, exists := shelvedAudio[ak]; !exists {
						shelvedAudio[ak] = ab
					}
				}
			}
		}

		// 1. Instant local library hits (<20ms). The library has no upstream paging, so local
		// hits belong to the first page only; deeper pages must not replay them.
		if !mediaConflict && page == 1 && (scope == "" || scope == library.LibrarySourceID) {
			libQuery := library.ListQuery{Q: q, Limit: 50, Desc: true}
			if wantAudioOnly {
				libQuery.WorkType = string(model.WorkTypeAudiobook)
			} else if wantTextOnly {
				libQuery.ExcludeWorkType = string(model.WorkTypeAudiobook)
			}
			bp, err := s.Lib.List(streamCtx, userID, libQuery)
			if err == nil {
				workIDs := make([]string, 0, len(bp.Items))
				for _, b := range bp.Items {
					if b.WorkId != nil {
						workIDs = append(workIDs, *b.WorkId)
					}
				}
				serialSet := s.serialWorkSet(streamCtx, workIDs)
				libCandidates := make([]searchrank.Candidate, 0, len(bp.Items))
				for _, b := range bp.Items {
					wid := ""
					if b.WorkId != nil {
						wid = *b.WorkId
					}
					cov := ""
					if b.HasCover {
						cov = "/api/v1/books/" + b.Hash + "/cover"
					}
					st := 0
					if b.WorkType == model.WorkTypeAudiobook || b.Format == model.BookFormatLEGADOAUDIO {
						st = legado.SourceTypeAudio
					}
					libCandidates = append(libCandidates, searchrank.Candidate{
						Name:       b.Title,
						Author:     strings.Join(b.Authors, ", "),
						Kind:       strings.Join(b.Tags, ","),
						CoverURL:   cov,
						SourceID:   library.LibrarySourceID,
						SourceName: "BookRoom 书库",
						SourceType: st,
						InLibrary:  true,
						BookHash:   b.Hash,
						WorkID:     wid,
						Format:     string(b.Format),
						IsSerial:   wid != "" && strings.EqualFold(string(b.Format), "EPUB") && serialSet[wid],
					})
				}
				if err := emit("results", map[string]any{
					"sourceId": library.LibrarySourceID,
					"delta":    true,
					"items":    searchrank.MergeAndRank(q, precision, libCandidates),
				}); err != nil {
					return nil
				}
			}
		}

		// 2. Bounded concurrent fan-out across enabled Legado sources via multiplexed legado-worker.
		var extSources []legado.BookSource
		if !mediaConflict && s.Legado != nil && s.Worker != nil && scope != library.LibrarySourceID {
			// Exact source scope loads just that source instead of decoding
			// every enabled source's rules/JS first (F-33).
			if scope != "" {
				one, err := s.Legado.GetSource(streamCtx, scope)
				if err == nil && one != nil {
					if one.Enabled && matchesMedia(one.BookSourceType) {
						s.revalidateSourceTrust(streamCtx, one)
						extSources = []legado.BookSource{*one}
					}
				} else if all, err := s.enabledSourcesSnapshot(streamCtx); err == nil {
					for _, src := range all {
						if !matchesMedia(src.BookSourceType) {
							continue
						}
						if src.SourceID != scope && !legado.HasGroupTokenFold(src.BookSourceGroup, scope) {
							continue
						}
						extSources = append(extSources, src)
					}
				}
			} else if all, err := s.enabledSourcesSnapshot(streamCtx); err == nil {
				for _, src := range all {
					if !matchesMedia(src.BookSourceType) {
						continue
					}
					extSources = append(extSources, src)
				}
			}
		}
		// Trusted sources go first so slow/metered sources never starve them; stable sort keeps repository order.
		sort.SliceStable(extSources, func(i, j int) bool {
			return extSources[i].IsTrusted && !extSources[j].IsTrusted
		})
		availableTotal := len(extSources)
		sourcesCapped := false
		if maxSources > 0 && len(extSources) > maxSources {
			extSources = extSources[:maxSources]
			sourcesCapped = true
		}

		total := len(extSources)
		var searched atomic.Int32
		var sourcesWithHits atomic.Int32
		var timedOut atomic.Bool
		if err := emit("progress", map[string]any{
			"searched":       0,
			"total":          total,
			"availableTotal": availableTotal,
			"capped":         sourcesCapped,
		}); err != nil {
			return nil
		}

		searchCtx, cancelSearch := context.WithTimeout(streamCtx, searchTimeout)
		defer cancelSearch()

		// Fixed worker pool: bounded goroutines even with thousands of enabled sources, and jobs are
		// fed in priority order without allocating one goroutine per source.
		searchOne := func(source legado.BookSource) {
			sctx, cancel := context.WithTimeout(searchCtx, s.perSourceSearchTimeout())
			hits, err := s.Worker.Search(sctx, &source, q, page)
			cancel()
			if err == nil && len(hits) > 0 {
				sourcesWithHits.Add(1)
			}
			if err != nil && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
				timedOut.Store(true)
			}
			curSearched := int(searched.Add(1))
			if streamCtx.Err() != nil {
				return
			}

			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				code := "source_error"
				detail := err.Error()
				remediation := ""
				var prob *legado.UpstreamProblem
				if errors.As(err, &prob) {
					code = prob.Code
					detail = prob.Detail
					remediation = prob.Remediation
				} else if errors.Is(err, legado.ErrUnsupportedBrowser) {
					code = "unsupported_browser_capability"
				} else if errors.Is(err, context.DeadlineExceeded) {
					code = "timeout"
					detail = "upstream request timed out"
				}
				if emitErr := emit("source_error", map[string]any{
					"sourceId":    source.SourceID,
					"sourceName":  source.BookSourceName,
					"code":        code,
					"detail":      sanitizeErrorDetail(detail, http.StatusBadGateway),
					"remediation": remediation,
				}); emitErr != nil {
					return
				}
			} else if len(hits) > 0 {
				s.recordDiscoverHits(source.SourceID, hits)
				srcCandidates := make([]searchrank.Candidate, 0, len(hits))
				for _, h := range hits {
					cand := searchrank.Candidate{
						Name:        h.Name,
						Author:      h.Author,
						Kind:        h.Kind,
						Intro:       h.Intro,
						CoverURL:    h.CoverURL,
						WordCount:   h.WordCount,
						LastChapter: h.LastChapter,
						SourceID:    source.SourceID,
						SourceName:  source.BookSourceName,
						SourceType:  source.BookSourceType,
						BookURL:     h.BookURL,
					}
					if source.BookSourceType == legado.SourceTypeAudio && len(shelvedAudio) > 0 {
						if ab, ok := shelvedAudio[searchrank.WorkKeyForMedia(h.Name, h.Author, legado.SourceTypeAudio)]; ok {
							cand.InLibrary = true
							cand.BookHash = ab.Hash
							if ab.WorkId != nil {
								cand.WorkID = *ab.WorkId
							}
							cand.Format = string(ab.Format)
						}
					}
					srcCandidates = append(srcCandidates, cand)
				}
				if emitErr := emit("results", map[string]any{
					"sourceId": source.SourceID,
					"delta":    true,
					"items":    searchrank.MergeAndRank(q, precision, srcCandidates),
				}); emitErr != nil {
					return
				}
			}
			if emitErr := emit("progress", map[string]any{"searched": curSearched, "total": total}); emitErr != nil {
				return
			}
		}

		jobs := make(chan legado.BookSource)
		var wg sync.WaitGroup
		workers := min(s.searchConcurrency(), len(extSources))
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil && s.Log != nil {
						s.Log.Error("discover search worker panic", "panic", rec)
					}
				}()
				for source := range jobs {
					if searchCtx.Err() != nil {
						if errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
							timedOut.Store(true)
						}
						return
					}
					searchOne(source)
				}
			}()
		}
	feed:
		for _, src := range extSources {
			select {
			case jobs <- src:
			case <-searchCtx.Done():
				timedOut.Store(true)
				break feed
			}
		}
		close(jobs)
		wg.Wait()
		if rctx.Err() == nil && !stream.failed() {
			_ = emit("done", map[string]any{
				"total":          total,
				"searched":       int(searched.Load()),
				"availableTotal": availableTotal,
				"truncated":      timedOut.Load() || sourcesCapped || errors.Is(searchCtx.Err(), context.DeadlineExceeded),
				"capped":         sourcesCapped,
				"page":           page,
				"hasMore":        int(sourcesWithHits.Load()) > 0,
			})
		}
		return nil
	}), nil
}

func (s *Server) GetDiscoverCover(ctx context.Context, r api.GetDiscoverCoverRequestObject) (api.GetDiscoverCoverResponseObject, error) {
	rctx := rc(ctx)
	sourceID := derefStr(r.Params.Source)
	if sourceID == "" {
		sourceID = derefStr(r.Params.SourceId)
	}
	rawURL := strings.TrimSpace(r.Params.Url)
	if sourceID == "" || rawURL == "" {
		return nil, apperr.BadRequest("source and url query parameters are required")
	}
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, err
	}
	if s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized")
	}
	rawURL = stripClientURLOptions(rawURL)
	cctx, ccancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	cov, err := s.Worker.FetchCover(cctx, src, rawURL)
	ccancel()
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	coverCT, ok := coverContentType(cov.Data)
	if !ok {
		return nil, apperr.New(http.StatusBadGateway, "upstream", "upstream cover is not a supported bitmap image")
	}
	return discoverWriter(func(w http.ResponseWriter) error {
		w.Header().Set("Content-Type", coverCT)
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.WriteHeader(http.StatusOK)
		_, err := w.Write(cov.Data)
		return err
	}), nil
}

type importProgressFunc func(stage string, current, total int, message string)

// runDiscoverImportDeduped deduplicates concurrent imports of the same book
// by the same user (double-click / retry) and applies long-task admission to
// the single leader execution (F-07). Followers share the leader's result.
func digestDiscoverHint(hint *api.DiscoverMetadataHint) string {
	if hint == nil {
		return ""
	}
	b, err := json.Marshal(hint)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (s *Server) runDiscoverImportDeduped(ctx context.Context, userID string, src *legado.BookSource, bookURL, format, shelf string, hint *api.DiscoverMetadataHint, onProgress importProgressFunc, onWait func()) (map[string]any, error) {
	key := strings.Join([]string{"discover-import", userID, src.SourceID, bookURL, format, shelf, digestDiscoverHint(hint)}, "\x00")
	val, _, err := runDeduped(ctx, key, discoverImportTotalBudget, onWait, func(leaderCtx context.Context) (any, error) {
		release, aerr := s.acquireLongTask(leaderCtx, userID, longTaskWeightImport)
		if aerr != nil {
			return nil, aerr
		}
		defer release()
		return s.runDiscoverImport(leaderCtx, userID, src, bookURL, format, shelf, hint, onProgress)
	})
	if err != nil {
		return nil, err
	}
	res, _ := val.(map[string]any)
	return res, nil
}

func (s *Server) ImportDiscoverBook(ctx context.Context, r api.ImportDiscoverBookRequestObject) (api.ImportDiscoverBookResponseObject, error) {
	rctx := rc(ctx)
	userID := currentUser(ctx).ID
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid json body")
	}
	wantSSE := (r.Params.Stream != nil && *r.Params.Stream)
	if gc := ginCtx(ctx); gc != nil && strings.Contains(gc.GetHeader("Accept"), "text/event-stream") {
		wantSSE = true
	}

	reqSourceID := strings.TrimSpace(r.Body.SourceId)
	reqBookURL := strings.TrimSpace(r.Body.BookUrl)
	reqFormat := "epub"
	if r.Body.Format != nil && strings.TrimSpace(string(*r.Body.Format)) != "" {
		reqFormat = string(*r.Body.Format)
	}
	reqShelf := derefStr(r.Body.Shelf)
	if len([]rune(reqShelf)) > 128 {
		return nil, apperr.BadRequest("shelf exceeds 128 characters")
	}
	hint := r.Body.MetadataHint
	// F-22: disabled source is 404 even before worker availability is considered.
	src, err := s.getEnabledSource(rctx, reqSourceID, false)
	if err != nil {
		return nil, err
	}
	if s.Worker == nil || s.Serial == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "discover import not initialized")
	}

	if wantSSE {
		return discoverWriter(func(w http.ResponseWriter) error {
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
			emit := func(event string, payload any) error {
				err := stream.eventCtx(streamCtx, event, payload)
				if err != nil {
					if s.Log != nil {
						s.Log.Warn("discover import SSE write failed", "event", event, "err", err)
					}
					cancelStream()
				}
				return err
			}

			// Track the last stage so a failed import is diagnosable from logs alone.
			var progressMu sync.Mutex
			lastStage := ""
			lastCurrent, lastTotal := 0, 0
			res, err := s.runDiscoverImportDeduped(streamCtx, userID, src, reqBookURL, reqFormat, reqShelf, hint, func(stage string, current, total int, message string) {
				progressMu.Lock()
				lastStage, lastCurrent, lastTotal = stage, current, total
				progressMu.Unlock()
				_ = emit("progress", map[string]any{
					"stage":   stage,
					"current": current,
					"total":   total,
					"message": message,
				})
			}, func() {
				_ = emit("progress", map[string]any{"stage": "waiting", "current": 0, "total": 0, "message": "同一本书正在导入中，等待其完成…"})
			})
			if rctx.Err() != nil || stream.failed() {
				return nil
			}
			if err != nil {
				code := "import_error"
				status := http.StatusBadGateway
				detail := err.Error()
				if ae, ok := apperr.As(err); ok {
					code = sseErrorCode(ae)
					detail = ae.Detail
					if ae.Status > 0 {
						status = ae.Status
					}
				}
				progressMu.Lock()
				stage, current, total := lastStage, lastCurrent, lastTotal
				progressMu.Unlock()
				slog.WarnContext(rctx, "discover import failed",
					"source_id", reqSourceID,
					"book_url", reqBookURL,
					"code", code,
					"status", status,
					"detail", truncateErrorDetail(detail, maxErrorDetailBytes),
					"stage", stage,
					"current", current,
					"total", total,
				)
				_ = emit("error", map[string]any{
					"code":   code,
					"detail": sanitizeErrorDetail(detail, status),
					"status": status,
				})
				return nil
			}
			_ = emit("done", res)
			return nil
		}), nil
	}

	res, err := s.runDiscoverImportDeduped(rctx, userID, src, reqBookURL, reqFormat, reqShelf, hint, nil, nil)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusCreated, res), nil
}

type asyncCoverResult struct {
	data     []byte
	mime     string
	rejected string
}

type resolvedImportMetadata struct {
	meta           *library.Metadata
	seedSource     string
	fieldSources   map[string]string
	appliedSource  string // bookInfo | hint | embedded | scrape-queued
	appliedFields  []string
	rejected       []string
	useHintCover   bool
	hintCoverURL   string
	effectiveTitle string
}

func authorsOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	set := make(map[string]bool, len(a))
	for _, x := range a {
		if f := searchrank.Fold(x); f != "" {
			set[f] = true
		}
	}
	if len(set) == 0 {
		return true
	}
	for _, y := range b {
		fy := searchrank.Fold(y)
		if fy == "" {
			continue
		}
		if set[fy] {
			return true
		}
		for k := range set {
			if strings.Contains(k, fy) || strings.Contains(fy, k) {
				return true
			}
		}
	}
	return false
}

func hintToRawInput(hint *api.DiscoverMetadataHint, bookURL string) library.DiscoverMetaInput {
	if hint == nil {
		return library.DiscoverMetaInput{}
	}
	var authors []string
	if hint.Authors != nil {
		authors = *hint.Authors
	}
	var tags []string
	if hint.Tags != nil {
		tags = *hint.Tags
	}
	return library.DiscoverMetaInput{
		Name:        derefStr(hint.Name),
		Author:      derefStr(hint.Author),
		Authors:     authors,
		Intro:       derefStr(hint.Intro),
		Kind:        derefStr(hint.Kind),
		Tags:        tags,
		WordCount:   derefStr(hint.WordCount),
		LastChapter: derefStr(hint.LastChapter),
		Language:    derefStr(hint.Language),
		Published:   derefStr(hint.Published),
		ISBN:        derefStr(hint.Isbn),
		Publisher:   derefStr(hint.Publisher),
		SourceURL:   bookURL,
	}
}

func resolveImportMetadata(src *legado.BookSource, bookURL string, info *legado.BookInfo, hint *api.DiscoverMetadataHint, isFile bool) resolvedImportMetadata {
	srcTag := "discover"
	if src != nil && src.SourceID != "" {
		srcTag = "discover:" + src.SourceID
	}
	wt := model.WorkTypeWebnovel
	if isFile {
		wt = model.WorkTypeUnknown
	}
	biMeta := library.NormalizeDiscoverMeta(library.DiscoverMetaInput{
		Name:        info.Name,
		Author:      info.Author,
		Intro:       info.Intro,
		Kind:        info.Kind,
		WordCount:   info.WordCount,
		LastChapter: info.LastChapter,
		WorkType:    wt,
		SourceURL:   bookURL,
	})
	merged := &library.Metadata{
		Title:       biMeta.Title,
		Authors:     slices.Clone(biMeta.Authors),
		Description: biMeta.Description,
		Publisher:   biMeta.Publisher,
		Published:   biMeta.Published,
		Language:    biMeta.Language,
		ISBN:        biMeta.ISBN,
		Tags:        slices.Clone(biMeta.Tags),
		WorkType:    biMeta.WorkType,
		Webnovel:    biMeta.Webnovel,
	}
	fs := map[string]string{}
	var applied []string
	var rejected []string
	mark := func(f model.MetadataField, s string) {
		fs[string(f)] = s
		applied = append(applied, string(f))
	}
	bookInfoCount := 0
	hintCount := 0
	if biMeta.Title != "" {
		mark(model.MetadataFieldTitle, srcTag)
		bookInfoCount++
	}
	if len(biMeta.Authors) > 0 {
		mark(model.MetadataFieldAuthors, srcTag)
		bookInfoCount++
	}
	if biMeta.Description != "" {
		mark(model.MetadataFieldDescription, srcTag)
		bookInfoCount++
	}
	if len(biMeta.Tags) > 0 {
		mark(model.MetadataFieldTags, srcTag)
		bookInfoCount++
	}
	if biMeta.Language != "" {
		mark(model.MetadataFieldLanguage, srcTag)
		bookInfoCount++
	}
	if biMeta.Published != "" {
		mark(model.MetadataFieldPublished, srcTag)
		bookInfoCount++
	}
	if biMeta.Publisher != "" {
		mark(model.MetadataFieldPublisher, srcTag)
		bookInfoCount++
	}
	if biMeta.ISBN != "" {
		mark(model.MetadataFieldIsbn, srcTag)
		bookInfoCount++
	}

	var hintMeta *library.Metadata
	hintAccepted := false
	if hint != nil {
		hintIn := hintToRawInput(hint, bookURL)
		hintIn.WorkType = wt
		hintMeta = library.NormalizeDiscoverMeta(hintIn)
		hintAccepted = true
		if biMeta.Title != "" && hintMeta.Title != "" && searchrank.Fold(biMeta.Title) != searchrank.Fold(hintMeta.Title) {
			hintAccepted = false
			rejected = append(rejected, "hint:name-mismatch")
		} else if len(biMeta.Authors) > 0 && len(hintMeta.Authors) > 0 && !authorsOverlap(biMeta.Authors, hintMeta.Authors) {
			hintAccepted = false
			rejected = append(rejected, "hint:author-mismatch")
		}
	}

	if hintAccepted && hintMeta != nil {
		if merged.Title == "" && hintMeta.Title != "" {
			merged.Title = hintMeta.Title
			mark(model.MetadataFieldTitle, "hint")
			hintCount++
		}
		if len(merged.Authors) == 0 && len(hintMeta.Authors) > 0 {
			merged.Authors = slices.Clone(hintMeta.Authors)
			mark(model.MetadataFieldAuthors, "hint")
			hintCount++
		}
		if merged.Description == "" && hintMeta.Description != "" {
			merged.Description = hintMeta.Description
			mark(model.MetadataFieldDescription, "hint")
			hintCount++
		}
		if len(merged.Tags) == 0 && len(hintMeta.Tags) > 0 {
			merged.Tags = slices.Clone(hintMeta.Tags)
			mark(model.MetadataFieldTags, "hint")
			hintCount++
		}
		if merged.Language == "" && hintMeta.Language != "" {
			merged.Language = hintMeta.Language
			mark(model.MetadataFieldLanguage, "hint")
			hintCount++
		}
		if merged.Publisher == "" && hintMeta.Publisher != "" {
			merged.Publisher = hintMeta.Publisher
			mark(model.MetadataFieldPublisher, "hint")
			hintCount++
		}
		if merged.Published == "" && hintMeta.Published != "" {
			merged.Published = hintMeta.Published
			mark(model.MetadataFieldPublished, "hint")
			hintCount++
		}
		if merged.ISBN == "" && hintMeta.ISBN != "" {
			merged.ISBN = hintMeta.ISBN
			if isFile && (merged.WorkType == "" || merged.WorkType == model.WorkTypeUnknown) {
				merged.WorkType = model.WorkTypePublished
			}
			mark(model.MetadataFieldIsbn, "hint")
			hintCount++
		}
		if hintMeta.Webnovel != nil {
			if merged.Webnovel == nil {
				merged.Webnovel = hintMeta.Webnovel
			} else {
				if merged.Webnovel.WordCount == nil && hintMeta.Webnovel.WordCount != nil {
					merged.Webnovel.WordCount = hintMeta.Webnovel.WordCount
				}
				if merged.Webnovel.LatestChapter == nil && hintMeta.Webnovel.LatestChapter != nil {
					merged.Webnovel.LatestChapter = hintMeta.Webnovel.LatestChapter
				}
				if merged.Webnovel.Status == nil && hintMeta.Webnovel.Status != nil {
					merged.Webnovel.Status = hintMeta.Webnovel.Status
				}
				if merged.Webnovel.LatestUpdate == nil && hintMeta.Webnovel.LatestUpdate != nil {
					merged.Webnovel.LatestUpdate = hintMeta.Webnovel.LatestUpdate
				}
			}
		}
	}

	useHintCover := false
	hintCoverURL := ""
	if strings.TrimSpace(info.CoverURL) == "" && hintAccepted && hint != nil && hint.CoverUrl != nil {
		if raw := strings.TrimSpace(*hint.CoverUrl); raw != "" {
			useHintCover = true
			hintCoverURL = raw
		}
	}

	appliedSource := "scrape-queued"
	if bookInfoCount > 0 {
		appliedSource = "bookInfo"
	} else if hintCount > 0 {
		appliedSource = "hint"
	} else if isFile {
		appliedSource = "embedded"
	}
	effectiveTitle := merged.Title
	if effectiveTitle == "" {
		effectiveTitle = strings.TrimSpace(info.Name)
	}
	if !isFile && effectiveTitle == "" {
		effectiveTitle = "book"
	}

	seedSource := srcTag
	if bookInfoCount == 0 && hintCount > 0 {
		seedSource = "hint"
	}

	return resolvedImportMetadata{
		meta:           merged,
		seedSource:     seedSource,
		fieldSources:   fs,
		appliedSource:  appliedSource,
		appliedFields:  applied,
		rejected:       rejected,
		useHintCover:   useHintCover,
		hintCoverURL:   hintCoverURL,
		effectiveTitle: effectiveTitle,
	}
}

const maxHintCoverBytes = 8 << 20

func (s *Server) validateHintCoverURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return errors.New("invalid hint cover url length")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return errors.New("invalid hint cover url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("unsupported hint cover url scheme")
	}
	allowLoopback := s != nil && s.ImportFetcher != nil && s.ImportFetcher.allowLoopback
	if port := u.Port(); port != "" && port != "80" && port != "443" && !allowLoopback {
		return errors.New("unsupported hint cover url port")
	}
	return nil
}

func (s *Server) startCoverFetchAsync(ctx context.Context, src *legado.BookSource, metaRes resolvedImportMetadata, coverURL string) <-chan asyncCoverResult {
	ch := make(chan asyncCoverResult, 1)
	if strings.TrimSpace(coverURL) != "" {
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.WarnContext(ctx, "discover import: FetchCover panic", "source_id", src.SourceID, "panic", rec)
				}
				close(ch)
			}()
			covCtx, covCancel := context.WithTimeout(ctx, 15*time.Second)
			defer covCancel()
			cov, cerr := s.Worker.FetchCover(covCtx, src, coverURL)
			if cerr != nil {
				slog.WarnContext(ctx, "discover import: FetchCover failed",
					"source_id", src.SourceID,
					"cover_url", coverURL,
					"err", cerr,
				)
				return
			}
			ch <- asyncCoverResult{data: cov.Data, mime: cov.ContentType}
		}()
		return ch
	}
	if !metaRes.useHintCover || metaRes.hintCoverURL == "" {
		ch <- asyncCoverResult{}
		close(ch)
		return ch
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.WarnContext(ctx, "discover import: hint FetchCover panic", "panic", rec)
			}
			close(ch)
		}()
		if verr := s.validateHintCoverURL(metaRes.hintCoverURL); verr != nil {
			slog.WarnContext(ctx, "discover import: rejected hint coverUrl", "url", metaRes.hintCoverURL, "err", verr)
			ch <- asyncCoverResult{rejected: "coverUrl"}
			return
		}
		hctx, hcancel := context.WithTimeout(ctx, 10*time.Second)
		defer hcancel()
		var allowedPorts []uint16
		if !s.importFetcher().allowLoopback {
			allowedPorts = []uint16{80, 443}
		}
		resp, err := s.importFetcher().FetchBookStream(hctx, importFetchRequest{
			URL:          metaRes.hintCoverURL,
			MaxBytes:     maxHintCoverBytes,
			AllowedPorts: allowedPorts,
		})
		if err != nil {
			slog.WarnContext(ctx, "discover import: hint coverUrl fetch failed", "url", metaRes.hintCoverURL, "err", err)
			ch <- asyncCoverResult{rejected: "coverUrl"}
			return
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxHintCoverBytes+1))
		resp.Body.Close()
		if rerr != nil || len(data) == 0 || len(data) > maxHintCoverBytes {
			ch <- asyncCoverResult{rejected: "coverUrl"}
			return
		}
		ct, ok := coverContentType(data)
		if !ok {
			slog.WarnContext(ctx, "discover import: hint coverUrl invalid image", "url", metaRes.hintCoverURL)
			ch <- asyncCoverResult{rejected: "coverUrl"}
			return
		}
		ch <- asyncCoverResult{data: data, mime: ct}
	}()
	return ch
}

func (s *Server) attachBookAndMetaApplied(ctx context.Context, userID string, res map[string]any, source string, fields []string, coverOK bool, rejected []string) map[string]any {
	if fields == nil {
		fields = []string{}
	}
	metaApplied := map[string]any{
		"source": source,
		"fields": fields,
		"cover":  coverOK,
	}
	if len(rejected) > 0 {
		metaApplied["rejected"] = rejected
	}
	res["metadataApplied"] = metaApplied
	if s.Lib != nil {
		if h, _ := res["hash"].(string); h != "" {
			if b, berr := s.Lib.GetByHash(ctx, userID, h); berr == nil {
				res["book"] = modelBookToAPI(b)
			}
		}
	}
	return res
}

func (s *Server) runDiscoverImport(ctx context.Context, userID string, src *legado.BookSource, bookURL, format, shelf string, hint *api.DiscoverMetadataHint, onProgress importProgressFunc) (map[string]any, error) {
	ctx, cancelBudget := context.WithTimeout(ctx, discoverImportTotalBudget)
	defer cancelBudget()
	notify := func(stage string, current, total int, msg string) {
		if onProgress != nil {
			onProgress(stage, current, total, msg)
		}
	}
	bookURL = stripClientURLOptions(bookURL)
	notify("book_info", 0, 0, "正在解析书籍详情…")
	info, err := s.Worker.BookInfo(ctx, src, bookURL)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	if info.BookURL == "" {
		info.BookURL = bookURL
	}
	s.backfillBookInfo(ctx, src, bookURL, &info)

	isAudio := src.BookSourceType == legado.SourceTypeAudio
	isFile := !isAudio && (src.BookSourceType == legado.SourceTypeFile || len(info.DownloadURLs) > 0)
	metaRes := resolveImportMetadata(src, bookURL, &info, hint, isFile)
	if isAudio {
		metaRes.meta.WorkType = model.WorkTypeAudiobook
	}

	// Start cover fetch concurrently with file download or TOC + chapter fetching (15s cap).
	coverCh := s.startCoverFetchAsync(ctx, src, metaRes, info.CoverURL)
	waitCover := func() ([]byte, string, string) {
		res := <-coverCh
		return res.data, res.mime, res.rejected
	}

	// Audio-type source (bookSourceType = 1): instant shelf projection with zero audio downloads.
	if isAudio {
		res, err := s.runDiscoverAudioImport(ctx, userID, src, bookURL, info, shelf, metaRes, waitCover, notify)
		if err != nil {
			return nil, err
		}
		notify("packaging", 1, 1, "已加入有声书架")
		return res, nil
	}

	// File-type source (bookSourceType = 3) or explicit downloadUrls.
	if isFile {
		res, err := s.importFileSourceBook(ctx, userID, src, info, shelf, metaRes, waitCover, notify)
		if err != nil {
			return nil, err
		}
		notify("packaging", 1, 1, "入库完成")
		return res, nil
	}

	// Chapter-type source (bookSourceType = 0).
	tocURL := info.TocURL
	if tocURL == "" {
		tocURL = bookURL
	}
	notify("toc", 0, 0, "正在拉取目录…")
	toc, err := s.Worker.Toc(ctx, src, tocURL, &info)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	if len(toc) == 0 {
		return nil, apperr.New(http.StatusBadGateway, "toc_empty", "book source returned empty chapter list")
	}

	type chapterSlot struct {
		idx    int
		tocIdx int
		ch     legado.Chapter
	}
	slots := make([]chapterSlot, 0, len(toc))
	for i, ch := range toc {
		if ch.IsVolume && ch.URL == "" {
			continue
		}
		slots = append(slots, chapterSlot{idx: len(slots), tocIdx: i, ch: ch})
	}
	if len(slots) == 0 {
		return nil, apperr.New(http.StatusBadGateway, "toc_empty", "book source returned empty chapter list")
	}
	if len(slots) > serial.MaxChapters {
		return nil, apperr.TooLarge("serial: chapter count exceeds limit")
	}

	// Pre-import dedup: if the exact (source_id, book_url) is already ingested with
	// at least as many chapters and matching format, attach/project without re-fetching.
	wantFmt := strings.ToUpper(strings.TrimSpace(format))
	if wantFmt == "" {
		wantFmt = "EPUB"
	}
	var repairExisting *serial.ExistingSerialMatch
	if wantFmt == "EPUB" && s.Serial != nil {
		if existing, derr := s.Serial.FindSerialBySourceBook(ctx, src.SourceID, bookURL); derr == nil && existing != nil &&
			strings.EqualFold(existing.Format, wantFmt) {
			healthy := s.serialChaptersHealthy(ctx, existing.WorkID, len(slots))
			if existing.ChapterCount >= len(slots) && healthy {
				notify("packaging", len(slots), len(slots), "作品已在书库中，直接关联…")
				res, perr := s.Serial.EnsureSerialUserProjection(ctx, existing, userID, shelf)
				if perr != nil {
					return nil, perr
				}
				_ = s.Serial.DeleteDraftChapters(ctx, src.SourceID, bookURL)
				out := map[string]any{
					"workId":       res.WorkID,
					"hash":         res.Hash,
					"oldHash":      res.OldHash,
					"metaHash":     res.MetaHash,
					"format":       res.Format,
					"chapterCount": res.ChapterCount,
					"addedCount":   res.AddedCount,
					"isSerial":     res.IsSerial,
				}
				return s.attachBookAndMetaApplied(ctx, userID, out, metaRes.appliedSource, metaRes.appliedFields, false, metaRes.rejected), nil
			}
			if !healthy {
				repairExisting = existing
			}
		}
	}

	// Load resumable chapter drafts (<24h TTL) so interrupted imports skip completed chapters.
	drafts, _ := s.Serial.LoadDraftChapters(ctx, src.SourceID, bookURL)

	var fetchedMap map[string]string
	if strings.TrimSpace(src.MainJS) != "" && strings.Contains(src.MainJS, "getContents") {
		notify("chapters", 0, len(slots), "批量拉取正文中…")
		fetchedMap, err = s.Worker.ChapterBatch(ctx, src, bookURL, toc, &info)
		if err != nil && len(fetchedMap) == 0 {
			return nil, mapWorkerErr(err)
		}
		if err != nil && s.Log != nil {
			s.Log.WarnContext(ctx, "discover import: chapter batch partial, falling back per chapter",
				"fetched", len(fetchedMap), "total", len(slots), "err", err)
		}
	}

	totalCh := len(slots)
	// Precompute the "next chapter" URL table once so workers never rescan the TOC.
	nextURLs := make([]string, len(toc))
	next := ""
	for i := len(toc) - 1; i >= 0; i-- {
		nextURLs[i] = next
		if strings.TrimSpace(toc[i].URL) != "" {
			next = toc[i].URL
		}
	}

	chapters := make([]serial.ChapterInput, totalCh)
	importCtx, cancelImport := context.WithCancel(ctx)
	defer cancelImport()
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	var fetchedMu sync.Mutex
	var progressMu sync.Mutex
	doneCount := 0
	var lastChapterEmit time.Time
	var totalRawBytes atomic.Int64

	var draftMu sync.Mutex
	var pendingDrafts []serial.ChapterInput
	flushDrafts := func(force bool) {
		draftMu.Lock()
		if !force && len(pendingDrafts) < 25 {
			draftMu.Unlock()
			return
		}
		batch := pendingDrafts
		pendingDrafts = nil
		draftMu.Unlock()
		if len(batch) > 0 {
			saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.Serial.SaveDraftChapterBatch(saveCtx, src.SourceID, bookURL, batch)
			saveCancel()
		}
	}

	jobs := make(chan chapterSlot)
	workers := min(s.importConcurrency(), totalCh)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("serial import worker panic: %v", rec)
						cancelImport()
					})
				}
			}()
			for sl := range jobs {
				if importCtx.Err() != nil {
					return
				}
				fromDraft := false
				text := ""
				if drafts != nil {
					if d, ok := drafts[sl.idx]; ok && strings.TrimSpace(d.Content) != "" && draftMatchesChapter(d, sl.ch) {
						text = d.Content
						fromDraft = true
					}
				}
				if text == "" && fetchedMap != nil {
					fetchedMu.Lock()
					if t, ok := fetchedMap[sl.ch.URL]; ok && strings.TrimSpace(t) != "" {
						text = t
						delete(fetchedMap, sl.ch.URL)
					}
					fetchedMu.Unlock()
				}
				if text == "" {
					t, cerr := s.fetchChapterWithRetry(importCtx, src, sl.ch.URL, nextURLs[sl.tocIdx], &info)
					if cerr != nil {
						if importCtx.Err() == nil {
							errOnce.Do(func() {
								firstErr = cerr
								cancelImport()
							})
						}
						return
					}
					text = t
				}
				if strings.TrimSpace(text) == "" {
					errOnce.Do(func() {
						firstErr = &legado.UpstreamProblem{
							Status: http.StatusBadGateway,
							Code:   legado.ErrEmptyChapterContent.Error(),
							Detail: "book source returned empty chapter content",
						}
						cancelImport()
					})
					return
				}
				if totalRawBytes.Add(int64(len(text))) > serial.MaxTotalChapterBytes {
					errOnce.Do(func() {
						firstErr = apperr.TooLarge("serial: total chapter content exceeds limit")
						cancelImport()
					})
					return
				}
				chIn := serial.ChapterInput{
					Index:   sl.idx,
					Title:   sl.ch.Title,
					URL:     sl.ch.URL,
					Content: text,
				}
				chapters[sl.idx] = chIn
				if !fromDraft {
					draftMu.Lock()
					pendingDrafts = append(pendingDrafts, chIn)
					shouldFlush := len(pendingDrafts) >= 25
					draftMu.Unlock()
					if shouldFlush {
						flushDrafts(false)
					}
				}
				progressMu.Lock()
				doneCount++
				done := doneCount
				shouldEmit := done == 1 || done == totalCh || done%5 == 0 || time.Since(lastChapterEmit) >= 200*time.Millisecond
				if shouldEmit {
					lastChapterEmit = time.Now()
				}
				progressMu.Unlock()
				if shouldEmit {
					notify("chapters", done, totalCh, sl.ch.Title)
				}
			}
		}()
	}
feedChapters:
	for _, sl := range slots {
		select {
		case jobs <- sl:
		case <-importCtx.Done():
			break feedChapters
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		flushDrafts(true)
		return nil, ctx.Err()
	}
	if firstErr != nil {
		flushDrafts(true)
		return nil, mapWorkerErr(firstErr)
	}

	covBytes, covMIME, covRejected := waitCover()
	rejected := append([]string(nil), metaRes.rejected...)
	if covRejected != "" {
		rejected = append(rejected, covRejected)
	}
	appliedFields := append([]string(nil), metaRes.appliedFields...)
	coverOK := len(covBytes) > 0
	if coverOK && !metaRes.useHintCover {
		metaRes.fieldSources[string(model.MetadataFieldCover)] = "discover:" + src.SourceID
	} else if coverOK && metaRes.useHintCover {
		metaRes.fieldSources[string(model.MetadataFieldCover)] = "hint"
	}
	notify("packaging", 0, totalCh, "正在打包并写入书库…")
	lastPackProgress := time.Now()
	onPackProgress := func(done, total int) {
		if total <= 0 {
			return
		}
		if done == total || time.Since(lastPackProgress) >= 400*time.Millisecond {
			lastPackProgress = time.Now()
			notify("packaging", done, total, fmt.Sprintf("正在打包并写入书库 (%d/%d)…", done, total))
		}
	}
	rules, _ := s.Legado.ListReplaceRules(ctx, true)
	var res serial.IngestResult
	if repairExisting != nil {
		rebuildRes, rerr := s.Serial.RebuildAllChaptersWithProgress(ctx, repairExisting.WorkID, chapters, rules, src.BookSourceURL, onPackProgress)
		if rerr != nil {
			err = rerr
		} else {
			res, err = s.Serial.EnsureSerialUserProjection(ctx, repairExisting, userID, shelf)
			res.OldHash = rebuildRes.OldHash
			res.AddedCount = rebuildRes.AddedCount
		}
	} else {
		res, err = s.Serial.IngestBook(ctx, serial.IngestInput{
			UserID:       userID,
			Shelf:        shelf,
			SourceID:     src.SourceID,
			SourceScope:  src.BookSourceURL,
			BookURL:      bookURL,
			TocURL:       tocURL,
			Title:        metaRes.effectiveTitle,
			Author:       strings.Join(metaRes.meta.Authors, ", "),
			AuthorList:   metaRes.meta.Authors,
			Description:  metaRes.meta.Description,
			Language:     metaRes.meta.Language,
			Publisher:    metaRes.meta.Publisher,
			Published:    metaRes.meta.Published,
			ISBN:         metaRes.meta.ISBN,
			Webnovel:     metaRes.meta.Webnovel,
			SeedSource:   metaRes.seedSource,
			FieldSources: metaRes.fieldSources,
			Tags:         metaRes.meta.Tags,
			CoverBytes:   covBytes,
			CoverMIME:    covMIME,
			Format:       format,
			Chapters:     chapters,
			ReplaceRules: rules,
			OnProgress:   onPackProgress,
		})
	}
	if err != nil {
		flushDrafts(true)
		return nil, err
	}
	_ = s.Serial.DeleteDraftChapters(ctx, src.SourceID, bookURL)
	out := map[string]any{
		"workId":       res.WorkID,
		"hash":         res.Hash,
		"oldHash":      res.OldHash,
		"metaHash":     res.MetaHash,
		"format":       res.Format,
		"chapterCount": res.ChapterCount,
		"addedCount":   res.AddedCount,
		"isSerial":     res.IsSerial,
	}
	return s.attachBookAndMetaApplied(ctx, userID, out, metaRes.appliedSource, appliedFields, coverOK, rejected), nil
}

// downloadProgressReader reports throttled byte progress while an upstream body is spooled.
type downloadProgressReader struct {
	r      io.Reader
	read   int64
	total  int64
	next   int64
	notify importProgressFunc
}

const downloadProgressStepBytes = int64(256 << 10)

func (d *downloadProgressReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if n > 0 {
		d.read += int64(n)
		if d.read >= d.next {
			if d.notify != nil {
				d.notify("download", int(d.read), int(d.total), "正在下载文件…")
			}
			step := downloadProgressStepBytes
			if d.total > 0 {
				step = max(step, d.total/20)
			}
			d.next = d.read + step
		}
	}
	return n, err
}

func (s *Server) importFileSourceBook(ctx context.Context, userID string, src *legado.BookSource, info legado.BookInfo, shelf string, metaRes resolvedImportMetadata, waitCover func() ([]byte, string, string), onProgress importProgressFunc) (map[string]any, error) {
	if len(info.DownloadURLs) == 0 {
		return nil, apperr.New(http.StatusBadGateway, "download_url_missing", "file source did not return downloadUrls")
	}
	hdrs := map[string]string{}
	if strings.TrimSpace(src.Header) != "" {
		_ = json.Unmarshal([]byte(src.Header), &hdrs)
	}
	fetcher := s.importFetcher()
	// Trusted guard only for an IsTrusted source downloading from its own
	// origin (F-03); untrusted sources always use the untrusted guard.
	trustedOrigin := ""
	if src.IsTrusted {
		trustedOrigin = src.BookSourceURL
	}
	var (
		resp     *importFetchResponse
		tmp      string
		spoolSHA string
		dlErr    error
	)
	const maxFileImportMirrors = 8
	mirrors := info.DownloadURLs
	if len(mirrors) > maxFileImportMirrors {
		mirrors = mirrors[:maxFileImportMirrors]
	}
	for i, rawDL := range mirrors {
		dlURL := stripClientURLOptions(rawDL)
		if dlURL == "" {
			continue
		}
		if ctx.Err() != nil {
			dlErr = ctx.Err()
			break
		}
		r, err := fetcher.FetchBookStream(ctx, importFetchRequest{
			URL:                 dlURL,
			Headers:             hdrs,
			MaxBytes:            s.Cfg.MaxUpload,
			TrustedSourceOrigin: trustedOrigin,
			SourceOrigin:        src.BookSourceURL,
		})
		if err != nil {
			dlErr = err
			slog.WarnContext(ctx, "discover import: file download mirror failed",
				"source_id", src.SourceID, "mirror_idx", i, "url", dlURL, "err", err)
			continue
		}
		cl, _ := strconv.ParseInt(strings.TrimSpace(r.Header.Get("Content-Length")), 10, 64)
		if cl < 0 {
			cl = 0 // chunked/unknown length: emit real `current` with `total: 0`
		}
		prog := &downloadProgressReader{
			r:      r.Body,
			total:  cl,
			notify: onProgress,
		}
		if onProgress != nil {
			onProgress("download", 0, int(cl), "正在下载文件…")
		}
		spPath, shaHex, _, serr := s.Lib.SpoolWithDigest(&upstreamStreamReader{r: prog})
		r.Body.Close()
		if serr != nil {
			dlErr = mapImportSpoolError(serr, s.Cfg.MaxUpload)
			slog.WarnContext(ctx, "discover import: file spool mirror failed",
				"source_id", src.SourceID, "mirror_idx", i, "url", dlURL, "err", dlErr)
			continue
		}
		if onProgress != nil {
			onProgress("download", int(prog.read), int(cl), "正在下载文件…")
		}
		resp = r
		tmp = spPath
		spoolSHA = shaHex
		dlErr = nil
		break
	}
	if dlErr != nil || tmp == "" {
		if dlErr == nil {
			dlErr = apperr.New(http.StatusBadGateway, "download_url_missing", "all downloadUrls failed")
		}
		return nil, dlErr
	}
	defer os.Remove(tmp)

	displayName := strings.TrimSpace(info.Name)
	if displayName == "" {
		displayName = "book"
	}
	var filename string
	var head [128]byte
	if fh, oerr := os.Open(tmp); oerr == nil {
		n, _ := fh.Read(head[:])
		_ = fh.Close()
		if kind := packager.SniffArchiveKind(head[:n]); kind != "" {
			extractedPath := tmp + ".extracted"
			exRes, exErr := packager.ExtractSingleBookContext(ctx, tmp, kind, extractedPath, packager.ExtractOptions{
				MaxBytes:           s.Cfg.MaxUpload,
				TranscodeTXTToUTF8: true,
			})
			if exErr != nil {
				return nil, exErr
			}
			tmp = extractedPath
			spoolSHA = "" // archive SHA != extracted book SHA
			defer os.Remove(extractedPath)
			// The extracted entry name (never the archive's own name) decides the format.
			if base := path.Base(strings.TrimSpace(exRes.OriginalEntryName)); base != "" {
				if _, ok := library.FormatOf(base); ok {
					filename = base
				}
			}
			if filename == "" {
				filename = "book." + exRes.Format.Ext()
			}
		}
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(mediaType)
	// Never pass the book page URL as reqFilename: URLs are not filenames, and the request's
	// preferred format is meaningless for a file source.
	if filename == "" {
		if got, ferr := resolveImportFilename(resp.Header.Get("Content-Disposition"), "", resp.FinalURL, "", mediaType); ferr == nil {
			filename = got
		}
	}
	if filename == "" {
		if ext := extFromContentType(mediaType); ext != "" {
			filename = "book." + ext
		}
	}
	if filename == "" {
		if f, ok := library.DetectSpoolFormat(tmp); ok {
			filename = "book." + f.Ext()
		}
	}
	if filename == "" {
		return nil, apperr.Unsupported("cannot determine a supported book format for " + displayName)
	}
	covBytes, _, covRejected := waitCover()
	covExt := ""
	if len(covBytes) > 0 {
		covExt = library.SniffImage(covBytes)
	}
	rejected := append([]string(nil), metaRes.rejected...)
	if covRejected != "" {
		rejected = append(rejected, covRejected)
	}
	var seedMeta *library.Metadata
	if len(metaRes.appliedFields) > 0 || (metaRes.meta != nil && metaRes.meta.Webnovel != nil) {
		seedMeta = metaRes.meta
	}
	book, _, err := s.Lib.IngestSpooledFileWithDigest(ctx, tmp, filename, spoolSHA, library.IngestOptions{
		AddedBy:      userID,
		Shelf:        shelf,
		SeedMetadata: seedMeta,
		SeedSource:   metaRes.seedSource,
		SeedCover:    covBytes,
		SeedCoverExt: covExt,
	})
	if err != nil {
		return nil, err
	}
	wid := ""
	if book.WorkId != nil {
		wid = *book.WorkId
	}
	out := map[string]any{
		"workId":       wid,
		"hash":         book.Hash,
		"format":       string(book.Format),
		"chapterCount": 0,
		"isSerial":     false,
	}
	return s.attachBookAndMetaApplied(ctx, userID, out, metaRes.appliedSource, metaRes.appliedFields, len(covBytes) > 0, rejected), nil
}

const serialWorkTotalTimeout = 30 * time.Minute

type serialTocSlot struct {
	origIdx int
	ch      legado.Chapter
}

// filterSerialTocSlots drops volume headers that carry no chapter URL while preserving the
// original TOC indices needed to compute each chapter's next-chapter URL.
func filterSerialTocSlots(toc []legado.Chapter) []serialTocSlot {
	slots := make([]serialTocSlot, 0, len(toc))
	for i, ch := range toc {
		if ch.IsVolume && strings.TrimSpace(ch.URL) == "" {
			continue
		}
		slots = append(slots, serialTocSlot{origIdx: i, ch: ch})
	}
	return slots
}

func (s *Server) fetchSerialChapters(ctx context.Context, src *legado.BookSource, bookCtx *legado.BookInfo, toc []legado.Chapter, slots []serialTocSlot, baseIdx int) ([]serial.ChapterInput, error) {
	if len(slots) == 0 {
		return nil, nil
	}
	nextURLs := make([]string, len(toc))
	next := ""
	for i := len(toc) - 1; i >= 0; i-- {
		nextURLs[i] = next
		if !toc[i].IsVolume && strings.TrimSpace(toc[i].URL) != "" {
			next = toc[i].URL
		}
	}
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := make([]serial.ChapterInput, len(slots))
	var (
		firstErr error
		errOnce  sync.Once
		wg       sync.WaitGroup
	)
	jobs := make(chan int)
	workers := min(s.importConcurrency(), len(slots))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("serial chapter worker panic: %v", rec)
						cancel()
					})
				}
			}()
			for idx := range jobs {
				if fetchCtx.Err() != nil {
					return
				}
				sl := slots[idx]
				nextURL := nextURLs[sl.origIdx]
				text, err := s.fetchChapterWithRetry(fetchCtx, src, sl.ch.URL, nextURL, bookCtx)
				if err != nil {
					if fetchCtx.Err() == nil {
						errOnce.Do(func() {
							firstErr = err
							cancel()
						})
					}
					return
				}
				out[idx] = serial.ChapterInput{
					Index:   baseIdx + idx,
					Title:   sl.ch.Title,
					URL:     sl.ch.URL,
					Content: text,
				}
			}
		}()
	}
feed:
	for i := range slots {
		select {
		case jobs <- i:
		case <-fetchCtx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func mapSerialFetchErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apperr.New(http.StatusGatewayTimeout, "timeout", "serial chapter fetch timed out")
	}
	if errors.Is(err, context.Canceled) {
		return apperr.New(http.StatusRequestTimeout, "canceled", "serial chapter fetch canceled")
	}
	return mapWorkerErr(err)
}

func (s *Server) CheckSerialWorkUpdate(ctx context.Context, r api.CheckSerialWorkUpdateRequestObject) (api.CheckSerialWorkUpdateResponseObject, error) {
	userID := currentUser(ctx).ID
	key := "serial-check\x00" + strings.TrimSpace(r.WorkId)
	val, _, err := runDeduped(rc(ctx), key, serialWorkTotalTimeout, nil, func(leaderCtx context.Context) (any, error) {
		release, aerr := s.acquireLongTask(leaderCtx, userID, longTaskWeightSerial)
		if aerr != nil {
			return nil, aerr
		}
		defer release()
		return s.checkSerialWorkUpdateInner(leaderCtx, ctx, r)
	})
	if err != nil {
		return nil, err
	}
	res, _ := val.(api.CheckSerialWorkUpdateResponseObject)
	return res, nil
}

func (s *Server) checkSerialWorkUpdateInner(leaderCtx, ctx context.Context, r api.CheckSerialWorkUpdateRequestObject) (api.CheckSerialWorkUpdateResponseObject, error) {
	rctx := leaderCtx
	workID := strings.TrimSpace(r.WorkId)
	releaseOp, opErr := acquireUserOp(currentUser(ctx).ID, currentUser(ctx).IsAdmin, "serial-check-update", workID, time.Minute, 1)
	if opErr != nil {
		return nil, opErr
	}
	defer releaseOp()
	if s.Legado == nil || s.Worker == nil || s.Serial == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "serial updater not initialized")
	}
	var workType, sourceID, bookURL, tocURL string
	var existingCount int
	err := s.Store.R.QueryRowContext(rctx, `
SELECT w.work_type, s.source_id, s.book_url, s.toc_url, s.chapter_count
FROM serial_sources s
JOIN works w ON w.id = s.work_id
WHERE s.work_id = ?`, workID).Scan(&workType, &sourceID, &bookURL, &tocURL, &existingCount)
	if err != nil {
		return nil, apperr.NotFound("work is not an EPUB3 serial or audiobook")
	}
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, apperr.NotFound("bound book source not found")
	}
	opCtx, opCancel := context.WithTimeout(rctx, serialWorkTotalTimeout)
	defer opCancel()
	bookCtx := &legado.BookInfo{BookURL: bookURL, TocURL: tocURL}
	toc, err := s.Worker.Toc(opCtx, src, tocURL, bookCtx)
	if err != nil {
		return nil, mapSerialFetchErr(err)
	}
	slots := filterSerialTocSlots(toc)
	if workType == string(model.WorkTypeAudiobook) || src.BookSourceType == legado.SourceTypeAudio {
		if len(slots) == 0 {
			return nil, apperr.New(http.StatusBadGateway, "toc_empty", "audio source returned empty chapter list")
		}
		chapters := make([]legado.Chapter, len(slots))
		for i, sl := range slots {
			ch := sl.ch
			ch.Index = i
			chapters[i] = ch
		}
		upd, uerr := s.Serial.UpdateAudiobookTOC(opCtx, workID, chapters, src.SourceID, bookURL, tocURL)
		if uerr != nil {
			return nil, uerr
		}
		return jsonDiscoverResp(http.StatusOK, map[string]any{
			"workId":       upd.WorkID,
			"updated":      upd.Updated,
			"hash":         upd.BookHash,
			"bookHash":     upd.BookHash,
			"metaHash":     upd.MetaHash,
			"chapterCount": upd.NewChapters,
			"addedCount":   max(0, upd.NewChapters-upd.OldChapters),
			"oldChapters":  upd.OldChapters,
			"newChapters":  upd.NewChapters,
			"isSerial":     false,
		}), nil
	}
	if len(slots) <= existingCount {
		return jsonDiscoverResp(http.StatusOK, map[string]any{"workId": workID, "updated": false, "chapterCount": existingCount, "addedCount": 0}), nil
	}
	newChs, err := s.fetchSerialChapters(opCtx, src, bookCtx, toc, slots[existingCount:], existingCount)
	if err != nil {
		return nil, mapSerialFetchErr(err)
	}
	if len(newChs) == 0 {
		return jsonDiscoverResp(http.StatusOK, map[string]any{"workId": workID, "updated": false, "chapterCount": existingCount, "addedCount": 0}), nil
	}
	rules, _ := s.Legado.ListReplaceRules(opCtx, true)
	res, err := s.Serial.AppendChapters(opCtx, workID, newChs, rules, src.BookSourceURL)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{
		"workId":       res.WorkID,
		"updated":      true,
		"hash":         res.Hash,
		"oldHash":      res.OldHash,
		"metaHash":     res.MetaHash,
		"chapterCount": res.ChapterCount,
		"addedCount":   res.AddedCount,
		"isSerial":     true,
	}), nil
}

func (s *Server) RescrapeSerialWork(ctx context.Context, r api.RescrapeSerialWorkRequestObject) (api.RescrapeSerialWorkResponseObject, error) {
	u := currentUser(ctx)
	if !u.IsAdmin {
		return nil, apperr.Forbidden("admin privileges required to rescrape a shared serial work")
	}
	userID := u.ID
	key := "serial-rescrape\x00" + strings.TrimSpace(r.WorkId)
	val, _, err := runDeduped(rc(ctx), key, serialWorkTotalTimeout, nil, func(leaderCtx context.Context) (any, error) {
		release, aerr := s.acquireLongTask(leaderCtx, userID, longTaskWeightSerial)
		if aerr != nil {
			return nil, aerr
		}
		defer release()
		return s.rescrapeSerialWorkInner(leaderCtx, ctx, r)
	})
	if err != nil {
		return nil, err
	}
	res, _ := val.(api.RescrapeSerialWorkResponseObject)
	return res, nil
}

func (s *Server) rescrapeSerialWorkInner(leaderCtx, ctx context.Context, r api.RescrapeSerialWorkRequestObject) (api.RescrapeSerialWorkResponseObject, error) {
	rctx := leaderCtx
	workID := strings.TrimSpace(r.WorkId)
	if !currentUser(ctx).IsAdmin {
		return nil, apperr.Forbidden("admin privileges required to rescrape a shared serial work")
	}
	var workType, sourceID, bookURL, tocURL string
	err := s.Store.R.QueryRowContext(rctx, `
SELECT w.work_type, s.source_id, s.book_url, s.toc_url
FROM serial_sources s
JOIN works w ON w.id = s.work_id
WHERE s.work_id = ?`, workID).Scan(&workType, &sourceID, &bookURL, &tocURL)
	if err != nil {
		return nil, apperr.NotFound("work is not an EPUB3 serial or audiobook")
	}
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, apperr.NotFound("bound book source not found")
	}
	if s.Worker == nil || s.Serial == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "serial updater not initialized")
	}
	opCtx, opCancel := context.WithTimeout(rctx, serialWorkTotalTimeout)
	defer opCancel()
	if workType == string(model.WorkTypeAudiobook) || src.BookSourceType == legado.SourceTypeAudio {
		info, ierr := s.Worker.BookInfo(opCtx, src, bookURL)
		if ierr != nil {
			return nil, mapSerialFetchErr(ierr)
		}
		if info.BookURL == "" {
			info.BookURL = bookURL
		}
		s.backfillBookInfo(opCtx, src, bookURL, &info)
		metaRes := resolveImportMetadata(src, bookURL, &info, nil, false)
		metaRes.meta.WorkType = model.WorkTypeAudiobook
		coverCh := s.startCoverFetchAsync(opCtx, src, metaRes, info.CoverURL)
		waitCover := func() ([]byte, string, string) {
			res := <-coverCh
			return res.data, res.mime, res.rejected
		}
		res, aerr := s.runDiscoverAudioImport(opCtx, currentUser(ctx).ID, src, bookURL, info, "", metaRes, waitCover, nil)
		if aerr != nil {
			return nil, aerr
		}
		return jsonDiscoverResp(http.StatusOK, res), nil
	}
	bookCtx := &legado.BookInfo{BookURL: bookURL, TocURL: tocURL}
	toc, err := s.Worker.Toc(opCtx, src, tocURL, bookCtx)
	if err != nil {
		return nil, mapSerialFetchErr(err)
	}
	slots := filterSerialTocSlots(toc)
	allChs, err := s.fetchSerialChapters(opCtx, src, bookCtx, toc, slots, 0)
	if err != nil {
		return nil, mapSerialFetchErr(err)
	}
	rules, _ := s.Legado.ListReplaceRules(opCtx, true)
	res, err := s.Serial.RebuildAllChapters(opCtx, workID, allChs, rules, src.BookSourceURL)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, res), nil
}

// ───────────────────────── Admin-Only Legado Management (OpenAPI bearerAuth:[admin]) ─────────────────────────

func (s *Server) ListLegadoSourcesSummary(ctx context.Context, r api.ListLegadoSourcesSummaryRequestObject) (api.ListLegadoSourcesSummaryResponseObject, error) {
	var filter, sortKey string
	if r.Params.Filter != nil {
		filter = string(*r.Params.Filter)
	}
	if r.Params.Sort != nil {
		sortKey = string(*r.Params.Sort)
	}
	desc := r.Params.Order != nil && string(*r.Params.Order) == "desc"
	page, err := s.Legado.ListSourcesSummary(rc(ctx), legado.SourceFilter{
		Limit:       derefInt(r.Params.Limit),
		Offset:      derefInt(r.Params.Offset),
		Query:       derefStr(r.Params.Q),
		EnabledOnly: derefBool(r.Params.EnabledOnly),
		SubID:       derefStr(r.Params.SubId),
		Group:       derefStr(r.Params.Group),
		Filter:      filter,
		Sort:        sortKey,
		Desc:        desc,
		SourceType:  derefIntPtr(r.Params.SourceType),
	})
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, page), nil
}

func (s *Server) ListLegadoSourceIDs(ctx context.Context, r api.ListLegadoSourceIDsRequestObject) (api.ListLegadoSourceIDsResponseObject, error) {
	var filter, sortKey string
	if r.Params.Filter != nil {
		filter = string(*r.Params.Filter)
	}
	if r.Params.Sort != nil {
		sortKey = string(*r.Params.Sort)
	}
	desc := r.Params.Order != nil && string(*r.Params.Order) == "desc"
	ids, total, err := s.Legado.ListSourceIDs(rc(ctx), legado.SourceFilter{
		Query:       derefStr(r.Params.Q),
		EnabledOnly: derefBool(r.Params.EnabledOnly),
		SubID:       derefStr(r.Params.SubId),
		Group:       derefStr(r.Params.Group),
		Filter:      filter,
		Sort:        sortKey,
		Desc:        desc,
		SourceType:  derefIntPtr(r.Params.SourceType),
	})
	if err != nil {
		if errors.Is(err, legado.ErrSourceIDListTooLarge) {
			return nil, apperr.New(http.StatusRequestEntityTooLarge, "too-many-sources", "matching sources exceed 100000; narrow the filter")
		}
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"ids": ids, "total": total}), nil
}

func (s *Server) GetLegadoSource(ctx context.Context, r api.GetLegadoSourceRequestObject) (api.GetLegadoSourceResponseObject, error) {
	src, err := s.Legado.GetSource(rc(ctx), r.SourceId)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	return jsonDiscoverResp(http.StatusOK, src), nil
}

func (s *Server) ListLegadoSources(ctx context.Context, _ api.ListLegadoSourcesRequestObject) (api.ListLegadoSourcesResponseObject, error) {
	items, err := s.Legado.ListSources(rc(ctx), false)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"items": items}), nil
}

func (s *Server) ExportLegadoSources(ctx context.Context, _ api.ExportLegadoSourcesRequestObject) (api.ExportLegadoSourcesResponseObject, error) {
	items, err := s.Legado.ListSources(rc(ctx), false)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, items, [2]string{"Content-Disposition", `attachment; filename="bookroom-legado-sources.json"`}), nil
}

func (s *Server) ImportLegadoSources(ctx context.Context, r api.ImportLegadoSourcesRequestObject) (api.ImportLegadoSourcesResponseObject, error) {
	if r.Body == nil || len(*r.Body) == 0 {
		return nil, apperr.BadRequest("invalid Legado BookSource JSON")
	}
	list, itemErrs, err := legado.ParseBookSourcesPartial([]byte(*r.Body))
	if err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	saved := make([]legado.BookSource, 0, len(list))
	if len(list) > 0 {
		committed, commitErrs, cerr := s.Legado.CommitSourceImport(rc(ctx), legado.SourceImportCommitOptions{Sources: list})
		if cerr != nil {
			return nil, apperr.BadRequest(truncateErrorDetail(cerr.Error(), 512))
		}
		for i := range commitErrs {
			if commitErrs[i].Index >= 0 && commitErrs[i].Index < len(list) {
				commitErrs[i].Index = list[commitErrs[i].Index].OrigIndex
			}
		}
		itemErrs = append(itemErrs, commitErrs...)
		saved = committed
		for _, out := range saved {
			s.kindsCache.delete(out.SourceID)
		}
	}
	resp := map[string]any{"items": saved, "imported": len(saved), "failed": len(itemErrs)}
	if len(itemErrs) > 0 {
		resp["errors"] = itemErrs
	}
	return jsonDiscoverResp(http.StatusCreated, resp), nil
}

func (s *Server) PatchLegadoSource(ctx context.Context, r api.PatchLegadoSourceRequestObject) (api.PatchLegadoSourceResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid patch body")
	}
	patch := legado.SourcePatch{
		Enabled:         r.Body.Enabled,
		EnabledExplore:  r.Body.EnabledExplore,
		CustomOrder:     r.Body.CustomOrder,
		BookSourceGroup: r.Body.BookSourceGroup,
		BookSourceName:  r.Body.BookSourceName,
	}
	updated, err := s.Legado.PatchSource(rc(ctx), r.SourceId, patch)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, apperr.NotFound("book source not found")
	}
	s.kindsCache.delete(r.SourceId)
	return jsonDiscoverResp(http.StatusOK, updated), nil
}

func (s *Server) DeleteLegadoSource(ctx context.Context, r api.DeleteLegadoSourceRequestObject) (api.DeleteLegadoSourceResponseObject, error) {
	if err := s.Legado.DeleteSource(rc(ctx), r.SourceId); err != nil {
		return nil, err
	}
	s.kindsCache.delete(r.SourceId)
	return jsonDiscoverResp(http.StatusNoContent, nil), nil
}

func (s *Server) TestLegadoSource(ctx context.Context, r api.TestLegadoSourceRequestObject) (api.TestLegadoSourceResponseObject, error) {
	rctx := rc(ctx)
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	src, err := s.Legado.GetSource(rctx, r.SourceId)
	if err != nil || src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	q := "三体"
	if r.Body != nil && derefStr(r.Body.Query) != "" {
		q = derefStr(r.Body.Query)
	}
	start := time.Now()
	sctx, scancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	hits, err := s.Worker.Search(sctx, src, q, 1)
	scancel()
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	_ = s.Legado.UpdateRespondTime(rctx, src.SourceID, elapsed)
	return jsonDiscoverResp(http.StatusOK, map[string]any{
		"ok":        true,
		"sourceId":  src.SourceID,
		"latencyMs": elapsed,
		"hitsCount": len(hits),
		"sample":    hits[:min(5, len(hits))],
	}), nil
}

func (s *Server) GetLegadoLoginUI(ctx context.Context, r api.GetLegadoLoginUIRequestObject) (api.GetLegadoLoginUIResponseObject, error) {
	rctx := rc(ctx)
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	src, err := s.Legado.GetSource(rctx, r.SourceId)
	if err != nil || src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	uictx, uicancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	res, err := s.Worker.LoginUI(uictx, src)
	uicancel()
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	return jsonDiscoverResp(http.StatusOK, res), nil
}

func (s *Server) RunLegadoLoginAction(ctx context.Context, r api.RunLegadoLoginActionRequestObject) (api.RunLegadoLoginActionResponseObject, error) {
	rctx := rc(ctx)
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	src, err := s.Legado.GetSource(rctx, r.SourceId)
	if err != nil || src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid json body")
	}
	var infoMap map[string]string
	if r.Body.InfoMap != nil {
		infoMap = *r.Body.InfoMap
	}
	action, err := s.resolveAllowedLoginAction(rctx, src, r.Body.ActionIndex, derefStr(r.Body.Action))
	if err != nil {
		return nil, err
	}
	actx, acancel := context.WithTimeout(rctx, discoverSingleCallTimeout)
	res, err := s.Worker.RunLoginAction(actx, src, infoMap, action)
	acancel()
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	// State changes (cookies/variables additions and deletions) are already persisted transactionally
	// via Supervisor's OnStateChange delta callback; avoid overwriting with a full snapshot.
	s.kindsCache.delete(src.SourceID)
	return jsonDiscoverResp(http.StatusOK, map[string]any{"ok": true, "message": sanitizeLoginActionMessage(res.Message)}), nil
}

func (s *Server) resolveAllowedLoginAction(ctx context.Context, src *legado.BookSource, actionIndex *int, rawAction string) (string, error) {
	reqAction := strings.TrimSpace(rawAction)
	if actionIndex == nil && reqAction == "" {
		return "", nil
	}
	rows, err := s.loadDeclaredLoginUIRows(ctx, src)
	if err != nil {
		return "", err
	}
	if actionIndex != nil {
		idx := *actionIndex
		if idx < 0 || idx >= len(rows) {
			return "", apperr.BadRequest("invalid loginUi actionIndex")
		}
		row := rows[idx]
		if !strings.EqualFold(strings.TrimSpace(row.Type), "button") || strings.TrimSpace(row.Action) == "" {
			return "", apperr.BadRequest("selected loginUi row is not an executable button")
		}
		return strings.TrimSpace(row.Action), nil
	}
	for _, row := range rows {
		if strings.EqualFold(strings.TrimSpace(row.Type), "button") && strings.TrimSpace(row.Action) == reqAction {
			return reqAction, nil
		}
	}
	return "", apperr.BadRequest("login action is not declared in source loginUi")
}

func (s *Server) loadDeclaredLoginUIRows(ctx context.Context, src *legado.BookSource) ([]legado.RowUI, error) {
	rawUI := strings.TrimSpace(src.LoginUI)
	if rawUI != "" && strings.HasPrefix(rawUI, "[") {
		var rows []legado.RowUI
		if err := json.Unmarshal([]byte(rawUI), &rows); err == nil {
			return rows, nil
		}
	}
	if rawUI == "" && !strings.Contains(src.MainJS, "loginUi") {
		return nil, nil
	}
	uictx, uicancel := context.WithTimeout(ctx, discoverSingleCallTimeout)
	defer uicancel()
	uiRes, err := s.Worker.LoginUI(uictx, src)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	return uiRes.Rows, nil
}

func sanitizeLoginActionMessage(msg string) string {
	s := strings.TrimSpace(msg)
	if s == "" {
		return ""
	}
	s = importDetailURLRe.ReplaceAllStringFunc(s, func(m string) string {
		trimmed := strings.TrimRight(m, ".,);:")
		suffix := m[len(trimmed):]
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return "[redacted-url]" + suffix
		}
		host := netutil.NormalizeHost(u.Hostname())
		isInternal := host == "localhost" || strings.HasSuffix(host, ".localhost") ||
			strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
			strings.HasSuffix(host, ".lan") || !strings.Contains(host, ".")
		if addr, err := netip.ParseAddr(host); err == nil {
			addr = addr.Unmap()
			isInternal = addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified()
		}
		if isInternal {
			return "[redacted-url]" + suffix
		}
		return netutil.SanitizeURL(trimmed) + suffix
	})
	s = strings.Join(strings.Fields(s), " ")
	const maxMsgBytes = 500
	if len(s) > maxMsgBytes {
		cut := maxMsgBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimSpace(s[:cut])
	}
	return s
}

func sseErrorCode(ae *apperr.Error) string {
	if ae == nil {
		return "import_error"
	}
	raw := strings.TrimSpace(ae.Code)
	if raw == "" || strings.Contains(raw, "-") || api.ProblemCode(raw).Valid() {
		return string(problemCode(ae))
	}
	switch raw {
	case "upstream", "internal", "unavailable", "gone", "legado_unavailable":
		return string(problemCode(ae))
	}
	return raw
}

func draftMatchesChapter(d serial.ChapterInput, ch legado.Chapter) bool {
	if strings.TrimSpace(ch.URL) != "" {
		return d.URL == ch.URL
	}
	return strings.TrimSpace(d.URL) == "" && normalizeDraftTitle(d.Title) == normalizeDraftTitle(ch.Title)
}

func normalizeDraftTitle(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(title)), " "))
}

var (
	chapterTitleTagRe = regexp.MustCompile(`(?is)<h1\b[^>]*class="chapter-title"[^>]*>.*?</h1>`)
	htmlTagRe         = regexp.MustCompile(`<[^>]*>`)
)

func chapterXHTMLHasBodyText(plain []byte) bool {
	if len(bytes.TrimSpace(plain)) == 0 {
		return false
	}
	lower := bytes.ToLower(plain)
	body := plain
	if start := bytes.Index(lower, []byte("<body")); start >= 0 {
		rest := plain[start:]
		gt := bytes.IndexByte(rest, '>')
		if gt < 0 {
			return false
		}
		rest = rest[gt+1:]
		if end := bytes.Index(bytes.ToLower(rest), []byte("</body>")); end >= 0 {
			rest = rest[:end]
		}
		body = rest
	}
	body = chapterTitleTagRe.ReplaceAll(body, nil)
	text := html.UnescapeString(htmlTagRe.ReplaceAllString(string(body), ""))
	text = strings.Trim(text, " \t\r\n\f\u00a0\u3000")
	return text != ""
}

func (s *Server) serialChaptersHealthy(ctx context.Context, workID string, wantCount int) bool {
	if s.Store == nil || workID == "" {
		return false
	}
	rows, err := s.Store.R.QueryContext(ctx, `
SELECT clean_xhtml
FROM serial_chapters
WHERE work_id = ?`, workID)
	if err != nil {
		return false
	}
	defer rows.Close()
	healthy := 0
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return false
		}
		if len(blob) == 0 {
			return false
		}
		plain, derr := serial.DecompressChapterPayload(blob)
		if derr != nil || !chapterXHTMLHasBodyText(plain) {
			return false
		}
		healthy++
	}
	if err := rows.Err(); err != nil {
		return false
	}
	return healthy >= wantCount
}

func (s *Server) ListLegadoRuleSubs(ctx context.Context, _ api.ListLegadoRuleSubsRequestObject) (api.ListLegadoRuleSubsResponseObject, error) {
	items, err := s.Legado.ListRuleSubs(rc(ctx))
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"items": items}), nil
}

func (s *Server) UpsertLegadoRuleSub(ctx context.Context, r api.UpsertLegadoRuleSubRequestObject) (api.UpsertLegadoRuleSubResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid RuleSub JSON")
	}
	b := r.Body
	sub := legado.RuleSub{
		ID:        derefStr(b.Id),
		Name:      derefStr(b.Name),
		URL:       strings.TrimSpace(b.Url),
		JS:        derefStr(b.Js),
		ShowRule:  derefStr(b.ShowRule),
		SourceURL: derefStr(b.SourceUrl),
	}
	if b.Type != nil {
		sub.Type = *b.Type
	}
	if b.CustomOrder != nil {
		sub.CustomOrder = *b.CustomOrder
	}
	if b.AutoUpdate != nil {
		sub.AutoUpdate = *b.AutoUpdate
	}
	if b.Update != nil {
		sub.Update = *b.Update
	}
	if b.UpdateInterval != nil {
		sub.UpdateInterval = *b.UpdateInterval
	}
	if b.SilentUpdate != nil {
		sub.SilentUpdate = *b.SilentUpdate
	}
	if b.IsTrusted != nil {
		sub.IsTrusted = *b.IsTrusted
	}
	// Omitted isTrusted defaults to false: trust is never auto-granted merely
	// because the feed URL sits on a trusted host (F-24).
	if b.DefaultEnabled != nil {
		v := *b.DefaultEnabled
		sub.DefaultEnabled = &v
	}
	saved, err := s.Legado.UpsertRuleSub(rc(ctx), sub)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusCreated, saved), nil
}

func (s *Server) RefreshLegadoRuleSub(ctx context.Context, r api.RefreshLegadoRuleSubRequestObject) (api.RefreshLegadoRuleSubResponseObject, error) {
	if s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized")
	}
	fctx, fcancel := context.WithTimeout(rc(ctx), discoverRuleSubRefreshTimeout)
	defer fcancel()
	res, err := s.Legado.RefreshRuleSubConditionalWithOptions(
		fctx,
		r.SubId,
		s.Worker.FetchRuleSubConditional,
		legado.RuleSubRefreshOptions{PruneRemoved: derefBool(r.Params.PruneRemoved)},
	)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	if !res.NotModified {
		s.kindsCache.clear()
	}
	payload := map[string]any{
		"subId":                r.SubId,
		"imported":             res.Imported,
		"updated":              res.Updated,
		"unchanged":            res.Unchanged,
		"duplicates":           res.Duplicates,
		"conflicts":            res.Conflicts,
		"pruned":               res.Pruned,
		"skipped":              res.Skipped,
		"notModified":          res.NotModified,
		"failed":               res.Failed,
		"orphanedEnabledCount": res.OrphanedEnabledCount,
	}
	if len(res.OrphanedEnabled) > 0 {
		payload["orphanedEnabled"] = res.OrphanedEnabled
	}
	if len(res.Errors) > 0 {
		payload["errors"] = res.Errors
	}
	return jsonDiscoverResp(http.StatusOK, payload), nil
}

func (s *Server) DeleteLegadoRuleSub(ctx context.Context, r api.DeleteLegadoRuleSubRequestObject) (api.DeleteLegadoRuleSubResponseObject, error) {
	if _, err := s.Legado.DeleteRuleSubWithOptions(rc(ctx), r.SubId, derefBool(r.Params.CleanupSources)); err != nil {
		return nil, err
	}
	s.kindsCache.clear()
	return jsonDiscoverResp(http.StatusNoContent, nil), nil
}

func (s *Server) ListLegadoReplaceRules(ctx context.Context, _ api.ListLegadoReplaceRulesRequestObject) (api.ListLegadoReplaceRulesResponseObject, error) {
	items, err := s.Legado.ListReplaceRules(rc(ctx), false)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{"items": items}), nil
}

func (s *Server) ExportLegadoReplaceRules(ctx context.Context, _ api.ExportLegadoReplaceRulesRequestObject) (api.ExportLegadoReplaceRulesResponseObject, error) {
	items, err := s.Legado.ListReplaceRules(rc(ctx), false)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, items, [2]string{"Content-Disposition", `attachment; filename="bookroom-replace-rules.json"`}), nil
}

func (s *Server) ImportLegadoReplaceRules(ctx context.Context, r api.ImportLegadoReplaceRulesRequestObject) (api.ImportLegadoReplaceRulesResponseObject, error) {
	if r.Body == nil || len(*r.Body) == 0 {
		return nil, apperr.BadRequest("invalid ReplaceRule JSON")
	}
	rules, itemErrs, err := legado.ParseReplaceRulesPartial([]byte(*r.Body))
	if err != nil {
		return nil, apperr.BadRequest(truncateErrorDetail(err.Error(), 512))
	}
	saved := make([]legado.ReplaceRule, 0, len(rules))
	for _, rl := range rules {
		out, uerr := s.Legado.UpsertReplaceRule(rc(ctx), rl)
		if uerr != nil {
			itemErrs = append(itemErrs, legado.BatchImportError{Index: rl.OrigIndex, Name: rl.Name, Error: uerr.Error()})
			continue
		}
		saved = append(saved, out)
	}
	resp := map[string]any{"items": saved, "imported": len(saved), "failed": len(itemErrs)}
	if len(itemErrs) > 0 {
		resp["errors"] = itemErrs
	}
	return jsonDiscoverResp(http.StatusCreated, resp), nil
}

func (s *Server) PatchLegadoReplaceRule(ctx context.Context, r api.PatchLegadoReplaceRuleRequestObject) (api.PatchLegadoReplaceRuleResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid ReplaceRule JSON")
	}
	b := r.Body
	rl := legado.ReplaceRule{
		ID:           r.RuleId,
		Name:         derefStr(b.Name),
		Group:        derefStr(b.Group),
		Pattern:      derefStr(b.Pattern),
		Replacement:  derefStr(b.Replacement),
		Scope:        derefStr(b.Scope),
		ExcludeScope: derefStr(b.ExcludeScope),
	}
	if b.ScopeTitle != nil {
		rl.ScopeTitle = *b.ScopeTitle
	}
	if b.ScopeContent != nil {
		rl.ScopeContent = *b.ScopeContent
	}
	if b.IsEnabled != nil {
		rl.IsEnabled = *b.IsEnabled
	}
	if b.IsRegex != nil {
		rl.IsRegex = *b.IsRegex
	}
	if b.TimeoutMillisecond != nil {
		rl.TimeoutMs = *b.TimeoutMillisecond
	}
	if b.Order != nil {
		rl.Order = *b.Order
	}
	saved, err := s.Legado.UpsertReplaceRule(rc(ctx), rl)
	if err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return jsonDiscoverResp(http.StatusOK, saved), nil
}

func (s *Server) DeleteLegadoReplaceRule(ctx context.Context, r api.DeleteLegadoReplaceRuleRequestObject) (api.DeleteLegadoReplaceRuleResponseObject, error) {
	if err := s.Legado.DeleteReplaceRule(rc(ctx), r.RuleId); err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusNoContent, nil), nil
}
