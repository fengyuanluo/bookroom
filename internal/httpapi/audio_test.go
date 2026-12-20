package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/config"
	"bookroom/internal/httpapi"
	"bookroom/internal/kosync"
	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/serial"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestMigration00027AudioSourcesIndexAndETagReset(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mig27.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer rawDB.Close()

	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)
	_, err = prov.UpTo(ctx, 26)
	require.NoError(t, err)

	_, err = rawDB.ExecContext(ctx, `
INSERT INTO legado_rule_subs (id, name, url, type, default_enabled, etag, body_sha256, updated_at)
VALUES ('sub_1', 'Test Sub', 'https://example.com/sub.json', 0, 0, '"etag-v1"', 'sha-v1', 1000)`)
	require.NoError(t, err)

	_, err = prov.Up(ctx)
	require.NoError(t, err)

	var etag, sha string
	var defaultEnabled int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT etag, body_sha256, default_enabled FROM legado_rule_subs WHERE id = 'sub_1'`).Scan(&etag, &sha, &defaultEnabled))
	require.Equal(t, "", etag)
	require.Equal(t, "", sha)
	require.Equal(t, 0, defaultEnabled, "default_enabled must be preserved")

	var idxCount int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_legado_sources_type_order'`).Scan(&idxCount))
	require.Equal(t, 1, idxCount)
}

func parseSSEEvents(t *testing.T, body io.Reader) []struct {
	Event string
	Data  string
} {
	t.Helper()
	var events []struct {
		Event string
		Data  string
	}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	curEvent := ""
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			events = append(events, struct {
				Event string
				Data  string
			}{Event: curEvent, Data: strings.TrimPrefix(line, "data: ")})
		}
	}
	require.NoError(t, sc.Err())
	return events
}

