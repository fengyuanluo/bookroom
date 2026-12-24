package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/packager"
	"bookroom/internal/serial"
	"bookroom/internal/store"
)

func TestR2_S1_01_AudioStreamIsolatedFromPreAuthSem(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{
		audioGrants:    newAudioGrantStore("r2-s1-01-secret-0123456789abcdef"),
		audioHTTP:      newAudioStreamHTTP(true, nil),
		preAuthSem:     make(chan struct{}, preAuthMaxConcurrent),
		audioStreamSem: make(chan struct{}, audioStreamMaxConcurrent),
	}

	assert.False(t, isPreAuthRoute(http.MethodGet, "/api/v1/audio/stream/:token"))
	assert.False(t, isPreAuthRoute(http.MethodGet, "/api/v1/audio/stream/abc"))
	assert.True(t, isPreAuthRoute(http.MethodPost, "/api/v1/auth/login"))
	assert.True(t, isAudioStreamRoute(http.MethodGet, "/api/v1/audio/stream/:token"))
	assert.True(t, isAudioStreamRoute(http.MethodHead, "/api/v1/audio/stream/abc"))

	r := gin.New()
	r.Use(s.limitBody)
	r.GET("/api/v1/audio/stream/:token", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.POST("/api/v1/auth/login", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Saturate all audioStreamSem slots.
	for range audioStreamMaxConcurrent {
		s.audioStreamSem <- struct{}{}
	}
	defer func() {
		for range audioStreamMaxConcurrent {
			<-s.audioStreamSem
		}
	}()

	// Audio stream requests get 429 when audioStreamSem is full.
	wAudio := httptest.NewRecorder()
	r.ServeHTTP(wAudio, httptest.NewRequest(http.MethodGet, "/api/v1/audio/stream/tok123", nil))
	assert.Equal(t, http.StatusTooManyRequests, wAudio.Code)

	// Auth login MUST remain completely unaffected!
	wLogin := httptest.NewRecorder()
	r.ServeHTTP(wLogin, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil))
	assert.Equal(t, http.StatusOK, wLogin.Code)

	// Invalid token returns 403 immediately in serveAudioStream without touching deadlines.
	gc, _ := gin.CreateTestContext(httptest.NewRecorder())
	gc.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audio/stream/invalid", nil)
	_, err := s.serveAudioStream(gc, "invalid", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired audio stream token")
}

func TestR2_S9_02_CrossOriginHLSRedirectStripsGrantHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{
		audioGrants: newAudioGrantStore("r2-s9-02-secret-0123456789abcdef"),
		audioHTTP:   newAudioStreamHTTP(true, nil),
	}

	var targetAuth, targetCookie, targetKey, targetUA string
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		targetCookie = r.Header.Get("Cookie")
		targetKey = r.Header.Get("X-Api-Key")
		targetUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:5.0,\nseg0.ts\n"))
	}))
	defer cdnSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdnSrv.URL+"/playlist/index.m3u8", http.StatusFound)
	}))
	defer originSrv.Close()

	tok, err := s.audioGrants.mint(audioStreamGrant{
		URL:    originSrv.URL + "/start.m3u8",
		Method: http.MethodGet,
		Headers: map[string]string{
			"Authorization": "Bearer super-secret-token",
			"Cookie":        "session=secret-cookie",
			"X-Api-Key":     "private-api-key",
			"User-Agent":    "BookRoom/Test",
		},
		ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(rec)
	gc.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audio/stream/"+tok, nil)
	writer, err := s.serveAudioStream(gc, tok, false)
	require.NoError(t, err)
	require.NoError(t, writer(rec))
	require.Equal(t, http.StatusOK, rec.Code)

	// Upstream redirect hop received no credentials.
	assert.Empty(t, targetAuth)
	assert.Empty(t, targetCookie)
	assert.Empty(t, targetKey)
	assert.Equal(t, "BookRoom/Test", targetUA)

	// Rewritten child segment grant MUST NOT inherit original credentials!
	var segTok string
	for _, ln := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(ln, "/api/v1/audio/stream/") {
			segTok = strings.TrimPrefix(ln, "/api/v1/audio/stream/")
			break
		}
	}
	require.NotEmpty(t, segTok)
	segGrant, ok := s.audioGrants.verify(segTok)
	require.True(t, ok)
	assert.Empty(t, segGrant.Headers["Authorization"])
	assert.Empty(t, segGrant.Headers["Cookie"])
	assert.Empty(t, segGrant.Headers["X-Api-Key"])
	assert.Equal(t, "BookRoom/Test", segGrant.Headers["User-Agent"])
	assert.Equal(t, cdnSrv.URL+"/playlist/seg0.ts", segGrant.URL)
}

