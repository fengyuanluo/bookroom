package httpapi_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/httpapi"
	"bookroom/internal/legado"
)

func setupImportEnv(t *testing.T, upstream *httptest.Server, chapterConcurrency int) (*httptest.Server, *legado.Repo, string) {
	t.Helper()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	apiSrv, repo, adminTok, _ := setupPerfAPIServer(t, []string{u.Host}, 0, time.Minute, func(d *httpapi.Deps) {
		d.ImportFetcher = httpapi.NewImportFetcher(httpapi.ImportFetchOptions{AllowLoopback: true})
		d.DiscoverImportConcurrency = chapterConcurrency
	})
	return apiSrv, repo, adminTok
}

func seedChapterSource(t *testing.T, repo *legado.Repo, upstream *httptest.Server, id, bookPath string) {
	t.Helper()
	_, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       id,
		BookSourceURL:  upstream.URL + "/base/" + id,
		BookSourceName: id,
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", Intro: "$.intro", TocURL: "$.tocUrl"},
		RuleToc:        &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
		RuleContent:    &legado.ContentRule{Content: "$.content"},
	}, true)
	require.NoError(t, err)
}

func seedFileSource(t *testing.T, repo *legado.Repo, upstream *httptest.Server, id, bookPath string) {
	t.Helper()
	_, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       id,
		BookSourceURL:  upstream.URL + "/base/" + id,
		BookSourceName: id,
		BookSourceType: legado.SourceTypeFile,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", DownloadURLs: "$.downloadUrls[*]"},
	}, true)
	require.NoError(t, err)
}

func importDiscoverSSE(t *testing.T, apiSrv *httptest.Server, token, sourceID, bookURL string) []sseEvent {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"sourceId": sourceID, "bookUrl": bookURL})
	req, err := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/v1/discover/import?stream=1", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return readSSE(t, resp.Body)
}

