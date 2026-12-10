package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/netutil"
	"bookroom/internal/packager"
	"bookroom/internal/searchrank"
	"bookroom/internal/serial"
)

func (s *Server) registerDiscoverRoutes(r *gin.Engine) {
	// All Go API discover/legado endpoints strictly enforce Bearer JWT auth (NEVER cookies -> zero CSRF).
	g := r.Group("/api/v1", s.requireBearerOnly)
	{
		g.GET("/discover/catalog", s.handleDiscoverCatalog)
		g.GET("/discover/books", s.handleDiscoverBooks)
		g.GET("/discover/search", s.handleDiscoverSearchSSE)
		g.GET("/discover/cover", s.handleDiscoverCover)
		g.POST("/discover/import", s.handleDiscoverImport)
		g.POST("/works/:workId/check-update", s.handleSerialCheckUpdate)
		g.POST("/works/:workId/rescrape", s.handleSerialRescrape)

		g.GET("/legado/sources", s.handleLegadoListSources)
		g.GET("/legado/sources/export", s.handleLegadoExportSources)
		g.POST("/legado/sources", s.handleLegadoImportSources)
		g.PATCH("/legado/sources/:sourceId", s.handleLegadoPatchSource)
		g.DELETE("/legado/sources/:sourceId", s.handleLegadoDeleteSource)
		g.POST("/legado/sources/:sourceId/test", s.handleLegadoTestSource)
		g.GET("/legado/sources/:sourceId/login-ui", s.handleLegadoGetLoginUI)
		g.POST("/legado/sources/:sourceId/login-action", s.handleLegadoRunLoginAction)

		g.GET("/legado/rule-subs", s.handleLegadoListRuleSubs)
		g.POST("/legado/rule-subs", s.handleLegadoUpsertRuleSub)
		g.POST("/legado/rule-subs/:subId/refresh", s.handleLegadoRefreshRuleSub)
		g.DELETE("/legado/rule-subs/:subId", s.handleLegadoDeleteRuleSub)

		g.GET("/legado/replace-rules", s.handleLegadoListReplaceRules)
		g.GET("/legado/replace-rules/export", s.handleLegadoExportReplaceRules)
		g.POST("/legado/replace-rules", s.handleLegadoImportReplaceRules)
		g.PATCH("/legado/replace-rules/:ruleId", s.handleLegadoPatchReplaceRule)
		g.DELETE("/legado/replace-rules/:ruleId", s.handleLegadoDeleteReplaceRule)
	}
}

// requireBearerOnly authenticates exclusively via Authorization: Bearer <jwt>.
// Hard security invariant (§3.1): Go API NEVER accepts Cookie auth to prevent CSRF.
func (s *Server) requireBearerOnly(c *gin.Context) {
	hdr := c.GetHeader("Authorization")
	tok, ok := strings.CutPrefix(hdr, "Bearer ")
	if !ok {
		tok, ok = strings.CutPrefix(hdr, "bearer ")
	}
	tok = strings.TrimSpace(tok)
	if !ok || tok == "" {
		s.renderError(c, apperr.Unauthorized("Not authenticated"))
		c.Abort()
		return
	}
	u, err := s.Auth.VerifyAccess(c.Request.Context(), tok)
	if err != nil {
		s.renderError(c, err)
		c.Abort()
		return
	}
	c.Set(userKey, u)
	c.Next()
}

type discoverSourceDTO struct {
	ID             string               `json:"id"`
	Name           string               `json:"name"`
	Group          string               `json:"group"`
	SourceType     int                  `json:"sourceType"`
	Builtin        bool                 `json:"builtin,omitempty"`
	EnabledExplore bool                 `json:"enabledExplore"`
	Kinds          []legado.ExploreKind `json:"kinds,omitempty"`
	ExploreScreen  string               `json:"exploreScreen,omitempty"`
	HasLoginUI     bool                 `json:"hasLoginUi,omitempty"`
}

