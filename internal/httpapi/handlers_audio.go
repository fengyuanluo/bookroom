package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/netutil"
	"bookroom/internal/serial"
)

const (
	audioResolveCacheTTL     = 3 * time.Minute
	audioResolveCacheCap     = 2048
	audioStreamGrantTTL      = 2 * time.Hour
	audioStreamGrantCap      = 8192
	audioMaxPlaylistBytes    = 2 << 20 // 2 MiB
	audioMaxPlaylistSegments = 16384
	audioMaxRedirects        = 5
)

func (f discoverWriter) VisitGetWorkAudioManifestResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitSwitchWorkAudioSourceResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f discoverWriter) VisitResolveAudioChapterResponse(w http.ResponseWriter) error { return f(w) }
func (f discoverWriter) VisitStreamAudioResponse(w http.ResponseWriter) error         { return f(w) }
func (f discoverWriter) VisitHeadAudioStreamResponse(w http.ResponseWriter) error     { return f(w) }

type cachedAudioChapter struct {
	result    legado.AudioChapterResult
	expiresAt time.Time
}

type audioResolveCache struct {
	mu  sync.Mutex
	lru *lru.Cache[string, cachedAudioChapter]
}

func newAudioResolveCache() *audioResolveCache {
	c, _ := lru.New[string, cachedAudioChapter](audioResolveCacheCap)
	return &audioResolveCache{lru: c}
}