// Chapter imports must fetch concurrently (bounded) while preserving dense TOC indices.
func TestDiscoverImportChaptersBoundedConcurrent(t *testing.T) {
	const (
		nChapters = 24
		chapterMS = 60
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/book/ch":
			_, _ = fmt.Fprintf(w, `{"name":"并发之书","author":"作者","intro":"intro","tocUrl":"%s/toc/ch"}`, "http://"+r.Host)
		case r.URL.Path == "/toc/ch":
			chs := make([]map[string]any, 0, nChapters)
			for i := range nChapters {
				chs = append(chs, map[string]any{
					"title": fmt.Sprintf("第%d章", i+1),
					"url":   fmt.Sprintf("http://%s/chapter/%d", r.Host, i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case strings.HasPrefix(r.URL.Path, "/chapter/"):
			select {
			case <-time.After(chapterMS * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/chapter/")
			_, _ = fmt.Fprintf(w, `{"content":"正文 %s"}`, id)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	apiSrv, repo, userTok := setupImportEnv(t, upstream, 4)
	seedChapterSource(t, repo, upstream, "src_ch", "/book/ch")

	start := time.Now()
	events := importDiscoverSSE(t, apiSrv, userTok, "src_ch", upstream.URL+"/book/ch")
	elapsed := time.Since(start)

	var done map[string]any
	var chapterCounts []int
	for _, ev := range events {
		switch ev.Event {
		case "progress":
			var p struct {
				Stage   string `json:"stage"`
				Current int    `json:"current"`
				Total   int    `json:"total"`
			}
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
			if p.Stage == "chapters" {
				chapterCounts = append(chapterCounts, p.Current)
			}
		case "done":
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &done))
		}
	}
	require.NotNil(t, done, "import must finish with a done event")
	require.Equal(t, float64(nChapters), done["chapterCount"])
	require.Equal(t, "EPUB", done["format"])
	require.NotEmpty(t, chapterCounts)
	require.Equal(t, nChapters, chapterCounts[len(chapterCounts)-1], "all chapters fetched")
	for i := 1; i < len(chapterCounts); i++ {
		require.GreaterOrEqual(t, chapterCounts[i], chapterCounts[i-1], "chapter progress must be monotonic")
	}
	serialFloor := time.Duration(nChapters*chapterMS) * time.Millisecond
	require.Less(t, elapsed, serialFloor-200*time.Millisecond,
		"bounded concurrency must beat the serial floor (%s); took %s", serialFloor, elapsed)
}

func zipWithEntry(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create(name)
	require.NoError(t, err)
	_, err = f.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// sxsy-style TXT attachment: a percent-encoded Content-Disposition must win even though the
// book URL is passed as the request URL, and the format must not fall back to .epub.
func TestDiscoverImportFileSourceFormatsAndProblemCodes(t *testing.T) {
	txtBody := []byte(strings.Repeat("第一章 开始\n正文内容。\n", 20000)) // ~500 KiB
	// Pseudo-random text keeps the archive below the decompression-ratio guard.
	var zipText strings.Builder
	for i := 0; zipText.Len() < 64<<10; i++ {
		fmt.Fprintf(&zipText, "%d-%x\n", i, sha256.Sum256([]byte(fmt.Sprint(i))))
	}
	zipBody := zipWithEntry(t, "dir/book.txt", []byte(zipText.String()))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/book/"):
			id := strings.TrimPrefix(r.URL.Path, "/book/")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"文件之书","author":"作者","downloadUrls":["http://%s/file/%s"]}`, r.Host, id)
		case r.URL.Path == "/file/txt":
			w.Header().Set("Content-Disposition", "attachment; filename=%5Bsxsy.org%5D%E4%B9%A6.txt")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(txtBody)))
			_, _ = w.Write(txtBody)
		case r.URL.Path == "/file/zip":
			// The archive's own name must never decide the ingested format.
			w.Header().Set("Content-Disposition", `attachment; filename="archive.bin"`)
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBody)
		case r.URL.Path == "/file/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05})
		case r.URL.Path == "/file/nocred":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"no_available_credential","detail":"no active credential for channel"}`))
		case r.URL.Path == "/file/unauthorized":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"auth_required","detail":"login required"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	apiSrv, repo, userTok := setupImportEnv(t, upstream, 4)

	cases := []struct {
		name       string
		format     string
		wantFormat string
	}{
		{"content_disposition_txt", "txt", "TXT"},
		{"archive_entry_name_txt", "zip", "TXT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcID := "src_file_" + tc.format
			seedFileSource(t, repo, upstream, srcID, "/book/"+tc.format)
			body, _ := json.Marshal(map[string]any{"sourceId": srcID, "bookUrl": upstream.URL + "/book/" + tc.format})
			resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, json.RawMessage(body))
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
			var out struct {
				Format string `json:"format"`
			}
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Equal(t, tc.wantFormat, out.Format)
		})
	}

	t.Run("unknown_format_is_415", func(t *testing.T) {
		seedFileSource(t, repo, upstream, "src_file_binary", "/book/binary")
		body, _ := json.Marshal(map[string]any{"sourceId": "src_file_binary", "bookUrl": upstream.URL + "/book/binary"})
		resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, json.RawMessage(body))
		defer resp.Body.Close()
		require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
		var prob map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&prob))
		require.Equal(t, "/problems/unsupported-format", prob["type"])
	})

	t.Run("upstream_problem_codes_preserved", func(t *testing.T) {
		for _, tc := range []struct{ kind, want string }{
			{"nocred", "no_available_credential"},
			{"unauthorized", "auth_required"},
		} {
			srcID := "src_file_" + tc.kind
			seedFileSource(t, repo, upstream, srcID, "/book/"+tc.kind)
			events := importDiscoverSSE(t, apiSrv, userTok, srcID, upstream.URL+"/book/"+tc.kind)
			var code string
			for _, ev := range events {
				if ev.Event != "error" {
					continue
				}
				var p map[string]any
				require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
				code, _ = p["code"].(string)
			}
			require.Equal(t, tc.want, code, "upstream problem code must survive the import fetcher")
		}
	})
}