func (s *Server) handleDiscoverCatalog(c *gin.Context) {
	ctx := c.Request.Context()
	user := currentUser(c)

	// 1. Pinned built-in BookRoom Library source (reuses LibrarySourceID = "library").
	libKinds, _ := s.Lib.ExploreKinds(ctx, user.ID)
	convertedLibKinds := make([]legado.ExploreKind, 0, len(libKinds))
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
		convertedLibKinds = append(convertedLibKinds, legado.ExploreKind{
			Title: k.Title,
			URL:   k.Id,
			Type:  typ,
			Style: st,
		})
	}
	sources := []discoverSourceDTO{{
		ID:             library.LibrarySourceID,
		Name:           "BookRoom 书库",
		Group:          "本地书库",
		SourceType:     0,
		Builtin:        true,
		EnabledExplore: true,
		Kinds:          convertedLibKinds,
	}}

	// 2. Enabled Legado sources (including BookRoom-Search subscribed channels).
	if s.Legado != nil {
		list, err := s.Legado.ListSources(ctx, true)
		if err != nil {
			s.renderError(c, err)
			return
		}
		for _, src := range list {
			var kinds []legado.ExploreKind
			if src.EnabledExplore && strings.TrimSpace(src.ExploreURL) != "" && s.Worker != nil {
				kctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				kinds, _ = s.Worker.ExploreKinds(kctx, &src)
				cancel()
			}
			sources = append(sources, discoverSourceDTO{
				ID:             src.SourceID,
				Name:           src.BookSourceName,
				Group:          src.BookSourceGroup,
				SourceType:     src.BookSourceType,
				EnabledExplore: src.EnabledExplore && len(kinds) > 0,
				Kinds:          kinds,
				ExploreScreen:  src.ExploreScreen,
				HasLoginUI:     strings.TrimSpace(src.LoginUI) != "" || strings.Contains(src.MainJS, "loginUi"),
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{"sources": sources})
}

func (s *Server) handleDiscoverBooks(c *gin.Context) {
	ctx := c.Request.Context()
	sourceID := strings.TrimSpace(c.Query("source"))
	if sourceID == "" {
		sourceID = strings.TrimSpace(c.Query("sourceId"))
	}
	if sourceID == "" {
		sourceID = library.LibrarySourceID
	}
	page, _ := strconv.Atoi(c.Query("page"))
	if page < 1 {
		page = 1
	}

	if sourceID == library.LibrarySourceID {
		lq := library.ListQuery{Limit: 30, Desc: true}
		if page > 1 {
			lq.Cursor = library.EncodeCursor((page - 1) * lq.Limit)
		}
		if kindID := strings.TrimSpace(c.Query("url")); kindID != "" {
			_ = library.DecodeExploreKindID(kindID, &lq, false)
		}
		bp, err := s.Lib.List(ctx, currentUser(c).ID, lq)
		if err != nil {
			s.renderError(c, err)
			return
		}
		items := make([]searchrank.MergedWork, 0, len(bp.Items))
		for _, b := range bp.Items {
			wid := ""
			if b.WorkId != nil {
				wid = *b.WorkId
			}
			isSer := s.Serial != nil && wid != "" && strings.EqualFold(string(b.Format), "EPUB") && s.Serial.IsSerialWork(ctx, wid)
			author := strings.Join(b.Authors, ", ")
			cov := ""
			if b.HasCover {
				cov = "/api/v1/books/" + b.Hash + "/cover"
			}
			items = append(items, searchrank.MergedWork{
				Key:       searchrank.WorkKey(b.Title, author),
				Name:      b.Title,
				Author:    author,
				Kind:      strings.Join(b.Tags, ","),
				CoverURL:  cov,
				InLibrary: true,
				BookHash:  b.Hash,
				WorkID:    wid,
				Format:    string(b.Format),
				IsSerial:  isSer,
				Origins: []searchrank.OriginHit{{
					SourceID:   library.LibrarySourceID,
					SourceName: "BookRoom 书库",
					InLibrary:  true,
					BookHash:   b.Hash,
					WorkID:     wid,
				}},
			})
		}
		c.JSON(http.StatusOK, gin.H{"sourceId": sourceID, "page": page, "total": bp.Total, "hasMore": bp.NextCursor != nil, "items": items})
		return
	}

	if s.Legado == nil || s.Worker == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized"))
		return
	}
	src, err := s.Legado.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	exploreURL := strings.TrimSpace(c.Query("url"))
	if exploreURL == "" {
		s.renderError(c, apperr.BadRequest("url query parameter is required"))
		return
	}
	hits, err := s.Worker.Explore(ctx, src, exploreURL, page)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	items := make([]searchrank.MergedWork, 0, len(hits))
	for _, h := range hits {
		items = append(items, searchrank.MergedWork{
			Key:         searchrank.WorkKey(h.Name, h.Author),
			Name:        h.Name,
			Author:      h.Author,
			Kind:        h.Kind,
			Intro:       h.Intro,
			CoverURL:    h.CoverURL,
			WordCount:   h.WordCount,
			LastChapter: h.LastChapter,
			Origins: []searchrank.OriginHit{{
				SourceID:    src.SourceID,
				SourceName:  src.BookSourceName,
				BookURL:     h.BookURL,
				Kind:        h.Kind,
				LastChapter: h.LastChapter,
				CoverURL:    h.CoverURL,
			}},
		})
	}
	c.JSON(http.StatusOK, gin.H{"sourceId": sourceID, "page": page, "hasMore": len(items) > 0, "items": items})
}

func (s *Server) handleDiscoverSearchSSE(c *gin.Context) {
	ctx := c.Request.Context()
	q := strings.TrimSpace(c.Query("q"))
	if q == "" {
		s.renderError(c, apperr.BadRequest("q query parameter is required"))
		return
	}
	precision := c.Query("precision") == "1" || strings.EqualFold(c.Query("precision"), "true")
	scope := strings.TrimSpace(c.Query("scope"))

	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	var writeMu sync.Mutex
	sendEvent := func(event string, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, raw)
		c.Writer.Flush()
	}

	var (
		candMu     sync.Mutex
		candidates []searchrank.Candidate
	)

	// 1. Instant local library hits (<20ms).
	if scope == "" || scope == library.LibrarySourceID {
		bp, err := s.Lib.List(ctx, currentUser(c).ID, library.ListQuery{Q: q, Limit: 50, Desc: true})
		if err == nil {
			for _, b := range bp.Items {
				wid := ""
				if b.WorkId != nil {
					wid = *b.WorkId
				}
				cov := ""
				if b.HasCover {
					cov = "/api/v1/books/" + b.Hash + "/cover"
				}
				candidates = append(candidates, searchrank.Candidate{
					Name:       b.Title,
					Author:     strings.Join(b.Authors, ", "),
					Kind:       strings.Join(b.Tags, ","),
					CoverURL:   cov,
					SourceID:   library.LibrarySourceID,
					SourceName: "BookRoom 书库",
					InLibrary:  true,
					BookHash:   b.Hash,
					WorkID:     wid,
					Format:     string(b.Format),
					IsSerial:   s.Serial != nil && wid != "" && strings.EqualFold(string(b.Format), "EPUB") && s.Serial.IsSerialWork(ctx, wid),
				})
			}
			sendEvent("results", gin.H{
				"sourceId": library.LibrarySourceID,
				"items":    searchrank.MergeAndRank(q, precision, candidates),
			})
		}
	}

	// 2. Concurrent fan-out across enabled Legado sources via legado-worker.
	var extSources []legado.BookSource
	if s.Legado != nil && s.Worker != nil && scope != library.LibrarySourceID {
		all, err := s.Legado.ListSources(ctx, true)
		if err == nil {
			for _, src := range all {
				if scope != "" && src.SourceID != scope && !strings.EqualFold(src.BookSourceGroup, scope) {
					continue
				}
				extSources = append(extSources, src)
			}
		}
	}

	total := len(extSources)
	searched := 0
	sendEvent("progress", gin.H{"searched": 0, "total": total})

	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, src := range extSources {
		wg.Add(1)
		go func(source legado.BookSource) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			hits, err := s.Worker.Search(sctx, &source, q, 1)
			cancel()

			candMu.Lock()
			searched++
			curSearched := searched
			if err == nil && len(hits) > 0 {
				for _, h := range hits {
					candidates = append(candidates, searchrank.Candidate{
						Name:        h.Name,
						Author:      h.Author,
						Kind:        h.Kind,
						Intro:       h.Intro,
						CoverURL:    h.CoverURL,
						WordCount:   h.WordCount,
						LastChapter: h.LastChapter,
						SourceID:    source.SourceID,
						SourceName:  source.BookSourceName,
						BookURL:     h.BookURL,
					})
				}
			}
			merged := searchrank.MergeAndRank(q, precision, candidates)
			candMu.Unlock()

			if err != nil {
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
				}
				sendEvent("source_error", gin.H{
					"sourceId":    source.SourceID,
					"sourceName":  source.BookSourceName,
					"code":        code,
					"detail":      detail,
					"remediation": remediation,
				})
			} else if len(hits) > 0 {
				sendEvent("results", gin.H{"sourceId": source.SourceID, "items": merged})
			}
			sendEvent("progress", gin.H{"searched": curSearched, "total": total})
		}(src)
	}
	wg.Wait()
	sendEvent("done", gin.H{"total": total})
}

