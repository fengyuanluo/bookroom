package legado_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// F-32: ChapterBatch fallback is bounded-parallel, deduplicates URLs, and
// returns partial results instead of discarding the batch on one failure.
func TestChapterBatchParallelPartialAndDedup(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<div id="content">text for %s</div>`, r.URL.Path)
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:      "src_batch_fix",
		BookSourceURL: srv.URL,
		RuleContent:   &legado.ContentRule{Content: "id.content@text"},
	}
	var chapters []legado.Chapter
	for i := 0; i < 12; i++ {
		chapters = append(chapters, legado.Chapter{
			Index: i, Title: fmt.Sprintf("ch%d", i),
			URL: fmt.Sprintf("%s/ch/%d", srv.URL, i),
		})
	}
	// Duplicate of chapter 0 and one failing chapter.
	chapters = append(chapters,
		legado.Chapter{Index: 12, Title: "dup", URL: srv.URL + "/ch/0"},
		legado.Chapter{Index: 13, Title: "bad", URL: srv.URL + "/bad"},
	)

	start := time.Now()
	out, err := eng.ChapterBatch(context.Background(), src, srv.URL+"/book", chapters)
	elapsed := time.Since(start)
	require.Error(t, err, "the failing chapter must surface an error")
	assert.Len(t, out, 12, "successful chapters must survive one failure (partial results)")
	assert.True(t, strings.Contains(out[srv.URL+"/ch/3"], "/ch/3"))
	mu.Lock()
	assert.Equal(t, 1, hits["/ch/0"], "duplicate chapter URL must be fetched once")
	mu.Unlock()
	// 13 fetches x 80ms serially would exceed 1s; 4 workers finish far sooner.
	assert.Less(t, elapsed, 700*time.Millisecond, "ChapterBatch fallback must be parallel, took %v", elapsed)
}

// MainJS source that defines only getContent (no getContents) must close the
// MainJS PageSession before spawning fallback workers, otherwise concurrent
// ChapterBatch calls deadlock globalVMSem. Run with -race and tight deadlines.
func TestChapterBatchMainJSOnlyGetContentNoDeadlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `<div id="content">text for %s</div>`, r.URL.Path)
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:       "src_batch_mainjs_deadlock",
		BookSourceURL:  srv.URL,
		BookSourceName: "MainJS getContent only",
		BookSourceType: legado.SourceTypeText,
		RuleContent:    &legado.ContentRule{Content: "id.content@text"},
		MainJS: `
			function getContent(chapter, book, nextChapterUrl) {
				return "js:" + chapter.url;
			}
		`,
	}
	var chapters []legado.Chapter
	for i := 0; i < 16; i++ {
		chapters = append(chapters, legado.Chapter{
			Index: i, Title: fmt.Sprintf("ch%d", i),
			URL: fmt.Sprintf("%s/ch/%d", srv.URL, i),
		})
	}

	const calls = 24
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batchCtx, callCancel := context.WithTimeout(ctx, 3*time.Second)
			defer callCancel()
			out, err := eng.ChapterBatch(batchCtx, src, srv.URL+"/book", chapters)
			if err != nil {
				errs <- err
				return
			}
			if len(out) != len(chapters) {
				errs <- fmt.Errorf("got %d chapters, want %d", len(out), len(chapters))
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("concurrent ChapterBatch on MainJS getContent-only source deadlocked")
	}
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

// MainJS getContents succeeding for a first chunk but failing/empty for a
// later chunk must not silently return partial output: missing chapters are
// fetched by the per-chapter fallback.
func TestChapterBatchMainJSPartialChunksFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `<div id="content">http:%s</div>`, r.URL.Path)
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:       "src_batch_partial_chunks",
		BookSourceURL:  srv.URL,
		BookSourceName: "MainJS partial chunks",
		BookSourceType: legado.SourceTypeText,
		RuleContent:    &legado.ContentRule{Content: "id.content@text"},
		MainJS: `
			var __batchCalls = 0;
			function getContents(chapters, book) {
				__batchCalls++;
				if (__batchCalls > 1) return "";
				return chapters.map(function(ch){ return "batch:" + ch.url; });
			}
			function getContent(chapter, book, nextChapterUrl) {
				return "single:" + chapter.url;
			}
		`,
	}
	var chapters []legado.Chapter
	for i := range 103 {
		chapters = append(chapters, legado.Chapter{
			Index: i, Title: fmt.Sprintf("ch%d", i),
			URL: fmt.Sprintf("%s/ch/%d", srv.URL, i),
		})
	}
	out, err := eng.ChapterBatch(context.Background(), src, srv.URL+"/book", chapters)
	require.NoError(t, err)
	require.Len(t, out, len(chapters))
	for i, ch := range chapters {
		text := out[ch.URL]
		require.NotEmpty(t, text, "chapter %d missing", i)
		if i < 100 {
			require.Contains(t, text, "batch:")
		} else {
			require.Contains(t, text, "single:", "second chunk should be fetched via getContent fallback")
		}
	}
}