func (c *audioResolveCache) get(key string) (legado.AudioChapterResult, bool) {
	if c == nil || c.lru == nil {
		return legado.AudioChapterResult{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.lru.Get(key)
	if !ok {
		return legado.AudioChapterResult{}, false
	}
	if time.Now().After(ent.expiresAt) {
		c.lru.Remove(key)
		return legado.AudioChapterResult{}, false
	}
	cp := ent.result
	cp.Headers = maps.Clone(cp.Headers)
	return cp, true
}

func (c *audioResolveCache) set(key string, res legado.AudioChapterResult) {
	if c == nil || c.lru == nil {
		return
	}
	cp := res
	cp.Headers = maps.Clone(res.Headers)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Add(key, cachedAudioChapter{
		result:    cp,
		expiresAt: time.Now().Add(audioResolveCacheTTL),
	})
}

type audioStreamGrant struct {
	URL           string
	Method        string
	Headers       map[string]string
	MimeType      string
	IsTrusted     bool
	TrustedOrigin string
	ExpiresAt     time.Time
}

type audioGrantStore struct {
	secret []byte
	mu     sync.Mutex
	lru    *lru.Cache[string, audioStreamGrant]
}

func newAudioGrantStore(secret string) *audioGrantStore {
	c, _ := lru.New[string, audioStreamGrant](audioStreamGrantCap)
	if secret == "" {
		var rnd [32]byte
		_, _ = rand.Read(rnd[:])
		secret = hex.EncodeToString(rnd[:])
	}
	return &audioGrantStore{
		secret: []byte("audio-stream:" + secret),
		lru:    c,
	}
}

func (g *audioGrantStore) signPayload(payload string) string {
	mac := hmac.New(sha256.New, g.secret)
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (g *audioGrantStore) mint(grant audioStreamGrant) (string, error) {
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(idBytes[:])
	grant.Headers = maps.Clone(grant.Headers)
	if grant.Method == "" {
		grant.Method = http.MethodGet
	}
	if grant.ExpiresAt.IsZero() {
		grant.ExpiresAt = time.Now().Add(audioStreamGrantTTL)
	}

	g.mu.Lock()
	g.lru.Add(id, grant)
	g.mu.Unlock()

	payload := base64.RawURLEncoding.EncodeToString([]byte(id + "." + strconv.FormatInt(grant.ExpiresAt.UnixMilli(), 10)))
	sig := g.signPayload(payload)
	return payload + "." + sig, nil
}

func (g *audioGrantStore) mintDerivedBase(base audioStreamGrant) (string, int64, error) {
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", 0, err
	}
	id := hex.EncodeToString(idBytes[:])
	base.Headers = maps.Clone(base.Headers)
	if base.Method == "" {
		base.Method = http.MethodGet
	}
	if base.ExpiresAt.IsZero() {
		base.ExpiresAt = time.Now().Add(audioStreamGrantTTL)
	}
	g.mu.Lock()
	g.lru.Add(id, base)
	g.mu.Unlock()
	return id, base.ExpiresAt.UnixMilli(), nil
}

// signDerived mints a stateless HMAC-signed child token bound to a single playlist-base LRU entry (S7-04).
// This keeps global LRU usage at O(1) per playlist regardless of segment count.
func (g *audioGrantStore) signDerived(baseID string, expMs int64, targetURL string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte("d." + baseID + "." + strconv.FormatInt(expMs, 10) + "." + targetURL))
	return payload + "." + g.signPayload(payload)
}

func (g *audioGrantStore) verify(token string) (audioStreamGrant, bool) {
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return audioStreamGrant{}, false
	}
	wantSig, err := base64.RawURLEncoding.DecodeString(g.signPayload(payloadB64))
	if err != nil {
		return audioStreamGrant{}, false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || !hmac.Equal(gotSig, wantSig) {
		return audioStreamGrant{}, false
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return audioStreamGrant{}, false
	}
	payloadStr := string(rawPayload)
	if strings.HasPrefix(payloadStr, "d.") {
		rest := payloadStr[2:]
		baseID, rest2, ok1 := strings.Cut(rest, ".")
		expStr, targetURL, ok2 := strings.Cut(rest2, ".")
		if !ok1 || !ok2 || baseID == "" || expStr == "" || targetURL == "" {
			return audioStreamGrant{}, false
		}
		expMs, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil || time.Now().UnixMilli() >= expMs {
			return audioStreamGrant{}, false
		}
		resolved, err := url.Parse(strings.TrimSpace(targetURL))
		if err != nil || resolved.Host == "" || resolved.User != nil {
			return audioStreamGrant{}, false
		}
		sch := strings.ToLower(resolved.Scheme)
		if sch != "http" && sch != "https" {
			return audioStreamGrant{}, false
		}
		g.mu.Lock()
		base, found := g.lru.Get(baseID)
		if found && time.Now().After(base.ExpiresAt) {
			g.lru.Remove(baseID)
			found = false
		}
		g.mu.Unlock()
		if !found {
			return audioStreamGrant{}, false
		}
		baseURL, _ := url.Parse(strings.TrimSpace(base.URL))
		return deriveChildAudioGrant(baseURL, base, resolved), true
	}
	id, expStr, ok := strings.Cut(payloadStr, ".")
	if !ok || id == "" || expStr == "" {
		return audioStreamGrant{}, false
	}
	expMs, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().UnixMilli() >= expMs {
		return audioStreamGrant{}, false
	}
	g.mu.Lock()
	ent, found := g.lru.Get(id)
	if found && time.Now().After(ent.ExpiresAt) {
		g.lru.Remove(id)
		found = false
	}
	g.mu.Unlock()
	if !found {
		return audioStreamGrant{}, false
	}
	ent.Headers = maps.Clone(ent.Headers)
	return ent, true
}

func deriveChildAudioGrant(baseURL *url.URL, parentGrant audioStreamGrant, resolved *url.URL) audioStreamGrant {
	childTrusted := false
	childOrigin := ""
	if parentGrant.IsTrusted && parentGrant.TrustedOrigin != "" {
		if originU, oerr := url.Parse(parentGrant.TrustedOrigin); oerr == nil && netutil.SameOrigin(originU, resolved) {
			childTrusted = true
			childOrigin = parentGrant.TrustedOrigin
		}
	}
	childHdrs := map[string]string{}
	sameAsParent := baseURL != nil && netutil.SameOrigin(baseURL, resolved)
	for k, v := range parentGrant.Headers {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if isBlockedStreamHeader(ck) {
			continue
		}
		if !sameAsParent && !isSafeCrossOriginAudioHeader(ck) {
			continue
		}
		childHdrs[k] = v
	}
	return audioStreamGrant{
		URL:           resolved.String(),
		Method:        http.MethodGet,
		Headers:       childHdrs,
		MimeType:      legado.InferAudioMimeType(resolved.Path),
		IsTrusted:     childTrusted,
		TrustedOrigin: childOrigin,
		ExpiresAt:     parentGrant.ExpiresAt,
	}
}

func isSafeCrossOriginAudioHeader(ck string) bool {
	switch ck {
	case "User-Agent", "Accept", "Accept-Language":
		return true
	default:
		return false
	}
}

type audioStreamHTTP struct {
	allowLoopback  bool
	untrustedGuard *netutil.Guard
	trustedGuard   *netutil.Guard
	untrusted      *http.Client
	trusted        *http.Client
}

func newAudioStreamHTTP(allowLoopback bool, trustedHosts []string) *audioStreamHTTP {
	ug := netutil.MustGuard(netutil.Policy{
		AllowLoopback: allowLoopback,
		AllowPrivate:  false,
		DialTimeout:   15 * time.Second,
	})
	tg := netutil.MustGuard(netutil.Policy{
		AllowLoopback:        allowLoopback,
		AllowPrivate:         false,
		AllowTrustedInternal: len(trustedHosts) > 0,
		TrustedHosts:         trustedHosts,
		DialTimeout:          15 * time.Second,
	})
	buildClient := func(g *netutil.Guard) *http.Client {
		tr := &http.Transport{
			Proxy: nil, // Never leak process HTTP_PROXY/HTTPS_PROXY into audio relay requests.
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return g.DialContext(ctx, network, addr)
			},
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := g.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				tlsConn := tls.Client(conn, &tls.Config{ServerName: hostFromAddr(addr)})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = conn.Close()
					return nil, err
				}
				return tlsConn, nil
			},
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   8,
			MaxConnsPerHost:       16,
			IdleConnTimeout:       60 * time.Second,
		}
		return &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &audioStreamHTTP{
		allowLoopback:  allowLoopback,
		untrustedGuard: ug,
		trustedGuard:   tg,
		untrusted:      buildClient(ug),
		trusted:        buildClient(tg),
	}
}

func hostFromAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err == nil {
		return host
	}
	return addr
}

func (a *audioStreamHTTP) guardAndClient(grant audioStreamGrant, target *url.URL) (*netutil.Guard, *http.Client) {
	if grant.IsTrusted && grant.TrustedOrigin != "" && a.trustedGuard != nil {
		if originU, err := url.Parse(strings.TrimSpace(grant.TrustedOrigin)); err == nil && originU.Host != "" {
			if netutil.SameOrigin(originU, target) && (a.allowLoopback || a.trustedGuard.IsTrustedURL(target)) {
				return a.trustedGuard, a.trusted
			}
		}
	}
	return a.untrustedGuard, a.untrusted
}

// ───────────────────────── Handlers ─────────────────────────

func (s *Server) runDiscoverAudioImport(
	ctx context.Context,
	userID string,
	src *legado.BookSource,
	bookURL string,
	info legado.BookInfo,
	shelf string,
	metaRes resolvedImportMetadata,
	waitCover func() ([]byte, string, string),
	notify importProgressFunc,
) (map[string]any, error) {
	notifyFn := func(stage string, current, total int, msg string) {
		if notify != nil {
			notify(stage, current, total, msg)
		}
	}
	tocURL := strings.TrimSpace(info.TocURL)
	if tocURL == "" {
		tocURL = bookURL
	}
	notifyFn("toc", 0, 0, "正在拉取音频目录…")
	toc, err := s.Worker.Toc(ctx, src, tocURL, &info)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	slots := filterSerialTocSlots(toc)
	if len(slots) == 0 {
		return nil, apperr.New(http.StatusBadGateway, "toc_empty", "audio source returned empty chapter list")
	}
	if len(slots) > serial.MaxChapters {
		return nil, apperr.TooLarge("serial: chapter count exceeds limit")
	}
	chapters := make([]legado.Chapter, len(slots))
	for i, sl := range slots {
		ch := sl.ch
		ch.Index = i
		chapters[i] = ch
	}

	covBytes, covMIME, covRejected := waitCover()
	rejected := append([]string(nil), metaRes.rejected...)
	if covRejected != "" {
		rejected = append(rejected, covRejected)
	}
	appliedFields := append([]string(nil), metaRes.appliedFields...)
	coverOK := len(covBytes) > 0
	if coverOK && !metaRes.useHintCover {
		metaRes.fieldSources["cover"] = "discover:" + src.SourceID
	} else if coverOK && metaRes.useHintCover {
		metaRes.fieldSources["cover"] = "hint"
	}

	notifyFn("packaging", len(chapters), len(chapters), "正在写入有声书架…")
	res, err := s.Serial.IngestAudiobook(ctx, serial.AudioIngestInput{
		UserID:       userID,
		Shelf:        shelf,
		SourceID:     src.SourceID,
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
		Chapters:     chapters,
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"workId":       res.WorkID,
		"hash":         res.BookHash,
		"bookHash":     res.BookHash,
		"metaHash":     res.MetaHash,
		"format":       res.Format,
		"title":        res.Title,
		"author":       res.Author,
		"chapterCount": res.ChapterCount,
		"addedCount":   res.ChapterCount,
		"isSerial":     false,
		"reused":       res.Reused,
	}
	return s.attachBookAndMetaApplied(ctx, userID, out, metaRes.appliedSource, appliedFields, coverOK, rejected), nil
}

func (s *Server) requireAudioWorkAccess(ctx context.Context, workID string) error {
	u := currentUser(ctx)
	if u.IsAdmin {
		return nil
	}
	if s.Store == nil || u.ID == "" || workID == "" {
		return apperr.Forbidden("access denied to audiobook")
	}
	bookHash := serial.AudioBookHash(workID)
	var exists int
	err := s.Store.R.QueryRowContext(rc(ctx), `
SELECT 1 FROM books
WHERE user_id = ? AND book_hash = ? AND deleted_at IS NULL
LIMIT 1`, u.ID, bookHash).Scan(&exists)
	if err != nil {
		return apperr.Forbidden("access denied to audiobook")
	}
	return nil
}

func (s *Server) GetWorkAudioManifest(ctx context.Context, r api.GetWorkAudioManifestRequestObject) (api.GetWorkAudioManifestResponseObject, error) {
	if s.Serial == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "audio library not initialized")
	}
	workID := strings.TrimSpace(r.WorkId)
	if err := s.requireAudioWorkAccess(ctx, workID); err != nil {
		return nil, err
	}
	m, err := s.Serial.GetAudiobookManifest(rc(ctx), workID)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, manifestToResponse(m)), nil
}