func TestAudioEndToEndImportStreamSwitchCheckAndMediaFilter(t *testing.T) {
	ctx := context.Background()
	coverPNG := makeTinyPNG(t)
	mp3Bytes := []byte("ID3AUDIO-PAYLOAD-0123456789")
	tsSegBytes := []byte("TS-SEGMENT-DATA-ABCDEF")
	keyBytes := []byte("0123456789abcdef")

	var resolveHits atomic.Int32
	var tocUpdated atomic.Bool
	var lastAudioReferer atomic.Value

	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sub.json":
			w.Header().Set("Content-Type", "application/json")
			audioSrc1 := legado.BookSource{
				BookSourceURL:   site.URL + "#audio1",
				BookSourceName:  "AudioOne",
				BookSourceGroup: "有声书",
				BookSourceType:  legado.SourceTypeAudio,
				Enabled:         true,
				EnabledExplore:  false,
				SearchURL:       site.URL + "/audio/search?q={{key}}",
				RuleSearch: &legado.SearchRule{
					BookList: "$.items[*]",
					Name:     "$.name",
					Author:   "$.author",
					BookURL:  "$.url",
					CoverURL: "$.cover",
				},
				RuleBookInfo: &legado.BookInfoRule{
					Name:     "$.name",
					Author:   "$.author",
					Intro:    "$.intro",
					CoverURL: "$.cover",
					TocURL:   "$.tocUrl",
				},
				RuleToc: &legado.TocRule{
					ChapterList: "$.chapters[*]",
					ChapterName: "$.title",
					ChapterURL:  "$.url",
				},
				RuleContent: &legado.ContentRule{
					Content: "$.playUrl",
				},
			}
			audioSrc2 := audioSrc1
			audioSrc2.BookSourceURL = site.URL + "#audio2"
			audioSrc2.BookSourceName = "AudioTwo"
			audioSrc2.SearchURL = site.URL + "/audio2/search?q={{key}}"

			textSrc := legado.BookSource{
				BookSourceURL:  site.URL + "#text1",
				BookSourceName: "TextOne",
				BookSourceType: legado.SourceTypeText,
				Enabled:        true,
				EnabledExplore: false,
				SearchURL:      site.URL + "/text/search?q={{key}}",
				RuleSearch: &legado.SearchRule{
					BookList: "$.items[*]",
					Name:     "$.name",
					Author:   "$.author",
					BookURL:  "$.url",
				},
				RuleBookInfo: &legado.BookInfoRule{Name: "$.name", Author: "$.author", TocURL: "$.tocUrl"},
				RuleToc:      &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
				RuleContent:  &legado.ContentRule{Content: "$.text"},
			}
			imgSrc := textSrc
			imgSrc.BookSourceURL = site.URL + "#img"
			imgSrc.BookSourceName = "ImageSkip"
			imgSrc.BookSourceType = legado.SourceTypeImage

			regexAudioSrc := audioSrc1
			regexAudioSrc.BookSourceURL = site.URL + "#audio-regex"
			regexAudioSrc.BookSourceName = "AudioRegexSkip"
			regexAudioSrc.RuleContent = &legado.ContentRule{Content: "$.playUrl", SourceRegex: `.*\.mp3`}

			_ = json.NewEncoder(w).Encode([]legado.BookSource{audioSrc1, audioSrc2, textSrc, imgSrc, regexAudioSrc})

		case "/audio/search":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "三体", "author": "刘慈欣", "url": site.URL + "/audio/book/1", "cover": site.URL + "/cover.png"},
				},
			})
		case "/audio2/search":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "三体", "author": "刘慈欣", "url": site.URL + "/audio2/book/1", "cover": site.URL + "/cover.png"},
				},
			})
		case "/text/search":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "三体", "author": "刘慈欣", "url": site.URL + "/text/book/1"},
				},
			})
		case "/cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(coverPNG)
		case "/audio/book/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":   "三体",
				"author": "刘慈欣",
				"intro":  "有声科幻经典",
				"cover":  site.URL + "/cover.png",
				"tocUrl": site.URL + "/audio/toc/1",
			})
		case "/audio/toc/1":
			w.Header().Set("Content-Type", "application/json")
			chs := []map[string]any{
				{"title": "第一集 MP3", "url": site.URL + "/audio/ep/1"},
				{"title": "第二集 HLS", "url": site.URL + "/audio/ep/2"},
			}
			if tocUpdated.Load() {
				chs = append(chs, map[string]any{"title": "第三集 新", "url": site.URL + "/audio/ep/3"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case "/audio2/book/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":   "三体",
				"author": "刘慈欣",
				"tocUrl": site.URL + "/audio2/toc/1",
			})
		case "/audio2/toc/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"chapters": []map[string]any{
					{"title": "备源第1集", "url": site.URL + "/audio/ep/1"},
				},
			})
		case "/audio/ep/1":
			resolveHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			play := fmt.Sprintf(`%s/media/ep1.mp3,{"headers":{"Referer":"%s/player"}}`, site.URL, site.URL)
			_ = json.NewEncoder(w).Encode(map[string]any{"playUrl": play})
		case "/audio/ep/2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"playUrl": site.URL + "/media/ep2.m3u8"})
		case "/audio/ep/3":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"playUrl": "http://127.0.0.1:1/forbidden.mp3"})
		case "/media/ep1.mp3":
			lastAudioReferer.Store(r.Header.Get("Referer"))
			w.Header().Set("Content-Type", "audio/mpeg")
			http.ServeContent(w, r, "ep1.mp3", time.Time{}, bytes.NewReader(mp3Bytes))
		case "/media/ep2.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:5.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
			_, _ = io.WriteString(w, playlist)
		case "/media/key.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(keyBytes)
		case "/media/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(tsSegBytes)
		case "/text/book/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "三体", "author": "刘慈欣", "tocUrl": site.URL + "/text/toc/1"})
		case "/text/toc/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": []map[string]any{{"title": "第1章", "url": site.URL + "/text/ch/1"}}})
		case "/text/ch/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "正文内容"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	su, err := url.Parse(site.URL)
	require.NoError(t, err)
	trusted := []string{su.Host}

	useFastHashParams(t)
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dataDir, "storage-secret-0123456789abcdef0123456789")
	require.NoError(t, err)
	authSvc := auth.New(st, "jwt-secret-0123456789abcdef0123456789abcdef", time.Hour, 24*time.Hour, nil)
	t.Cleanup(authSvc.Close)
	_, err = authSvc.CreateUser(ctx, "admin", "secretpass123", "admin@example.com", true)
	require.NoError(t, err)

	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestPhase0HelperWorker$"},
		ExtraEnv:     []string{"BOOKROOM_HTTPAPI_TEST_WORKER=1"},
		TrustedHosts: trusted,
		MemLimitMiB:  128,
		HardRSSMiB:   256,
		PollInterval: 30 * time.Millisecond,
	})
	t.Cleanup(sup.Close)

	repo := legado.NewRepo(st, trusted)
	srv, err := httpapi.New(httpapi.Deps{
		Cfg: &config.Config{
			DataDir:            dataDir,
			JWTSecret:          "jwt-secret-0123456789abcdef0123456789abcdef",
			StorageSecret:      "storage-secret-0123456789abcdef0123456789",
			MaxUpload:          64 << 20,
			TrustedSourceHosts: trusted,
		},
		Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage,
		Replicas: readest.NewReplicas(st), Vocabulary: readest.NewVocabulary(st),
		Kosync: kosync.New(st), OPDS: &opds.Catalog{Lib: lib},
		Stats: stats.New(st), Legado: repo,
		Worker: sup, Serial: serial.New(st, dataDir),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "audio-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// Login.
	loginResp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	var tok struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(loginResp.Body).Decode(&tok))
	_ = loginResp.Body.Close()
	token := tok.AccessToken

	doJSON := func(method, path string, body any) *http.Response {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			require.NoError(t, merr)
			rd = bytes.NewReader(b)
		}
		req, rerr := http.NewRequest(method, apiSrv.URL+path, rd)
		require.NoError(t, rerr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, derr := http.DefaultClient.Do(req)
		require.NoError(t, derr)
		return resp
	}

	// 1. RuleSub sync accepts non-WebView type=1 audio sources, rejects type=2 & sourceRegex.
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:      "Audio Sub",
		URL:       site.URL + "/sub.json",
		IsTrusted: true,
	})
	require.NoError(t, err)
	refRes, err := repo.RefreshRuleSub(ctx, sub.ID, sup.FetchRuleSub)
	require.NoError(t, err)
	require.Equal(t, 3, refRes.Imported, "audio1, audio2, and text1 must be ingested")
	require.Equal(t, 2, refRes.Failed, "img and audio-regex must be skipped")

	audio1ID := legado.SourceIDFromURL(site.URL + "#audio1")
	audio2ID := legado.SourceIDFromURL(site.URL + "#audio2")
	text1ID := legado.SourceIDFromURL(site.URL + "#text1")

	// 2. sourceType filter on summary & ids endpoints.
	sumResp := doJSON(http.MethodGet, "/api/v1/legado/sources/summary?sourceType=1", nil)
	defer sumResp.Body.Close()
	require.Equal(t, http.StatusOK, sumResp.StatusCode)
	var sumPage struct {
		Total int                    `json:"total"`
		Items []legado.SourceSummary `json:"items"`
	}
	require.NoError(t, json.NewDecoder(sumResp.Body).Decode(&sumPage))
	require.Equal(t, 2, sumPage.Total)
	for _, it := range sumPage.Items {
		require.Equal(t, 1, it.BookSourceType)
	}

	idsResp := doJSON(http.MethodGet, "/api/v1/legado/sources/ids?sourceType=1", nil)
	defer idsResp.Body.Close()
	require.Equal(t, http.StatusOK, idsResp.StatusCode)
	var idsOut struct {
		IDs   []string `json:"ids"`
		Total int      `json:"total"`
	}
	require.NoError(t, json.NewDecoder(idsResp.Body).Decode(&idsOut))
	require.Equal(t, 2, idsOut.Total)
	require.ElementsMatch(t, []string{audio1ID, audio2ID}, idsOut.IDs)

	// 3. DiscoverSearchSSE mediaType separation.
	sAll := doJSON(http.MethodGet, "/api/v1/discover/search?q="+url.QueryEscape("三体")+"&mediaType=all", nil)
	allEvts := parseSSEEvents(t, sAll.Body)
	_ = sAll.Body.Close()
	require.Equal(t, http.StatusOK, sAll.StatusCode)
	sawAudio, sawText := false, false
	for _, ev := range allEvts {
		if ev.Event != "results" {
			continue
		}
		var payload struct {
			SourceID string `json:"sourceId"`
			Items    []struct {
				Key        string `json:"key"`
				SourceType int    `json:"sourceType"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(ev.Data), &payload))
		for _, it := range payload.Items {
			if it.SourceType == 1 {
				sawAudio = true
				require.True(t, strings.HasPrefix(it.Key, "audio:"))
			} else if payload.SourceID == text1ID {
				sawText = true
				require.False(t, strings.HasPrefix(it.Key, "audio:"))
			}
		}
	}
	require.True(t, sawAudio && sawText)

	sAudioOnly := doJSON(http.MethodGet, "/api/v1/discover/search?q="+url.QueryEscape("三体")+"&mediaType=audio", nil)
	audioEvts := parseSSEEvents(t, sAudioOnly.Body)
	_ = sAudioOnly.Body.Close()
	require.Equal(t, http.StatusOK, sAudioOnly.StatusCode)
	for _, ev := range audioEvts {
		if ev.Event == "results" {
			require.NotContains(t, ev.Data, text1ID)
		}
	}

	sTextOnly := doJSON(http.MethodGet, "/api/v1/discover/search?q="+url.QueryEscape("三体")+"&mediaType=text", nil)
	textEvts := parseSSEEvents(t, sTextOnly.Body)
	_ = sTextOnly.Body.Close()
	require.Equal(t, http.StatusOK, sTextOnly.StatusCode)
	for _, ev := range textEvts {
		if ev.Event == "results" {
			require.NotContains(t, ev.Data, audio1ID)
			require.NotContains(t, ev.Data, audio2ID)
		}
	}

	// 4. Instant shelf import (even omitting format / passing epub forces LEGADOAUDIO).
	impResp := doJSON(http.MethodPost, "/api/v1/discover/import", map[string]any{
		"sourceId": audio1ID,
		"bookUrl":  site.URL + "/audio/book/1",
		"format":   "epub",
		"shelf":    "有声书架",
	})
	defer impResp.Body.Close()
	impBody, _ := io.ReadAll(impResp.Body)
	require.Equal(t, http.StatusCreated, impResp.StatusCode, string(impBody))
	var imp struct {
		WorkID       string `json:"workId"`
		Hash         string `json:"hash"`
		BookHash     string `json:"bookHash"`
		Format       string `json:"format"`
		Title        string `json:"title"`
		Author       string `json:"author"`
		ChapterCount int    `json:"chapterCount"`
		Reused       bool   `json:"reused"`
	}
	require.NoError(t, json.Unmarshal(impBody, &imp))
	expectedHashSum := md5.Sum([]byte("bookroom-audio:" + imp.WorkID))
	expectedHash := hex.EncodeToString(expectedHashSum[:])
	require.Equal(t, expectedHash, imp.BookHash)
	require.Equal(t, expectedHash, imp.Hash)
	require.Equal(t, "LEGADOAUDIO", imp.Format)
	require.Equal(t, "三体", imp.Title)
	require.Equal(t, "刘慈欣", imp.Author)
	require.Equal(t, 2, imp.ChapterCount)
	require.False(t, imp.Reused)

	// Confirm NO library_books row was created.
	var lbCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE work_id = ?`, imp.WorkID).Scan(&lbCount))
	require.Equal(t, 0, lbCount)

	// Confirm cover endpoint serves cached PNG for LEGADOAUDIO hash.
	covResp := doJSON(http.MethodGet, "/api/v1/books/"+imp.BookHash+"/cover", nil)
	covBytes, _ := io.ReadAll(covResp.Body)
	_ = covResp.Body.Close()
	require.Equal(t, http.StatusOK, covResp.StatusCode)
	require.Equal(t, "image/png", covResp.Header.Get("Content-Type"))
	require.Equal(t, coverPNG, covBytes)

	// Confirm shelved audio work propagates InLibrary/BookHash/WorkID/Format onto audio search hits.
	sAudioAfter := doJSON(http.MethodGet, "/api/v1/discover/search?q="+url.QueryEscape("三体")+"&scope="+url.QueryEscape(audio1ID)+"&mediaType=audio", nil)
	afterEvts := parseSSEEvents(t, sAudioAfter.Body)
	_ = sAudioAfter.Body.Close()
	foundShelvedHit := false
	for _, ev := range afterEvts {
		if ev.Event != "results" {
			continue
		}
		var payload struct {
			SourceID string `json:"sourceId"`
			Items    []struct {
				InLibrary bool   `json:"inLibrary"`
				BookHash  string `json:"bookHash"`
				WorkID    string `json:"workId"`
				Format    string `json:"format"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(ev.Data), &payload))
		if payload.SourceID == audio1ID && len(payload.Items) > 0 {
			foundShelvedHit = true
			require.True(t, payload.Items[0].InLibrary)
			require.Equal(t, imp.BookHash, payload.Items[0].BookHash)
			require.Equal(t, imp.WorkID, payload.Items[0].WorkID)
			require.Equal(t, "LEGADOAUDIO", payload.Items[0].Format)
		}
	}
	require.True(t, foundShelvedHit)

	// 5. GetWorkAudioManifest.
	manResp := doJSON(http.MethodGet, "/api/v1/works/"+imp.WorkID+"/audio", nil)
	defer manResp.Body.Close()
	require.Equal(t, http.StatusOK, manResp.StatusCode)
	var man struct {
		WorkID        string `json:"workId"`
		BookHash      string `json:"bookHash"`
		SourceID      string `json:"sourceId"`
		TotalChapters int    `json:"totalChapters"`
		Chapters      []struct {
			Index      int    `json:"index"`
			Title      string `json:"title"`
			ChapterURL string `json:"chapterUrl"`
		} `json:"chapters"`
	}
	require.NoError(t, json.NewDecoder(manResp.Body).Decode(&man))
	require.Equal(t, 2, man.TotalChapters)
	require.Equal(t, audio1ID, man.SourceID)
	require.Equal(t, "第一集 MP3", man.Chapters[0].Title)

	// 6. Resolve chapter 0 (singleflight + 3-min cache + forceRefresh).
	resResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/chapters/0/resolve", map[string]any{})
	defer resResp.Body.Close()
	require.Equal(t, http.StatusOK, resResp.StatusCode)
	var playback struct {
		AudioURL    string            `json:"audioUrl"`
		Method      string            `json:"method"`
		Headers     map[string]string `json:"headers"`
		MimeType    string            `json:"mimeType"`
		PreferRelay bool              `json:"preferRelay"`
		RelayURL    string            `json:"relayUrl"`
		ExpiresAt   int64             `json:"expiresAt"`
	}
	require.NoError(t, json.NewDecoder(resResp.Body).Decode(&playback))
	require.Equal(t, site.URL+"/media/ep1.mp3", playback.AudioURL)
	require.Equal(t, "audio/mpeg", playback.MimeType)
	require.Equal(t, site.URL+"/player", playback.Headers["Referer"])
	require.True(t, strings.HasPrefix(playback.RelayURL, "/api/v1/audio/stream/"))
	require.True(t, playback.ExpiresAt > time.Now().UnixMilli())
	require.Equal(t, int32(1), resolveHits.Load())

	// Cached resolve does not hit upstream again.
	resCached := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/chapters/0/resolve", nil)
	_ = resCached.Body.Close()
	require.Equal(t, http.StatusOK, resCached.StatusCode)
	require.Equal(t, int32(1), resolveHits.Load())

	// forceRefresh bypasses cache.
	resForced := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/chapters/0/resolve", map[string]any{"forceRefresh": true})
	_ = resForced.Body.Close()
	require.Equal(t, http.StatusOK, resForced.StatusCode)
	require.Equal(t, int32(2), resolveHits.Load())

	// 7. Stream endpoint (public token auth, no Bearer header!): invalid token -> 403, Range -> 206, HEAD -> 200.
	badStreamResp, err := http.Get(apiSrv.URL + "/api/v1/audio/stream/invalid.token")
	require.NoError(t, err)
	_ = badStreamResp.Body.Close()
	require.Equal(t, http.StatusForbidden, badStreamResp.StatusCode)

	rngReq, err := http.NewRequest(http.MethodGet, apiSrv.URL+playback.RelayURL, nil)
	require.NoError(t, err)
	rngReq.Header.Set("Range", "bytes=0-3")
	rngResp, err := http.DefaultClient.Do(rngReq)
	require.NoError(t, err)
	rngBody, _ := io.ReadAll(rngResp.Body)
	_ = rngResp.Body.Close()
	require.Equal(t, http.StatusPartialContent, rngResp.StatusCode)
	require.Equal(t, "ID3A", string(rngBody))
	require.Equal(t, "cross-origin", rngResp.Header.Get("Cross-Origin-Resource-Policy"))
	require.Equal(t, "private, max-age=300", rngResp.Header.Get("Cache-Control"))
	require.Equal(t, site.URL+"/player", lastAudioReferer.Load())

	headReq, err := http.NewRequest(http.MethodHead, apiSrv.URL+playback.RelayURL, nil)
	require.NoError(t, err)
	headResp, err := http.DefaultClient.Do(headReq)
	require.NoError(t, err)
	_ = headResp.Body.Close()
	require.Equal(t, http.StatusOK, headResp.StatusCode)
	require.Equal(t, "cross-origin", headResp.Header.Get("Cross-Origin-Resource-Policy"))

	// 8. HLS .m3u8 rewrite.
	hlsResResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/chapters/1/resolve", nil)
	defer hlsResResp.Body.Close()
	require.Equal(t, http.StatusOK, hlsResResp.StatusCode)
	var hlsPlayback struct {
		RelayURL string `json:"relayUrl"`
		MimeType string `json:"mimeType"`
	}
	require.NoError(t, json.NewDecoder(hlsResResp.Body).Decode(&hlsPlayback))
	require.Equal(t, "application/vnd.apple.mpegurl", hlsPlayback.MimeType)

	m3u8Resp, err := http.Get(apiSrv.URL + hlsPlayback.RelayURL)
	require.NoError(t, err)
	m3u8Bytes, _ := io.ReadAll(m3u8Resp.Body)
	_ = m3u8Resp.Body.Close()
	require.Equal(t, http.StatusOK, m3u8Resp.StatusCode)
	require.Equal(t, "application/vnd.apple.mpegurl", m3u8Resp.Header.Get("Content-Type"))
	require.Equal(t, "cross-origin", m3u8Resp.Header.Get("Cross-Origin-Resource-Policy"))
	playlistText := string(m3u8Bytes)
	require.NotContains(t, playlistText, `URI="key.bin"`)
	require.NotContains(t, playlistText, "\nseg0.ts\n")
	require.Contains(t, playlistText, `URI="/api/v1/audio/stream/`)

	// Follow rewritten segment token.
	var segURL string
	for _, ln := range strings.Split(playlistText, "\n") {
		if strings.HasPrefix(ln, "/api/v1/audio/stream/") {
			segURL = strings.TrimSpace(ln)
			break
		}
	}
	require.NotEmpty(t, segURL)
	segResp, err := http.Get(apiSrv.URL + segURL)
	require.NoError(t, err)
	segGot, _ := io.ReadAll(segResp.Body)
	_ = segResp.Body.Close()
	require.Equal(t, http.StatusOK, segResp.StatusCode)
	require.Equal(t, tsSegBytes, segGot)

	// 9. check-update refreshes audio TOC without downloading audio or building EPUB.
	tocUpdated.Store(true)
	updResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/check-update", nil)
	defer updResp.Body.Close()
	updBody, _ := io.ReadAll(updResp.Body)
	require.Equal(t, http.StatusOK, updResp.StatusCode, string(updBody))
	var upd struct {
		Updated     bool   `json:"updated"`
		OldChapters int    `json:"oldChapters"`
		NewChapters int    `json:"newChapters"`
		BookHash    string `json:"bookHash"`
	}
	require.NoError(t, json.Unmarshal(updBody, &upd))
	require.True(t, upd.Updated)
	require.Equal(t, 2, upd.OldChapters)
	require.Equal(t, 3, upd.NewChapters)
	require.Equal(t, imp.BookHash, upd.BookHash)

	// Resolve chapter 2 (pointing to non-whitelisted loopback 127.0.0.1:1) must be SSRF-blocked (403).
	ssrfResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/chapters/2/resolve", nil)
	_ = ssrfResp.Body.Close()
	require.Equal(t, http.StatusForbidden, ssrfResp.StatusCode)

	// 10. switch-source rejects text source (422) and accepts audio2.
	badSw := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/switch-source", map[string]any{
		"sourceId": text1ID,
		"bookUrl":  site.URL + "/text/book/1",
	})
	_ = badSw.Body.Close()
	require.Equal(t, http.StatusUnprocessableEntity, badSw.StatusCode)

	swResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/audio/switch-source", map[string]any{
		"sourceId": audio2ID,
		"bookUrl":  site.URL + "/audio2/book/1",
	})
	defer swResp.Body.Close()
	require.Equal(t, http.StatusOK, swResp.StatusCode)
	var swMan struct {
		SourceID      string `json:"sourceId"`
		TotalChapters int    `json:"totalChapters"`
		Chapters      []struct {
			Title string `json:"title"`
		} `json:"chapters"`
	}
	require.NoError(t, json.NewDecoder(swResp.Body).Decode(&swMan))
	require.Equal(t, audio2ID, swMan.SourceID)
	require.Equal(t, 1, swMan.TotalChapters)
	require.Equal(t, "备源第1集", swMan.Chapters[0].Title)

	// 11. CheckLegadoSourcesSSE deep mode on audio1 validates AudioChapter.
	chkResp := doJSON(http.MethodPost, "/api/v1/legado/sources/check", map[string]any{
		"ids":            []string{audio1ID},
		"keyword":        "三体",
		"timeoutSeconds": 30,
		"checkDomain":    true,
		"checkSearch":    true,
		"checkDiscovery": false,
		"checkInfo":      true,
		"checkCategory":  true,
		"checkContent":   true,
	})
	chkEvts := parseSSEEvents(t, chkResp.Body)
	_ = chkResp.Body.Close()
	require.Equal(t, http.StatusOK, chkResp.StatusCode)
	var chkDone struct {
		Total  int `json:"total"`
		Passed int `json:"passed"`
		Failed int `json:"failed"`
	}
	for _, ev := range chkEvts {
		if ev.Event == "done" {
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &chkDone))
		}
	}
	require.Equal(t, 1, chkDone.Total)
	require.Equal(t, 1, chkDone.Passed)
	require.Equal(t, 0, chkDone.Failed)

	// 12. rescrape on audiobook refreshes metadata + TOC cleanly.
	rescResp := doJSON(http.MethodPost, "/api/v1/works/"+imp.WorkID+"/rescrape", nil)
	defer rescResp.Body.Close()
	rescBody, _ := io.ReadAll(rescResp.Body)
	require.Equal(t, http.StatusOK, rescResp.StatusCode, string(rescBody))
}