func (s *Server) handleDiscoverCover(c *gin.Context) {
	ctx := c.Request.Context()
	sourceID := strings.TrimSpace(c.Query("source"))
	if sourceID == "" {
		sourceID = strings.TrimSpace(c.Query("sourceId"))
	}
	rawURL := strings.TrimSpace(c.Query("url"))
	if sourceID == "" || rawURL == "" {
		s.renderError(c, apperr.BadRequest("source and url query parameters are required"))
		return
	}
	if s.Legado == nil || s.Worker == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized"))
		return
	}
	src, err := s.Legado.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	cov, err := s.Worker.FetchCover(ctx, src, rawURL)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	c.Header("Cross-Origin-Resource-Policy", "same-origin")
	c.Header("Cache-Control", "private, max-age=3600")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, cov.ContentType, cov.Data)
}

func (s *Server) handleDiscoverImport(c *gin.Context) {
	ctx := c.Request.Context()
	if s.Legado == nil || s.Worker == nil || s.Serial == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "discover import not initialized"))
		return
	}
	var body struct {
		SourceID string `json:"sourceId"`
		BookURL  string `json:"bookUrl"`
		Format   string `json:"format"` // "epub" (default) or "txt" (one-shot static snapshot)
		Shelf    string `json:"shelf"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		s.renderError(c, apperr.BadRequest("invalid json body"))
		return
	}
	src, err := s.Legado.GetSource(ctx, body.SourceID)
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	info, err := s.Worker.BookInfo(ctx, src, body.BookURL)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}

	var covBytes []byte
	var covMIME string
	if info.CoverURL != "" {
		if cov, cerr := s.Worker.FetchCover(ctx, src, info.CoverURL); cerr == nil {
			covBytes = cov.Data
			covMIME = cov.ContentType
		}
	}
	var tags []string
	if info.Kind != "" {
		for _, t := range strings.Split(info.Kind, ",") {
			if tr := strings.TrimSpace(t); tr != "" {
				tags = append(tags, tr)
			}
		}
	}

	// File-type source (bookSourceType = 3) or explicit downloadUrls: stream directly & unwrap ZIP/RAR/7z if archive.
	if src.BookSourceType == legado.SourceTypeFile || len(info.DownloadURLs) > 0 {
		s.importFileSourceBook(c, src, info, body.Shelf, tags, covBytes, covMIME)
		return
	}

	// Chapter-type source (bookSourceType = 0): fetch TOC + chapters -> pack EPUB3 serial (or one-shot TXT snapshot).
	tocURL := info.TocURL
	if tocURL == "" {
		tocURL = body.BookURL
	}
	toc, err := s.Worker.Toc(ctx, src, tocURL)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	if len(toc) == 0 {
		s.renderError(c, apperr.New(http.StatusBadGateway, "toc_empty", "book source returned empty chapter list"))
		return
	}
	var fetchedMap map[string]string
	if strings.TrimSpace(src.MainJS) != "" && strings.Contains(src.MainJS, "getContentBatch") {
		fetchedMap, err = s.Worker.ChapterBatch(ctx, src, body.BookURL, toc)
		if err != nil {
			s.renderWorkerError(c, err)
			return
		}
	}
	chapters := make([]serial.ChapterInput, 0, len(toc))
	for i, ch := range toc {
		if ch.IsVolume && ch.URL == "" {
			continue
		}
		var text string
		if fetchedMap != nil && fetchedMap[ch.URL] != "" {
			text = fetchedMap[ch.URL]
		} else {
			nextURL := ""
			if i+1 < len(toc) {
				nextURL = toc[i+1].URL
			}
			var cerr error
			text, cerr = s.Worker.Chapter(ctx, src, ch.URL, nextURL)
			if cerr != nil {
				s.renderWorkerError(c, cerr)
				return
			}
		}
		chapters = append(chapters, serial.ChapterInput{
			Index:   len(chapters),
			Title:   ch.Title,
			URL:     ch.URL,
			Content: text,
		})
	}

	rules, _ := s.Legado.ListReplaceRules(ctx, true)
	res, err := s.Serial.IngestBook(ctx, serial.IngestInput{
		UserID:       currentUser(c).ID,
		Shelf:        body.Shelf,
		SourceID:     src.SourceID,
		SourceScope:  src.BookSourceURL,
		BookURL:      body.BookURL,
		TocURL:       tocURL,
		Title:        info.Name,
		Author:       info.Author,
		Description:  info.Intro,
		Tags:         tags,
		CoverBytes:   covBytes,
		CoverMIME:    covMIME,
		Format:       body.Format,
		Chapters:     chapters,
		ReplaceRules: rules,
	})
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusCreated, res)
}

func (s *Server) importFileSourceBook(c *gin.Context, src *legado.BookSource, info legado.BookInfo, shelf string, tags []string, covBytes []byte, covMIME string) {
	ctx := c.Request.Context()
	if len(info.DownloadURLs) == 0 {
		s.renderError(c, apperr.New(http.StatusBadGateway, "download_url_missing", "file source did not return downloadUrls"))
		return
	}
	dlURL := info.DownloadURLs[0]
	hdrs := map[string]string{}
	if strings.TrimSpace(src.Header) != "" {
		_ = json.Unmarshal([]byte(src.Header), &hdrs)
	}
	fetcher := s.importFetcher()
	if src.IsTrusted && s.Cfg != nil && len(s.Cfg.TrustedSourceHosts) > 0 {
		fetcher = NewImportFetcher(ImportFetchOptions{
			TrustedHosts:  s.Cfg.TrustedSourceHosts,
			HeaderTimeout: s.Cfg.ImportHeaderTimeout,
		})
	}
	resp, err := fetcher.FetchBookStream(ctx, importFetchRequest{
		URL:      dlURL,
		Headers:  hdrs,
		MaxBytes: s.Cfg.MaxUpload,
	})
	if err != nil {
		s.renderError(c, err)
		return
	}
	tmp, err := s.Lib.Spool(&upstreamStreamReader{r: resp.Body})
	resp.Body.Close()
	if err != nil {
		s.renderError(c, mapImportSpoolError(err, s.Cfg.MaxUpload))
		return
	}
	defer os.Remove(tmp)

	// Sniff archive header (ZIP / RAR / 7z) and unwrap automatically when applicable.
	var head [128]byte
	if fh, oerr := os.Open(tmp); oerr == nil {
		n, _ := fh.Read(head[:])
		_ = fh.Close()
		if kind := packager.SniffArchiveKind(head[:n]); kind != "" {
			extractedPath := tmp + ".extracted"
			exRes, exErr := packager.ExtractSingleBook(tmp, kind, extractedPath, packager.ExtractOptions{
				MaxBytes:           s.Cfg.MaxUpload,
				TranscodeTXTToUTF8: true,
			})
			if exErr != nil {
				s.renderError(c, exErr)
				return
			}
			tmp = extractedPath
			defer os.Remove(extractedPath)
			info.BookURL = exRes.OriginalEntryName
		}
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	filename, err := resolveImportFilename(resp.Header.Get("Content-Disposition"), info.BookURL, resp.FinalURL, "", strings.ToLower(mediaType))
	if err != nil {
		filename = info.Name + ".epub"
	}
	var seedMeta *library.Metadata
	if info.Name != "" || info.Author != "" || info.Intro != "" || len(tags) > 0 {
		var authors []string
		if strings.TrimSpace(info.Author) != "" {
			authors = []string{strings.TrimSpace(info.Author)}
		}
		seedMeta = &library.Metadata{
			Title:       strings.TrimSpace(info.Name),
			Authors:     authors,
			Description: strings.TrimSpace(info.Intro),
			Tags:        tags,
		}
	}
	covExt := ""
	if len(covBytes) > 0 {
		covExt = library.SniffImage(covBytes)
	}
	book, _, err := s.Lib.IngestSpooledFile(ctx, tmp, filename, library.IngestOptions{
		AddedBy:      currentUser(c).ID,
		Shelf:        shelf,
		SeedMetadata: seedMeta,
		SeedCover:    covBytes,
		SeedCoverExt: covExt,
	})
	if err != nil {
		s.renderError(c, err)
		return
	}
	wid := ""
	if book.WorkId != nil {
		wid = *book.WorkId
	}
	c.JSON(http.StatusCreated, gin.H{
		"workId":       wid,
		"hash":         book.Hash,
		"format":       string(book.Format),
		"chapterCount": 0,
		"isSerial":     false,
	})
}

func (s *Server) handleSerialCheckUpdate(c *gin.Context) {
	ctx := c.Request.Context()
	workID := strings.TrimSpace(c.Param("workId"))
	if s.Legado == nil || s.Worker == nil || s.Serial == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "serial updater not initialized"))
		return
	}
	var sourceID, tocURL string
	var existingCount int
	err := s.Store.R.QueryRowContext(ctx, `SELECT source_id, toc_url, chapter_count FROM serial_sources WHERE work_id = ?`, workID).Scan(&sourceID, &tocURL, &existingCount)
	if err != nil {
		s.renderError(c, apperr.NotFound("work is not an EPUB3 serial"))
		return
	}
	src, err := s.Legado.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("bound book source not found"))
		return
	}
	toc, err := s.Worker.Toc(ctx, src, tocURL)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	if len(toc) <= existingCount {
		c.JSON(http.StatusOK, gin.H{"workId": workID, "updated": false, "chapterCount": existingCount, "addedCount": 0})
		return
	}
	var newChs []serial.ChapterInput
	for i := existingCount; i < len(toc); i++ {
		nextURL := ""
		if i+1 < len(toc) {
			nextURL = toc[i+1].URL
		}
		text, cerr := s.Worker.Chapter(ctx, src, toc[i].URL, nextURL)
		if cerr != nil {
			s.renderWorkerError(c, cerr)
			return
		}
		newChs = append(newChs, serial.ChapterInput{
			Index:   i,
			Title:   toc[i].Title,
			URL:     toc[i].URL,
			Content: text,
		})
	}
	rules, _ := s.Legado.ListReplaceRules(ctx, true)
	res, err := s.Serial.AppendChapters(ctx, workID, newChs, rules, src.BookSourceURL)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"workId":       res.WorkID,
		"updated":      true,
		"hash":         res.Hash,
		"oldHash":      res.OldHash,
		"metaHash":     res.MetaHash,
		"chapterCount": res.ChapterCount,
		"addedCount":   res.AddedCount,
		"isSerial":     true,
	})
}

func (s *Server) handleSerialRescrape(c *gin.Context) {
	ctx := c.Request.Context()
	workID := strings.TrimSpace(c.Param("workId"))
	if s.Legado == nil || s.Worker == nil || s.Serial == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "serial updater not initialized"))
		return
	}
	var sourceID, tocURL string
	err := s.Store.R.QueryRowContext(ctx, `SELECT source_id, toc_url FROM serial_sources WHERE work_id = ?`, workID).Scan(&sourceID, &tocURL)
	if err != nil {
		s.renderError(c, apperr.NotFound("work is not an EPUB3 serial"))
		return
	}
	src, err := s.Legado.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("bound book source not found"))
		return
	}
	toc, err := s.Worker.Toc(ctx, src, tocURL)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	allChs := make([]serial.ChapterInput, 0, len(toc))
	for i, ch := range toc {
		if ch.IsVolume && ch.URL == "" {
			continue
		}
		nextURL := ""
		if i+1 < len(toc) {
			nextURL = toc[i+1].URL
		}
		text, cerr := s.Worker.Chapter(ctx, src, ch.URL, nextURL)
		if cerr != nil {
			s.renderWorkerError(c, cerr)
			return
		}
		allChs = append(allChs, serial.ChapterInput{Index: len(allChs), Title: ch.Title, URL: ch.URL, Content: text})
	}
	rules, _ := s.Legado.ListReplaceRules(ctx, true)
	res, err := s.Serial.RebuildAllChapters(ctx, workID, allChs, rules, src.BookSourceURL)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

func (s *Server) handleLegadoListSources(c *gin.Context) {
	items, err := s.Legado.ListSources(c.Request.Context(), false)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *Server) handleLegadoExportSources(c *gin.Context) {
	items, err := s.Legado.ListSources(c.Request.Context(), false)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="bookroom-legado-sources.json"`)
	c.JSON(http.StatusOK, items)
}