func TestR2_S9_01_SerialChaptersHealthy(t *testing.T) {
	ctx := context.Background()
	sNil := &Server{}
	assert.False(t, sNil.serialChaptersHealthy(ctx, "wk_1", 1), "nil store must fail closed")

	st, err := store.Open(ctx, ":memory:")
	require.NoError(t, err)
	defer st.Close()
	s := &Server{Deps: Deps{Store: st}}

	// Insert parent work row to satisfy FK.
	_, err = st.W.ExecContext(ctx, `INSERT INTO works (id, title, authors, norm_title, norm_author, primary_hash, created_at, updated_at) VALUES ('wk_ok', 'T', '[]', 't', '', 'h_ok', 0, 0)`)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO works (id, title, authors, norm_title, norm_author, primary_hash, created_at, updated_at) VALUES ('wk_empty', 'T', '[]', 't', '', 'h_em', 0, 0)`)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO works (id, title, authors, norm_title, norm_author, primary_hash, created_at, updated_at) VALUES ('wk_badgz', 'T', '[]', 't', '', 'h_bg', 0, 0)`)
	require.NoError(t, err)

	goodXHTML, sum1 := packager.BuildChapterXHTML("第1章", "这是一段真实的正文内容。")
	goodGZ := serial.CompressChapterPayload(goodXHTML)
	emptyXHTML, sum2 := packager.BuildChapterXHTML("第1章", "   \n\t  ")

	_, err = st.W.ExecContext(ctx, `INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash) VALUES ('wk_ok', 0, '第1章', '', ?, ?)`, goodGZ, sum1)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash) VALUES ('wk_ok', 1, '第2章', '', ?, ?)`, goodXHTML, sum1)
	require.NoError(t, err)

	assert.True(t, s.serialChaptersHealthy(ctx, "wk_ok", 2))
	assert.False(t, s.serialChaptersHealthy(ctx, "wk_ok", 3))

	// Title-only boilerplate XHTML (no paragraph text) must be treated as unhealthy.
	_, err = st.W.ExecContext(ctx, `INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash) VALUES ('wk_empty', 0, '第1章', '', ?, ?)`, emptyXHTML, sum2)
	require.NoError(t, err)
	assert.False(t, s.serialChaptersHealthy(ctx, "wk_empty", 1))

	// Corrupt BRGZ: payload must be treated as unhealthy.
	_, err = st.W.ExecContext(ctx, `INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash) VALUES ('wk_badgz', 0, '第1章', '', ?, 'bad')`, []byte("BRGZ:not-valid-gzip"))
	require.NoError(t, err)
	assert.False(t, s.serialChaptersHealthy(ctx, "wk_badgz", 1))

	// Closed DB (query error) MUST fail closed (return false, not true).
	closedSt, err := store.Open(ctx, ":memory:")
	require.NoError(t, err)
	require.NoError(t, closedSt.Close())
	sClosed := &Server{Deps: Deps{Store: closedSt}}
	assert.False(t, sClosed.serialChaptersHealthy(ctx, "wk_ok", 1))
}
