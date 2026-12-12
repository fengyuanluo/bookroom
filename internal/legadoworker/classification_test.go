package legadoworker_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// Classified engine failures must reach the supervisor as legado.UpstreamProblem codes.
func TestWorkerClassifiesUpstreamErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/401"):
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasPrefix(r.URL.Path, "/403"):
			w.WriteHeader(http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/slow"):
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	sup := newTestSupervisor(t, []string{u.Host}, 256)

	newSrc := func(path string) *legado.BookSource {
		return &legado.BookSource{
			SourceID:       "src_classify",
			BookSourceURL:  upstream.URL,
			BookSourceName: "Classify",
			BookSourceType: legado.SourceTypeText,
			IsTrusted:      true,
			SearchURL:      upstream.URL + path + "?q={{key}}",
			RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", BookURL: "$.bookUrl"},
		}
	}

	ctx := context.Background()
	_, err = sup.Search(ctx, newSrc("/401"), "x", 1)
	var prob *legado.UpstreamProblem
	require.ErrorAs(t, err, &prob, "401 must be classified, got %v", err)
	require.Equal(t, "auth_required", prob.Code)
	require.Equal(t, http.StatusUnauthorized, prob.Status)

	prob = nil
	_, err = sup.Search(ctx, newSrc("/403"), "x", 1)
	require.ErrorAs(t, err, &prob, "403 must be classified, got %v", err)
	require.Equal(t, "forbidden", prob.Code)
	require.Equal(t, http.StatusForbidden, prob.Status)

	// Deadline: either the worker classifies it as timeout, or the RPC context itself expires.
	tctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	prob = nil
	_, err = sup.Search(tctx, newSrc("/slow"), "x", 1)
	require.Error(t, err)
	if errors.As(err, &prob) {
		require.Equal(t, "timeout", prob.Code)
		require.Equal(t, http.StatusGatewayTimeout, prob.Status)
	} else {
		require.True(t, errors.Is(err, context.DeadlineExceeded), "expected timeout classification, got %v", err)
	}
}