func (s *Server) handleLegadoImportSources(c *gin.Context) {
	raw, err := c.GetRawData()
	if err != nil {
		s.renderError(c, apperr.BadRequest("failed to read body"))
		return
	}
	var list []legado.BookSource
	if err := json.Unmarshal(raw, &list); err != nil {
		var single legado.BookSource
		if err2 := json.Unmarshal(raw, &single); err2 != nil {
			s.renderError(c, apperr.BadRequest("invalid Legado BookSource JSON"))
			return
		}
		list = []legado.BookSource{single}
	}
	saved := make([]legado.BookSource, 0, len(list))
	for _, src := range list {
		if !src.IsSupportedTextSource() {
			continue
		}
		out, uerr := s.Legado.UpsertSource(c.Request.Context(), src, false)
		if uerr != nil {
			s.renderError(c, apperr.BadRequest(uerr.Error()))
			return
		}
		saved = append(saved, out)
	}
	c.JSON(http.StatusCreated, gin.H{"items": saved, "imported": len(saved)})
}

func (s *Server) handleLegadoPatchSource(c *gin.Context) {
	var patch legado.SourcePatch
	if err := c.ShouldBindJSON(&patch); err != nil {
		s.renderError(c, apperr.BadRequest("invalid patch body"))
		return
	}
	updated, err := s.Legado.PatchSource(c.Request.Context(), c.Param("sourceId"), patch)
	if err != nil {
		s.renderError(c, err)
		return
	}
	if updated == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	c.JSON(http.StatusOK, updated)
}

