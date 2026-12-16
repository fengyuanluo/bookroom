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