func manifestToResponse(m serial.AudioWorkManifest) map[string]any {
	return map[string]any{
		"workId":        m.WorkID,
		"bookHash":      m.BookHash,
		"title":         m.Title,
		"author":        m.Author,
		"intro":         m.Intro,
		"coverHash":     m.CoverHash,
		"sourceId":      m.SourceID,
		"sourceName":    m.SourceName,
		"bookUrl":       m.BookURL,
		"totalChapters": m.TotalChapters,
		"lastCheckedAt": m.LastCheckedAt,
		"lastUpdatedAt": m.LastUpdatedAt,
		"chapters":      m.Chapters,
	}
}

func (s *Server) SwitchWorkAudioSource(ctx context.Context, r api.SwitchWorkAudioSourceRequestObject) (api.SwitchWorkAudioSourceResponseObject, error) {
	u := currentUser(ctx)
	if !u.IsAdmin {
		return nil, apperr.Forbidden("admin privileges required to switch a shared audiobook source")
	}
	if s.Serial == nil || s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "audio switcher not initialized")
	}
	if r.Body == nil {
		return nil, apperr.BadRequest("invalid json body")
	}
	workID := strings.TrimSpace(r.WorkId)
	sourceID := strings.TrimSpace(r.Body.SourceId)
	bookURL := stripClientURLOptions(strings.TrimSpace(r.Body.BookUrl))
	if sourceID == "" || bookURL == "" {
		return nil, apperr.BadRequest("sourceId and bookUrl are required")
	}
	key := "audio-switch\x00" + workID
	val, _, err := runDeduped(rc(ctx), key, 2*discoverSingleCallTimeout, nil, func(leaderCtx context.Context) (any, error) {
		release, aerr := s.acquireLongTask(leaderCtx, u.ID, longTaskWeightSerial)
		if aerr != nil {
			return nil, aerr
		}
		defer release()
		return s.switchWorkAudioSourceInner(leaderCtx, workID, sourceID, bookURL)
	})
	if err != nil {
		return nil, err
	}
	res, _ := val.(api.SwitchWorkAudioSourceResponseObject)
	return res, nil
}