func (s *Server) handleLegadoDeleteSource(c *gin.Context) {
	if err := s.Legado.DeleteSource(c.Request.Context(), c.Param("sourceId")); err != nil {
		s.renderError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleLegadoTestSource(c *gin.Context) {
	ctx := c.Request.Context()
	if s.Legado == nil || s.Worker == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized"))
		return
	}
	src, err := s.Legado.GetSource(ctx, c.Param("sourceId"))
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	var body struct {
		Query string `json:"query"`
	}
	_ = c.ShouldBindJSON(&body)
	q := strings.TrimSpace(body.Query)
	if q == "" {
		q = "三体"
	}
	start := time.Now()
	hits, err := s.Worker.Search(ctx, src, q, 1)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	_ = s.Legado.UpdateRespondTime(ctx, src.SourceID, elapsed)
	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"sourceId":  src.SourceID,
		"latencyMs": elapsed,
		"hitsCount": len(hits),
		"sample":    hits[:min(5, len(hits))],
	})
}

func (s *Server) handleLegadoGetLoginUI(c *gin.Context) {
	ctx := c.Request.Context()
	if s.Legado == nil || s.Worker == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized"))
		return
	}
	src, err := s.Legado.GetSource(ctx, c.Param("sourceId"))
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	res, err := s.Worker.LoginUI(ctx, src)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

