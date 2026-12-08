package httpapi_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// regression: FE-A1 — static assets under /_next/static/* are immutable while HTML shells, sw.js, and manifests revalidate.
func TestWebDirStaticCacheHeaders(t *testing.T) {
	web := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(web, "_next", "static", "chunks"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(web, "_next", "static", "css"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(web, "library"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(web, "images"), 0o755))

	write := func(rel, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(web, filepath.FromSlash(rel)), []byte(body), 0o644))
	}
	write("index.html", "<html>root</html>")
	write("reader.html", "<html>reader</html>")
	write("library/index.html", "<html>library</html>")
	write("sw.js", "self.addEventListener('fetch',()=>{});")
	write("manifest.json", `{"name":"Readest"}`)
	write("images/logo.png", "pngbytes")
	write("_next/static/chunks/main-abc123.js", "console.log('app');")
	write("_next/static/css/app-def456.css", "body{}")
	write("_next/static/trap.html", "<html>trap</html>")
	require.NoError(t, os.Symlink(filepath.Join(web, "index.html"), filepath.Join(web, "_next", "static", "chunks", "index-link.js")))

	e := newEnv(t)
	e.deps.Cfg.WebDir = web
	srv := newServer(t, e)

	cases := []struct {
		name      string
		method    string
		path      string
		wantCode  int
		wantCache string
	}{
		{
			name:      "hashed next chunk JS is immutable",
			method:    http.MethodGet,
			path:      "/_next/static/chunks/main-abc123.js",
			wantCode:  http.StatusOK,
			wantCache: "public, max-age=31536000, immutable",
		},
		{
			name:      "hashed next CSS HEAD keeps immutable",
			method:    http.MethodHead,
			path:      "/_next/static/css/app-def456.css",
			wantCode:  http.StatusOK,
			wantCache: "public, max-age=31536000, immutable",
		},
		{
			name:      "root index shell is non-immutable",
			method:    http.MethodGet,
			path:      "/",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "next export html route is non-immutable",
			method:    http.MethodGet,
			path:      "/reader",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "nested index route is non-immutable",
			method:    http.MethodGet,
			path:      "/library/",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "service worker is non-immutable",
			method:    http.MethodGet,
			path:      "/sw.js",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "manifest is non-immutable",
			method:    http.MethodGet,
			path:      "/manifest.json",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "unhashed asset outside _next/static is non-immutable",
			method:    http.MethodGet,
			path:      "/images/logo.png",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "spa fallback for unknown route stays non-immutable",
			method:    http.MethodGet,
			path:      "/_next/static/missing-extensionless",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "html inside _next/static is never immutable",
			method:    http.MethodGet,
			path:      "/_next/static/trap.html",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:      "symlink from _next/static back to index.html is never immutable",
			method:    http.MethodGet,
			path:      "/_next/static/chunks/index-link.js",
			wantCode:  http.StatusOK,
			wantCache: "no-cache",
		},
		{
			name:     "missing hashed asset stays 404",
			method:   http.MethodGet,
			path:     "/_next/static/chunks/nope-000000.js",
			wantCode: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv+tc.path, nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()

			assert.Equal(t, tc.wantCode, resp.StatusCode)
			if tc.wantCode == http.StatusOK {
				assert.Equal(t, tc.wantCache, resp.Header.Get("Cache-Control"))
				assert.Equal(t, "same-origin", resp.Header.Get("Cross-Origin-Opener-Policy"))
				assert.Equal(t, "require-corp", resp.Header.Get("Cross-Origin-Embedder-Policy"))
				assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
			}
		})
	}
}
