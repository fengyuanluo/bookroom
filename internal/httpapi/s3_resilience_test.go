package httpapi_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/testutil"
)

func TestS3Resilience307Headers(t *testing.T) {
	e, fake := newS3Env(t, "")
	c := noRedirectClient()
	var b api.Book
	e.expect(e.upload(e.admin, testutil.WriteFile(t, t.TempDir(), "网文.txt", []byte(strings.Repeat("正文内容\n", 500)))), 201, &b)
	fake.ResetCounters()

	do := func(m, p string, h ...string) *http.Response {
		r, _ := http.NewRequest(m, e.srv.URL+p, nil)
		r.Header.Set("Authorization", "Bearer "+e.admin)
		for i := 0; i < len(h); i += 2 {
			r.Header.Set(h[i], h[i+1])
		}
		resp, err := c.Do(r)
		require.NoError(t, err)
		return resp
	}

	p := "/api/v1/books/" + b.Hash + "/file"
	r := do("GET", p, "Origin", "http://tauri.localhost", "Accept-Encoding", "gzip")
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	require.Equal(t, http.StatusTemporaryRedirect, r.StatusCode)
	require.Empty(t, body)
	require.Empty(t, r.Header.Get("Content-Encoding"))
	require.NotEmpty(t, r.Header.Get("Access-Control-Allow-Origin"))
	require.Contains(t, strings.Join(r.Header.Values("Vary"), ","), "Origin", "Vary: Origin from CORS middleware must survive 307")

	rRange := do("GET", p, "Range", "bytes=0-9")
	rRange.Body.Close()
	require.Equal(t, http.StatusTemporaryRedirect, rRange.StatusCode)

	r304 := do("GET", p, "If-None-Match", `W/"`+b.Hash+`"`, "Accept-Encoding", "gzip")
	r304.Body.Close()
	require.Equal(t, http.StatusNotModified, r304.StatusCode)

	h := do("HEAD", p, "Range", "bytes=0-9", "Accept-Encoding", "gzip")
	h.Body.Close()
	require.Equal(t, http.StatusOK, h.StatusCode)

	h304 := do("HEAD", p, "If-None-Match", `"`+b.Hash+`"`)
	h304.Body.Close()
	require.Equal(t, http.StatusNotModified, h304.StatusCode)

	require.Zero(t, fake.CountRequests("", ""), "no S3 traffic from VPS during 307/304/HEAD")
}
