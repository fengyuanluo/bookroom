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
	"strconv"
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
		// Deterministic chapter retries: no wall-clock backoff in tests.
		d.DiscoverImportRetryBackoff = func(int) time.Duration { return 0 }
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

// A 16-way import must survive individual transient upstream blips: 5xx, 429, and raw
// connection resets are replayed at both the fetcher and worker levels instead of aborting
// the whole download on the first bad chapter (production: 404-chapter Legado source).
func TestDiscoverImportRetriesTransientChapterFailures(t *testing.T) {
	const nChapters = 40
	// Initial upstream failures per chapter index before content is served.
	failPlan := map[int]int{3: 1, 7: 2, 11: 1, 13: 1, 17: 4}
	var mu sync.Mutex
	hits := make(map[int]int)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/book/retry":
			_, _ = fmt.Fprintf(w, `{"name":"重试之书","author":"作者","tocUrl":"http://%s/toc/retry"}`, r.Host)
		case r.URL.Path == "/toc/retry":
			chs := make([]map[string]any, 0, nChapters)
			for i := range nChapters {
				chs = append(chs, map[string]any{
					"title": fmt.Sprintf("第%d章", i+1),
					"url":   fmt.Sprintf("http://%s/chapter/retry/%d", r.Host, i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case strings.HasPrefix(r.URL.Path, "/chapter/retry/"):
			idx, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/chapter/retry/"))
			mu.Lock()
			hits[idx]++
			n := hits[idx]
			mu.Unlock()
			if n <= failPlan[idx] {
				switch idx {
				case 7:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 11:
					w.WriteHeader(http.StatusTooManyRequests)
				case 13:
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
					w.WriteHeader(http.StatusBadGateway)
				default:
					w.WriteHeader(http.StatusBadGateway)
				}
				return
			}
			_, _ = fmt.Fprintf(w, `{"content":"正文 %d"}`, idx)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 16)
	seedChapterSource(t, repo, upstream, "src_retry", "/book/retry")

	events := importDiscoverSSE(t, apiSrv, userTok, "src_retry", upstream.URL+"/book/retry")
	var done map[string]any
	var errData string
	for _, ev := range events {
		if ev.Event == "error" {
			errData = ev.Data
		}
		if ev.Event == "done" {
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &done))
		}
	}
	if errData != "" {
		mu.Lock()
		t.Fatalf("transient blips must not abort the import: %s hits=%v", errData, hits)
	}
	require.NotNil(t, done, "import must finish with a done event")
	require.Equal(t, float64(nChapters), done["chapterCount"], "every chapter must be imported")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, hits[0], "healthy chapters are fetched exactly once")
	require.GreaterOrEqual(t, hits[3], 2, "502 chapter must be replayed")
	require.GreaterOrEqual(t, hits[7], 3, "503 chapter must be replayed")
	require.GreaterOrEqual(t, hits[11], 2, "429 chapter must be replayed")
	require.Equal(t, 2, hits[13], "connection drop must be replayed exactly once")
	require.Equal(t, 5, hits[17], "chapter failing four attempts succeeds on the fifth")
}

// Permanent client/policy errors must fail fast: no retry budget may be spent on them.
func TestDiscoverImportPermanentChapterErrorFailsFast(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		want string
	}{
		{"not_found", http.StatusNotFound, "not_found"},
		{"forbidden", http.StatusForbidden, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const nChapters = 8
			const target = 3
			var targetHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/book/perm":
					_, _ = fmt.Fprintf(w, `{"name":"永久错误之书","author":"作者","tocUrl":"http://%s/toc/perm"}`, r.Host)
				case r.URL.Path == "/toc/perm":
					chs := make([]map[string]any, 0, nChapters)
					for i := range nChapters {
						chs = append(chs, map[string]any{
							"title": fmt.Sprintf("第%d章", i+1),
							"url":   fmt.Sprintf("http://%s/chapter/perm/%d", r.Host, i),
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
				case strings.HasPrefix(r.URL.Path, "/chapter/perm/"):
					idx, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/chapter/perm/"))
					if idx == target {
						targetHits.Add(1)
						w.WriteHeader(tc.code)
						return
					}
					_, _ = fmt.Fprintf(w, `{"content":"正文 %d"}`, idx)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			apiSrv, repo, userTok := setupImportEnv(t, upstream, 4)
			seedChapterSource(t, repo, upstream, "src_perm", "/book/perm")

			events := importDiscoverSSE(t, apiSrv, userTok, "src_perm", upstream.URL+"/book/perm")
			code := ""
			for _, ev := range events {
				require.NotEqual(t, "done", ev.Event, "permanent chapter error must abort the import: %s", ev.Data)
				if ev.Event != "error" {
					continue
				}
				var p map[string]any
				require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
				code, _ = p["code"].(string)
			}
			require.Equal(t, tc.want, code, "SSE error must carry the upstream code")
			require.Equal(t, int32(1), targetHits.Load(), "permanent errors must not be retried")
		})
	}
}

// Cancellation must abort in-flight retries instead of replaying a chapter with a dead context.
func TestDiscoverImportCancellationStopsChapterRetries(t *testing.T) {
	const nChapters = 6
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var retryHits atomic.Int32
	var cancelOnce sync.Once

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/book/cxlretry":
			_, _ = fmt.Fprintf(w, `{"name":"取消重试之书","author":"作者","tocUrl":"http://%s/toc/cxlretry"}`, r.Host)
		case r.URL.Path == "/toc/cxlretry":
			chs := make([]map[string]any, 0, nChapters)
			for i := range nChapters {
				chs = append(chs, map[string]any{
					"title": fmt.Sprintf("第%d章", i+1),
					"url":   fmt.Sprintf("http://%s/chapter/cxlretry/%d", r.Host, i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case r.URL.Path == "/chapter/cxlretry/0":
			// Cancel as soon as the first transient failure is observed: the retry must not fire.
			retryHits.Add(1)
			cancelOnce.Do(cancel)
			w.WriteHeader(http.StatusBadGateway)
		case strings.HasPrefix(r.URL.Path, "/chapter/cxlretry/"):
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 0)
	seedChapterSource(t, repo, upstream, "src_cxlretry", "/book/cxlretry")

	body, _ := json.Marshal(map[string]any{"sourceId": "src_cxlretry", "bookUrl": upstream.URL + "/book/cxlretry"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiSrv.URL+"/api/v1/discover/import?stream=1", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+userTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled import did not finish within 3s")
	}
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, int32(1), retryHits.Load(), "no chapter retry may start after cancellation")
}