func (s *Server) switchWorkAudioSourceInner(rctx context.Context, workID, sourceID, bookURL string) (api.SwitchWorkAudioSourceResponseObject, error) {
	if _, err := s.Serial.GetAudiobookManifest(rctx, workID); err != nil {
		return nil, err
	}
	src, err := s.getEnabledSource(rctx, sourceID, false)
	if err != nil {
		return nil, err
	}
	if src.BookSourceType != legado.SourceTypeAudio {
		return nil, apperr.New(http.StatusUnprocessableEntity, "invalid_source_type", "target source is not an audio source")
	}

	opCtx, cancel := context.WithTimeout(rctx, 2*discoverSingleCallTimeout)
	defer cancel()
	info, err := s.Worker.BookInfo(opCtx, src, bookURL)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	if info.BookURL == "" {
		info.BookURL = bookURL
	}
	s.backfillBookInfo(opCtx, src, bookURL, &info)
	tocURL := strings.TrimSpace(info.TocURL)
	if tocURL == "" {
		tocURL = bookURL
	}
	toc, err := s.Worker.Toc(opCtx, src, tocURL, &info)
	if err != nil {
		return nil, mapWorkerErr(err)
	}
	slots := filterSerialTocSlots(toc)
	if len(slots) == 0 {
		return nil, apperr.New(http.StatusBadGateway, "toc_empty", "target audio source returned empty chapter list")
	}
	chapters := make([]legado.Chapter, len(slots))
	for i, sl := range slots {
		ch := sl.ch
		ch.Index = i
		chapters[i] = ch
	}
	if err := s.Serial.SwitchAudiobookSource(rctx, workID, src.SourceID, bookURL, tocURL, chapters); err != nil {
		return nil, err
	}
	updated, err := s.Serial.GetAudiobookManifest(rctx, workID)
	if err != nil {
		return nil, err
	}
	return jsonDiscoverResp(http.StatusOK, manifestToResponse(updated)), nil
}

func (s *Server) ResolveAudioChapter(ctx context.Context, r api.ResolveAudioChapterRequestObject) (api.ResolveAudioChapterResponseObject, error) {
	rctx := rc(ctx)
	if s.Serial == nil || s.Legado == nil || s.Worker == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "audio resolver not initialized")
	}
	workID := strings.TrimSpace(r.WorkId)
	if err := s.requireAudioWorkAccess(ctx, workID); err != nil {
		return nil, err
	}
	forceRefresh := r.Body != nil && r.Body.ForceRefresh != nil && *r.Body.ForceRefresh

	row, err := s.Serial.GetAudiobookChapter(rctx, workID, r.ChapterIndex)
	if err != nil {
		return nil, err
	}
	src, err := s.getEnabledSource(rctx, row.SourceID, false)
	if err != nil {
		return nil, err
	}
	if src.BookSourceType != legado.SourceTypeAudio {
		return nil, apperr.New(http.StatusUnprocessableEntity, "invalid_source_type", "bound source is not an audio source")
	}

	cacheKey := strings.Join([]string{row.WorkID, row.SourceID, strconv.Itoa(row.Index), row.ChapterURL}, "\x00")
	var resolved legado.AudioChapterResult
	var hit bool
	if !forceRefresh {
		resolved, hit = s.audioCache.get(cacheKey)
	}
	if !hit {
		ch := s.audioResolveGroup.DoChan(cacheKey, func() (any, error) {
			actx, cancel := context.WithTimeout(context.WithoutCancel(rctx), discoverSingleCallTimeout)
			defer cancel()
			res, aerr := s.Worker.AudioChapter(actx, src, row.ChapterURL, "", &legado.BookInfo{BookURL: row.BookURL})
			if aerr != nil {
				return nil, mapWorkerErr(aerr)
			}
			if strings.TrimSpace(res.AudioURL) == "" {
				return nil, apperr.New(http.StatusBadGateway, "audio_url_empty", "audio source resolved empty playback URL")
			}
			s.audioCache.set(cacheKey, res)
			return res, nil
		})
		select {
		case sfRes := <-ch:
			if sfRes.Err != nil {
				return nil, sfRes.Err
			}
			resolved, _ = sfRes.Val.(legado.AudioChapterResult)
		case <-rctx.Done():
			return nil, rctx.Err()
		}
	}

	exp := time.Now().Add(audioStreamGrantTTL)
	token, err := s.audioGrants.mint(audioStreamGrant{
		URL:           resolved.AudioURL,
		Method:        resolved.Method,
		Headers:       resolved.Headers,
		MimeType:      resolved.MimeType,
		IsTrusted:     src.IsTrusted,
		TrustedOrigin: src.BookSourceURL,
		ExpiresAt:     exp,
	})
	if err != nil {
		return nil, err
	}
	hdrs := resolved.Headers
	if hdrs == nil {
		hdrs = map[string]string{}
	}
	method := resolved.Method
	if method == "" {
		method = http.MethodGet
	}
	return jsonDiscoverResp(http.StatusOK, map[string]any{
		"chapterIndex": row.Index,
		"title":        row.Title,
		"audioUrl":     resolved.AudioURL,
		"method":       method,
		"headers":      hdrs,
		"mimeType":     resolved.MimeType,
		"lyric":        resolved.Lyric,
		"preferRelay":  resolved.PreferRelay,
		"relayUrl":     "/api/v1/audio/stream/" + token,
		"expiresAt":    exp.UnixMilli(),
	}), nil
}