func (s *Server) handleLegadoRunLoginAction(c *gin.Context) {
	ctx := c.Request.Context()
	if s.Legado == nil || s.Worker == nil {
		s.renderError(c, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado worker not initialized"))
		return
	}
	src, err := s.Legado.GetSource(ctx, c.Param("sourceId"))
	if err != nil || src == nil {
		s.renderError(c, apperr.NotFound("book source not found"))
		return
	}
	var body struct {
		InfoMap map[string]string `json:"infoMap"`
		Action  string            `json:"action"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		s.renderError(c, apperr.BadRequest("invalid json body"))
		return
	}
	res, err := s.Worker.RunLoginAction(ctx, src, body.InfoMap, body.Action)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	if err := s.Legado.UpdateSourceState(ctx, src.SourceID, res.State); err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": res.Message})
}

func (s *Server) handleLegadoListRuleSubs(c *gin.Context) {
	items, err := s.Legado.ListRuleSubs(c.Request.Context())
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *Server) handleLegadoUpsertRuleSub(c *gin.Context) {
	var sub legado.RuleSub
	if err := c.ShouldBindJSON(&sub); err != nil {
		s.renderError(c, apperr.BadRequest("invalid RuleSub JSON"))
		return
	}
	saved, err := s.Legado.UpsertRuleSub(c.Request.Context(), sub)
	if err != nil {
		s.renderError(c, apperr.BadRequest(err.Error()))
		return
	}
	c.JSON(http.StatusCreated, saved)
}

func (s *Server) handleLegadoRefreshRuleSub(c *gin.Context) {
	var evalFn func(context.Context, legado.RuleSub, string) (string, error)
	if s.Worker != nil {
		evalFn = s.Worker.EvalRuleSubJS
	}
	n, err := s.Legado.RefreshRuleSubWithJS(c.Request.Context(), c.Param("subId"), evalFn)
	if err != nil {
		s.renderWorkerError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"subId": c.Param("subId"), "imported": n})
}

func (s *Server) handleLegadoDeleteRuleSub(c *gin.Context) {
	if err := s.Legado.DeleteRuleSub(c.Request.Context(), c.Param("subId")); err != nil {
		s.renderError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleLegadoListReplaceRules(c *gin.Context) {
	items, err := s.Legado.ListReplaceRules(c.Request.Context(), false)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *Server) handleLegadoExportReplaceRules(c *gin.Context) {
	items, err := s.Legado.ListReplaceRules(c.Request.Context(), false)
	if err != nil {
		s.renderError(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="bookroom-replace-rules.json"`)
	c.JSON(http.StatusOK, items)
}

func (s *Server) handleLegadoImportReplaceRules(c *gin.Context) {
	raw, err := c.GetRawData()
	if err != nil {
		s.renderError(c, apperr.BadRequest("failed to read body"))
		return
	}
	rules, err := legado.ParseReplaceRulesJSON(raw)
	if err != nil {
		s.renderError(c, apperr.BadRequest("invalid ReplaceRule JSON"))
		return
	}
	saved := make([]legado.ReplaceRule, 0, len(rules))
	for _, rl := range rules {
		out, uerr := s.Legado.UpsertReplaceRule(c.Request.Context(), rl)
		if uerr != nil {
			s.renderError(c, apperr.BadRequest(uerr.Error()))
			return
		}
		saved = append(saved, out)
	}
	c.JSON(http.StatusCreated, gin.H{"items": saved, "imported": len(saved)})
}

func (s *Server) handleLegadoPatchReplaceRule(c *gin.Context) {
	var rl legado.ReplaceRule
	if err := c.ShouldBindJSON(&rl); err != nil {
		s.renderError(c, apperr.BadRequest("invalid ReplaceRule JSON"))
		return
	}
	rl.ID = c.Param("ruleId")
	saved, err := s.Legado.UpsertReplaceRule(c.Request.Context(), rl)
	if err != nil {
		s.renderError(c, apperr.BadRequest(err.Error()))
		return
	}
	c.JSON(http.StatusOK, saved)
}

func (s *Server) handleLegadoDeleteReplaceRule(c *gin.Context) {
	if err := s.Legado.DeleteReplaceRule(c.Request.Context(), c.Param("ruleId")); err != nil {
		s.renderError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) renderWorkerError(c *gin.Context, err error) {
	var prob *legado.UpstreamProblem
	if errors.As(err, &prob) {
		status := prob.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		s.renderError(c, apperr.New(status, prob.Code, prob.Detail))
		return
	}
	if errors.Is(err, legado.ErrUnsupportedBrowser) {
		s.renderError(c, apperr.New(http.StatusUnprocessableEntity, "unsupported_browser_capability", err.Error()))
		return
	}
	if netutil.IsBlocked(err) {
		s.renderError(c, apperr.New(http.StatusForbidden, "ssrf_blocked", err.Error()))
		return
	}
	s.renderError(c, apperr.New(http.StatusBadGateway, "upstream_error", err.Error()))
}
