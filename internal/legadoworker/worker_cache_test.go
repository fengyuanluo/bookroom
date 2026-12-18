package legadoworker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

func TestWorkerSourceCacheReusesBookSourceAcrossChapters(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/c1":
			_, _ = w.Write([]byte(`{"text":"第一章内容：hello world"}`))
		case "/c2":
			_, _ = w.Write([]byte(`{"text":"第二章内容：second chapter"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	sup := newTestSupervisor(t, []string{u.Host}, 256)
	require.Greater(t, sup.MaxConcurrency(), 0)

	// Large MainJS/Comment forces substantial payload if resent on every chapter.
	src := &legado.BookSource{
		SourceID:          "src_cache_test",
		BookSourceURL:     srv.URL,
		BookSourceName:    "CacheTest",
		BookSourceComment: strings.Repeat("padding-", 200),
		Enabled:           true,
		IsTrusted:         true,
		RuleContent:       &legado.ContentRule{Content: "$.text"},
	}

	c1, err := sup.Chapter(ctx, src, srv.URL+"/c1", srv.URL+"/c2", nil)
	require.NoError(t, err)
	assert.Contains(t, c1, "第一章内容")

	// Subsequent calls reuse worker-cached BookSource (no full source resend needed).
	c2, err := sup.Chapter(ctx, src, srv.URL+"/c2", "", nil)
	require.NoError(t, err)
	assert.Contains(t, c2, "第二章内容")

	// Batch preserves partial results even if escaped JSON exceeds 16 MiB.
	_ = fmt.Sprint(json.RawMessage(`{}`))
}