func (s *Server) StreamAudio(ctx context.Context, r api.StreamAudioRequestObject) (api.StreamAudioResponseObject, error) {
	return s.serveAudioStream(ctx, r.Token, false)
}

func (s *Server) HeadAudioStream(ctx context.Context, r api.HeadAudioStreamRequestObject) (api.HeadAudioStreamResponseObject, error) {
	return s.serveAudioStream(ctx, r.Token, true)
}

func (s *Server) serveAudioStream(ctx context.Context, token string, isHead bool) (discoverWriter, error) {
	grant, ok := s.audioGrants.verify(token)
	if !ok {
		return nil, apperr.Forbidden("invalid or expired audio stream token")
	}
	// Extend socket deadlines only after the stream grant token is verified so
	// invalid/unauthenticated requests cannot hold 30-minute sockets (R2-S1-01).
	if gc := ginCtx(ctx); gc != nil && gc.Writer != nil {
		rcw := http.NewResponseController(gc.Writer)
		_ = rcw.SetReadDeadline(time.Now().Add(30 * time.Minute))
		_ = rcw.SetWriteDeadline(time.Now().Add(30 * time.Minute))
	}
	start, err := url.Parse(strings.TrimSpace(grant.URL))
	if err != nil || start.Host == "" || start.User != nil {
		return nil, apperr.BadRequest("invalid audio target URL")
	}
	scheme := strings.ToLower(start.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, apperr.New(http.StatusForbidden, "ssrf_blocked", "unsupported audio URL scheme")
	}

	rctx := rc(ctx)
	gc := ginCtx(ctx)
	rangeHdr := ""
	ifRangeHdr := ""
	if gc != nil && gc.Request != nil {
		rangeHdr = gc.Request.Header.Get("Range")
		ifRangeHdr = gc.Request.Header.Get("If-Range")
	}

	likelyHLS := strings.HasSuffix(strings.ToLower(start.Path), ".m3u8") ||
		strings.Contains(strings.ToLower(grant.MimeType), "mpegurl")

	reqHdr := http.Header{}
	for k, v := range grant.Headers {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if isBlockedStreamHeader(ck) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		reqHdr.Set(ck, v)
	}
	// Never forward Range/If-Range on HLS playlist fetches (S7-08).
	if !likelyHLS {
		if rangeHdr != "" {
			reqHdr.Set("Range", rangeHdr)
		}
		if ifRangeHdr != "" {
			reqHdr.Set("If-Range", ifRangeHdr)
		}
	}
	hadCreds := netutil.HasSensitiveHeaders(reqHdr)

	method := strings.ToUpper(strings.TrimSpace(grant.Method))
	if method == "" {
		method = http.MethodGet
	}
	if isHead && method == http.MethodGet {
		method = http.MethodHead
	}

	curURL := start
	curHdr := reqHdr
	crossOriginRedirected := false
	var resp *http.Response
	for hop := 0; ; hop++ {
		hopGuard, hopClient := s.audioHTTP.guardAndClient(grant, curURL)
		if verr := hopGuard.ValidateURL(curURL); verr != nil {
			return nil, apperr.New(http.StatusForbidden, "ssrf_blocked", verr.Error())
		}
		req, reqErr := http.NewRequestWithContext(rctx, method, curURL.String(), nil)
		if reqErr != nil {
			return nil, apperr.BadRequest("invalid audio target URL")
		}
		req.Header = curHdr.Clone()
		rresp, doErr := hopClient.Do(req)
		if doErr != nil {
			if netutil.IsBlocked(doErr) {
				return nil, apperr.New(http.StatusForbidden, "ssrf_blocked", doErr.Error())
			}
			return nil, apperr.Upstream("failed to reach upstream audio server", nil)
		}
		loc := rresp.Header.Get("Location")
		if rresp.StatusCode < 300 || rresp.StatusCode >= 400 || loc == "" {
			resp = rresp
			break
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(rresp.Body, 64<<10))
		_ = rresp.Body.Close()
		if hop >= audioMaxRedirects {
			return nil, apperr.Upstream("audio upstream exceeded maximum redirects", nil)
		}
		next, perr := curURL.Parse(loc)
		if perr != nil || next.User != nil || next.Host == "" {
			return nil, apperr.Upstream("audio upstream returned invalid redirect", nil)
		}
		ns := strings.ToLower(next.Scheme)
		if ns != "http" && ns != "https" {
			return nil, apperr.New(http.StatusForbidden, "ssrf_blocked", "redirect scheme not allowed")
		}
		if hadCreds && strings.EqualFold(curURL.Scheme, "https") && strings.EqualFold(next.Scheme, "http") {
			return nil, apperr.New(http.StatusForbidden, "ssrf_blocked", "refusing credentialed https to http redirect")
		}
		if !netutil.SameOrigin(curURL, next) {
			crossOriginRedirected = true
			nextHdr := http.Header{}
			if ua := curHdr.Get("User-Agent"); ua != "" {
				nextHdr.Set("User-Agent", ua)
			}
			if rng := curHdr.Get("Range"); rng != "" {
				nextHdr.Set("Range", rng)
			}
			if ifr := curHdr.Get("If-Range"); ifr != "" {
				nextHdr.Set("If-Range", ifr)
			}
			curHdr = nextHdr
			hadCreds = false
		}
		curURL = next
	}

	upstreamCT := strings.ToLower(resp.Header.Get("Content-Type"))
	isHLS := strings.Contains(upstreamCT, "mpegurl") || strings.HasSuffix(strings.ToLower(curURL.Path), ".m3u8")

	// Only rewrite complete 200 OK playlists; refuse to rewrite 206 Partial Content as 200 OK (S7-08).
	if isHLS && resp.StatusCode == http.StatusOK {
		if isHead {
			_ = resp.Body.Close()
			return discoverWriter(func(w http.ResponseWriter) error {
				w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
				w.Header().Set("Cache-Control", "private, max-age=300")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				w.Header().Set("Accept-Ranges", "none")
				w.WriteHeader(http.StatusOK)
				return nil
			}), nil
		}
		bodyBytes, rerr := io.ReadAll(io.LimitReader(resp.Body, audioMaxPlaylistBytes+1))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, apperr.Upstream("failed reading HLS playlist", nil)
		}
		if len(bodyBytes) > audioMaxPlaylistBytes {
			return nil, apperr.Upstream("HLS playlist exceeds 2 MiB limit", nil)
		}
		playlistGrant := grant
		if crossOriginRedirected {
			var sanitized map[string]string
			if ua := curHdr.Get("User-Agent"); ua != "" {
				sanitized = map[string]string{"User-Agent": ua}
			}
			playlistGrant.Headers = sanitized
		}
		rewritten, rwErr := s.rewriteM3U8Playlist(curURL, playlistGrant, string(bodyBytes))
		if rwErr != nil {
			return nil, rwErr
		}
		return discoverWriter(func(w http.ResponseWriter) error {
			w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
			w.Header().Set("Cache-Control", "private, max-age=300")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Accept-Ranges", "none")
			w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
			w.WriteHeader(http.StatusOK)
			_, err := io.WriteString(w, rewritten)
			return err
		}), nil
	}

	return discoverWriter(func(w http.ResponseWriter) error {
		defer resp.Body.Close()
		h := w.Header()
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("Cache-Control", "private, max-age=300")
		h.Set("X-Content-Type-Options", "nosniff")

		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			if grant.MimeType != "" {
				ct = grant.MimeType
			} else {
				ct = "application/octet-stream"
			}
		}
		h.Set("Content-Type", ct)
		for _, k := range []string{"Accept-Ranges", "Content-Range", "Content-Length", "ETag", "Last-Modified"} {
			if v := resp.Header.Get(k); v != "" {
				h.Set(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if isHead {
			return nil
		}
		_, err := io.Copy(w, resp.Body)
		return err
	}), nil
}

var m3u8URIAttrRe = regexp.MustCompile(`URI="([^"]+)"`)

func (s *Server) rewriteM3U8Playlist(baseURL *url.URL, parentGrant audioStreamGrant, raw string) (string, error) {
	lines := strings.Split(raw, "\n")
	var (
		baseID   string
		baseExp  int64
		segCount int
	)
	ensureBase := func() error {
		if baseID != "" {
			return nil
		}
		baseGrant := parentGrant
		if baseURL != nil {
			baseGrant.URL = baseURL.String()
		}
		id, expMs, err := s.audioGrants.mintDerivedBase(baseGrant)
		if err != nil {
			return err
		}
		baseID = id
		baseExp = expMs
		return nil
	}
	mintChild := func(rawRef string) (string, bool, error) {
		ref := strings.TrimSpace(rawRef)
		if ref == "" {
			return "", false, nil
		}
		resolved, err := baseURL.Parse(ref)
		if err != nil || resolved.Host == "" || resolved.User != nil {
			return "", false, nil
		}
		sch := strings.ToLower(resolved.Scheme)
		if sch != "http" && sch != "https" {
			return "", false, nil
		}
		segCount++
		if segCount > audioMaxPlaylistSegments {
			return "", false, apperr.Upstream("HLS playlist exceeds maximum segment count", nil)
		}
		if err := ensureBase(); err != nil {
			return "", false, err
		}
		tok := s.audioGrants.signDerived(baseID, baseExp, resolved.String())
		return "/api/v1/audio/stream/" + tok, true, nil
	}

	var out strings.Builder
	out.Grow(len(raw) + 256)
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := strings.TrimRight(line, "\r")
		cr := line[len(trimmed):]
		clean := strings.TrimSpace(trimmed)
		if clean == "" {
			out.WriteString(line)
			continue
		}
		if strings.HasPrefix(clean, "#") {
			var attrErr error
			replaced := m3u8URIAttrRe.ReplaceAllStringFunc(trimmed, func(m string) string {
				if attrErr != nil {
					return m
				}
				sub := m3u8URIAttrRe.FindStringSubmatch(m)
				if len(sub) != 2 {
					return m
				}
				proxyPath, ok, err := mintChild(sub[1])
				if err != nil {
					attrErr = err
					return m
				}
				if !ok {
					return m
				}
				return fmt.Sprintf(`URI="%s"`, proxyPath)
			})
			if attrErr != nil {
				return "", attrErr
			}
			out.WriteString(replaced)
			out.WriteString(cr)
			continue
		}
		proxyPath, ok, err := mintChild(clean)
		if err != nil {
			return "", err
		}
		if !ok {
			out.WriteString(line)
			continue
		}
		out.WriteString(proxyPath)
		out.WriteString(cr)
	}
	return out.String(), nil
}

func isBlockedStreamHeader(ck string) bool {
	switch ck {
	case "Host", "Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailers", "Transfer-Encoding",
		"Upgrade", "Content-Length":
		return true
	default:
		return false
	}
}
