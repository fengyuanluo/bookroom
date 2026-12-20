package legado_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

func TestAudioChapterResolutionOptionsMainJSAndSSRF(t *testing.T) {
	ctx := context.Background()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ch/direct":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"https://cdn.example.com/audio/ep1.mp3"}`))
		case "/ch/relative-opts":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"/stream/ep2.m3u8,{\"headers\":{\"Referer\":\"https://audio.example.com/player\"},\"method\":\"POST\"}"}`))
		case "/ch/replace":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"BADPREFIX:https://cdn.example.com/track.m4a"}`))
		case "/ch/ssrf":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"http://127.0.0.1:9999/secret.mp3"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	su, err := url.Parse(srv.URL)
	require.NoError(t, err)

	// Trusted engine with explicit host allows srv.URL while still blocking other loopback ports.
	eng := legado.NewEngine([]string{su.Host})

	srcDirect := &legado.BookSource{
		BookSourceURL:    srv.URL,
		BookSourceName:   "Audio Direct",
		BookSourceType:   legado.SourceTypeAudio,
		Enabled:          true,
		EnabledCookieJar: true,
		IsTrusted:        true,
		Header:           `{"User-Agent":"LegadoAudio/1.0"}`,
		RuleContent: &legado.ContentRule{
			Content: "$.url",
		},
	}
	resDirect, err := eng.AudioChapter(ctx, srcDirect, srv.URL+"/ch/direct", "")
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.com/audio/ep1.mp3", resDirect.AudioURL)
	require.Equal(t, http.MethodGet, resDirect.Method)
	require.Equal(t, "audio/mpeg", resDirect.MimeType)
	require.Equal(t, "LegadoAudio/1.0", resDirect.Headers["User-Agent"])
	require.False(t, resDirect.PreferRelay)

	// Relative URL + ,{"headers":{...},"method":"POST"} + CookieJar cookie attached (same-origin) => PreferRelay=true.
	srcRel := *srcDirect
	srcRel.Cookies = map[string]string{su.Host: "sid=abc123"}
	resRel, err := eng.AudioChapter(ctx, &srcRel, srv.URL+"/ch/relative-opts", "")
	require.NoError(t, err)
	require.Equal(t, srv.URL+"/stream/ep2.m3u8", resRel.AudioURL)
	require.Equal(t, http.MethodPost, resRel.Method)
	require.Equal(t, "application/vnd.apple.mpegurl", resRel.MimeType)
	require.Equal(t, "https://audio.example.com/player", resRel.Headers["Referer"])
	require.Equal(t, "sid=abc123", resRel.Headers["Cookie"])
	require.Equal(t, "LegadoAudio/1.0", resRel.Headers["User-Agent"])
	require.True(t, resRel.PreferRelay)

	// Inline replaceRegex strips prefix before UrlOption parsing.
	srcReplace := *srcDirect
	srcReplace.RuleContent = &legado.ContentRule{
		Content:      "$.url",
		ReplaceRegex: "##^BADPREFIX:##",
	}
	resReplace, err := eng.AudioChapter(ctx, &srcReplace, srv.URL+"/ch/replace", "")
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.com/track.m4a", resReplace.AudioURL)
	require.Equal(t, "audio/mp4", resReplace.MimeType)

	// mainJs getContent returning URL with options.
	srcJS := &legado.BookSource{
		BookSourceURL:  srv.URL,
		BookSourceName: "Audio MainJS",
		BookSourceType: legado.SourceTypeAudio,
		Enabled:        true,
		IsTrusted:      true,
		MainJS: `function getContent(chapter, book, nextUrl) {
			return "https://cdn.example.com/js/" + chapter.url + ".flac,{\"headers\":{\"Referer\":\"https://js.example.com/\"}}";
		}`,
	}
	resJS, err := eng.AudioChapter(ctx, srcJS, "ep42", "")
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.com/js/ep42.flac", resJS.AudioURL)
	require.Equal(t, "audio/flac", resJS.MimeType)
	require.Equal(t, "https://js.example.com/", resJS.Headers["Referer"])

	// SSRF target validation blocks non-whitelisted loopback URLs even for trusted sources.
	_, err = eng.AudioChapter(ctx, srcDirect, srv.URL+"/ch/ssrf", "")
	require.Error(t, err)
	require.True(t, netutil.IsBlocked(err), "expected netutil block, got %v", err)
}

func TestInferAudioMimeType(t *testing.T) {
	cases := map[string]string{
		"/a/b.m3u8": "application/vnd.apple.mpegurl",
		"/a/b.mp3":  "audio/mpeg",
		"/a/b.m4a":  "audio/mp4",
		"/a/b.aac":  "audio/aac",
		"/a/b.ogg":  "audio/ogg",
		"/a/b.oga":  "audio/ogg",
		"/a/b.opus": "audio/opus",
		"/a/b.wav":  "audio/wav",
		"/a/b.flac": "audio/flac",
		"/a/b.bin":  "",
	}
	for p, want := range cases {
		require.Equal(t, want, legado.InferAudioMimeType(p), p)
	}
}