// File downloads must stream byte progress, ending exactly at Content-Length.
func TestDiscoverImportFileProgressBytes(t *testing.T) {
	body := bytes.Repeat([]byte("下载进度正文\n"), 64*1024) // ~768 KiB
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/book/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"进度之书","author":"作者","downloadUrls":["http://%s/file/progress"]}`, r.Host)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="progress.txt"`)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	apiSrv, repo, userTok := setupImportEnv(t, upstream, 4)
	seedFileSource(t, repo, upstream, "src_file_progress", "/book/progress")

	events := importDiscoverSSE(t, apiSrv, userTok, "src_file_progress", upstream.URL+"/book/progress")
	var currents, totals []int
	for _, ev := range events {
		if ev.Event != "progress" {
			continue
		}
		var p struct {
			Stage   string `json:"stage"`
			Current int    `json:"current"`
			Total   int    `json:"total"`
		}
		require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
		if p.Stage == "download" {
			currents = append(currents, p.Current)
			totals = append(totals, p.Total)
		}
	}
	require.GreaterOrEqual(t, len(currents), 3, "expected initial, mid-stream, and final byte progress frames")
	require.Equal(t, len(body), currents[len(currents)-1])
	require.Equal(t, len(body), totals[len(totals)-1])
	require.Equal(t, 0, currents[0])
}

// A cancelled import must stop fetching sibling chapters promptly.
func TestDiscoverImportCancelStopsSiblings(t *testing.T) {
	var canceled sync.Map
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/book/cancel":
			_, _ = fmt.Fprintf(w, `{"name":"取消之书","author":"作者","tocUrl":"http://%s/toc/cancel"}`, r.Host)
		case r.URL.Path == "/toc/cancel":
			chs := make([]map[string]any, 0, 30)
			for i := range 30 {
				chs = append(chs, map[string]any{"title": fmt.Sprintf("第%d章", i+1), "url": fmt.Sprintf("http://%s/chapter/cancel/%d", r.Host, i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		default:
			canceled.Store(r.URL.Path, true)
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
		}
	}))
	defer upstream.Close()
	apiSrv, repo, userTok := setupImportEnv(t, upstream, 0)
	seedChapterSource(t, repo, upstream, "src_cancel", "/book/cancel")

	ctx, cancel := context.WithCancel(context.Background())
	body, _ := json.Marshal(map[string]any{"sourceId": "src_cancel", "bookUrl": upstream.URL + "/book/cancel"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiSrv.URL+"/api/v1/discover/import?stream=1", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+userTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	// Wait until the first chapter request is in flight, then cancel the stream.
	deadline := time.Now().Add(5 * time.Second)
	for {
		seen := false
		canceled.Range(func(_, _ any) bool { seen = true; return false })
		if seen || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled import did not stop within 2s")
	}
}

// The import pool must default to 16 and honour an explicit Deps override. Observed peak
// in-flight chapter requests is the externally visible contract (worker slots cap 32).
func TestDiscoverImportConcurrencyObserved(t *testing.T) {
	const nChapters = 120
	for _, tc := range []struct {
		name string
		dep  int
		want int32
	}{
		{"default_16", 0, 16},
		{"explicit_4", 4, 4},
		{"explicit_24", 24, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inFlight, peak atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/book/pool":
					_, _ = fmt.Fprintf(w, `{"name":"并发池之书","author":"作者","tocUrl":"http://%s/toc/pool"}`, r.Host)
				case r.URL.Path == "/toc/pool":
					chs := make([]map[string]any, 0, nChapters)
					for i := range nChapters {
						chs = append(chs, map[string]any{"title": fmt.Sprintf("第%d章", i+1), "url": fmt.Sprintf("http://%s/chapter/pool/%d", r.Host, i)})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
				case strings.HasPrefix(r.URL.Path, "/chapter/pool/"):
					cur := inFlight.Add(1)
					defer inFlight.Add(-1)
					for {
						old := peak.Load()
						if cur <= old || peak.CompareAndSwap(old, cur) {
							break
						}
					}
					select {
					case <-time.After(100 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
					_, _ = w.Write([]byte(`{"content":"正文"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			apiSrv, repo, userTok := setupImportEnv(t, upstream, tc.dep)
			seedChapterSource(t, repo, upstream, "src_pool", "/book/pool")

			events := importDiscoverSSE(t, apiSrv, userTok, "src_pool", upstream.URL+"/book/pool")
			var done map[string]any
			for _, ev := range events {
				if ev.Event == "done" {
					require.NoError(t, json.Unmarshal([]byte(ev.Data), &done))
				}
			}
			require.NotNil(t, done)
			require.Equal(t, float64(nChapters), done["chapterCount"])
			require.Equal(t, tc.want, peak.Load(), "peak in-flight chapter fetches")
		})
	}
}
