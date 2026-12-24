package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	"bookroom/internal/netutil"
	"bookroom/internal/serial"
)

func TestAuditSrvC_AudioGrantsTransportHLSAndHeaders(t *testing.T) {
	// S7-04: 9000-segment playlist uses O(1) LRU slot and never evicts unrelated grants.
	s := &Server{
		audioGrants: newAudioGrantStore("audit-srv-c-secret-0123456789"),
		audioHTTP:   newAudioStreamHTTP(true, nil),
	}
	victimTok, err := s.audioGrants.mint(audioStreamGrant{
		URL:       "https://victim.example/track.mp3",
		Method:    http.MethodGet,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	for i := 0; i < 9000; i++ {
		fmt.Fprintf(&pl, "#EXTINF:1.0,\ns%d.ts\n", i)
	}
	baseU, _ := url.Parse("https://audio.example/live/index.m3u8")
	parent := audioStreamGrant{
		URL: baseU.String(),
		Headers: map[string]string{
			"Authorization": "Bearer secret",
			"X-Api-Key":     "k1",
			"X-Auth-Token":  "t1",
			"Referer":       "https://audio.example/private",
			"User-Agent":    "BookRoom/1.0",
		},
		ExpiresAt: time.Now().Add(time.Hour),
	}
	rewritten, err := s.rewriteM3U8Playlist(baseU, parent, pl.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.audioGrants.verify(victimTok); !ok {
		t.Fatalf("large m3u8 playlist evicted unrelated victim token")
	}
	var firstTok string
	for _, ln := range strings.Split(rewritten, "\n") {
		if strings.HasPrefix(ln, "/api/v1/audio/stream/") {
			firstTok = strings.TrimPrefix(ln, "/api/v1/audio/stream/")
			break
		}
	}
	if firstTok == "" {
		t.Fatalf("missing rewritten segment token")
	}
	if _, ok := s.audioGrants.verify(firstTok); !ok {
		t.Fatalf("playlist first segment token invalid")
	}

	// S7-06: audioStreamHTTP transport has explicit ResponseHeaderTimeout and MaxConnsPerHost.
	ah := newAudioStreamHTTP(false, nil)
	tr := ah.untrusted.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout <= 0 || tr.MaxConnsPerHost <= 0 {
		t.Fatalf("missing audio transport limits: ResponseHeaderTimeout=%v MaxConnsPerHost=%d", tr.ResponseHeaderTimeout, tr.MaxConnsPerHost)
	}

	// S7-07: cross-origin m3u8 strips sensitive headers and rejects userinfo URIs.
	crossRaw := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://user:pass@other.example/k\"\nhttps://other.example/seg.ts\n"
	crossOut, err := s.rewriteM3U8Playlist(baseU, parent, crossRaw)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(crossOut), "\n")
	if strings.Contains(lines[1], "/api/v1/audio/stream/") {
		t.Fatalf("userinfo URI must not be minted: %s", lines[1])
	}
	segTok := strings.TrimPrefix(lines[2], "/api/v1/audio/stream/")
	segGrant, ok := s.audioGrants.verify(segTok)
	if !ok {
		t.Fatalf("cross-origin segment token failed verification")
	}
	for _, h := range []string{"Authorization", "X-Api-Key", "X-Auth-Token", "Referer"} {
		if segGrant.Headers[h] != "" {
			t.Fatalf("cross-origin segment leaked header %s=%q", h, segGrant.Headers[h])
		}
	}
	if segGrant.Headers["User-Agent"] != "BookRoom/1.0" {
		t.Fatalf("safe User-Agent should be preserved")
	}

	// S7-08: Range stripped on .m3u8 and 206 Partial Content is never rewritten as 200 OK.
	var sawRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRange = r.Header.Get("Range")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("#EXTM3U\nseg.ts"))
	}))
	defer srv.Close()
	tok, err := s.audioGrants.mint(audioStreamGrant{URL: srv.URL + "/list.m3u8", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(rec)
	gc.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audio/stream/"+tok, nil)
	gc.Request.Header.Set("Range", "bytes=0-10")
	writer, err := s.serveAudioStream(gc, tok, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer(rec); err != nil {
		t.Fatal(err)
	}
	if sawRange != "" {
		t.Fatalf("Range header was forwarded to .m3u8 upstream: %q", sawRange)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("206 Partial Content .m3u8 must not be rewritten as 200 OK")
	}
}

func TestAuditSrvC_HostBreakerImportFetchAndContracts(t *testing.T) {
	// S7-09: empty host never trips, and tripped host recovers after cooldown half-open probe.
	now := time.Now()
	b := newHostBreaker(3)
	b.cooldown = 10 * time.Second
	b.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		b.record("", singleCheckResult{InvalidGroups: []string{"网站失效"}})
	}
	if b.isTripped("") {
		t.Fatalf("empty host should never trip hostBreaker")
	}
	for i := 0; i < 3; i++ {
		b.record("shared.example", singleCheckResult{InvalidGroups: []string{"网站失效"}})
	}
	if !b.isTripped("shared.example") {
		t.Fatalf("expected host to trip after threshold")
	}
	now = now.Add(11 * time.Second)
	if b.isTripped("shared.example") {
		t.Fatalf("expected half-open probe admission after cooldown")
	}
	if !b.isTripped("shared.example") {
		t.Fatalf("second concurrent request during half-open probe should stay tripped")
	}
	b.record("shared.example", singleCheckResult{Ok: true})
	if b.isTripped("shared.example") {
		t.Fatalf("successful half-open probe should close breaker")
	}

	// S7-11 & S7-12: untrusted plain HTTP strips headers; untrusted guard blocks port 8080.
	var leakedAuth string
	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mirrorSrv.Close()
	fLoop := NewImportFetcher(ImportFetchOptions{AllowLoopback: true})
	resp, _ := fLoop.FetchBookStream(context.Background(), importFetchRequest{
		URL:      mirrorSrv.URL + "/a.epub",
		Headers:  map[string]string{"Authorization": "Bearer secret"},
		MaxBytes: 1 << 20,
	})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if leakedAuth != "" {
		t.Fatalf("untrusted plain HTTP leaked Authorization: %q", leakedAuth)
	}
	fProd := NewImportFetcher(ImportFetchOptions{AllowLoopback: false})
	u8080, _ := url.Parse("http://1.1.1.1:8080/cover.png")
	if err := fProd.guard.ValidateURL(u8080); err == nil {
		t.Fatalf("untrusted ImportFetcher guard must reject port 8080")
	}

	// E1-05: mapWorkerErr deduplicates repeated ErrBlocked prefixes.
	nested := fmt.Errorf("%w: %s", netutil.ErrBlocked, "netutil: target address not allowed: fetch blocked: ssrfnet: target address not allowed: netutil: target address not allowed: loopback")
	ae, ok := apperr.As(mapWorkerErr(nested))
	if !ok || strings.Count(ae.Detail, netutil.ErrBlocked.Error()) != 1 {
		t.Fatalf("mapWorkerErr duplicated ErrBlocked prefix: %v", ae)
	}

	// BR-XST-004: sseErrorCode normalizes hyphenated internal codes while keeping explicit snake_case codes.
	if got := sseErrorCode(apperr.New(http.StatusNotFound, "not-found", "x")); got != "not_found" {
		t.Fatalf("expected not_found, got %q", got)
	}
	if got := sseErrorCode(apperr.New(http.StatusServiceUnavailable, "no_available_credential", "x")); got != "no_available_credential" {
		t.Fatalf("expected no_available_credential preserved, got %q", got)
	}

	// BR-XST-005: sanitizeLoginActionMessage strips internal URLs and truncates.
	msg := sanitizeLoginActionMessage("login failed at http://127.0.0.1:8080/internal/secret and " + strings.Repeat("x", 600))
	if strings.Contains(msg, "127.0.0.1") || len(msg) > 500 {
		t.Fatalf("login action message not sanitized/truncated: len=%d msg=%q", len(msg), msg)
	}

	// S5-09: empty-URL draft requires matching normalized title as well as index.
	if draftMatchesChapter(serial.ChapterInput{Index: 0, Title: "Chapter One", URL: ""}, legado.Chapter{Index: 0, Title: "Chapter Two", URL: ""}) {
		t.Fatalf("empty-URL draft matched mismatched title")
	}
	if !draftMatchesChapter(serial.ChapterInput{Index: 0, Title: "  Chapter   One ", URL: ""}, legado.Chapter{Index: 0, Title: "chapter one", URL: ""}) {
		t.Fatalf("empty-URL draft failed to match normalized title")
	}
}
