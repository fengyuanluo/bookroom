package legado_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/store"
)

// Refresh must never delete enabled orphans implicitly, but must report them; explicit
// pruneRemoved only removes disabled sources.
func TestRefreshReportsEnabledOrphansAndPrunesOnlyDisabled(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "orphan.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	repo := legado.NewRepo(st, nil)

	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "feed", URL: "https://feed.example.com/sources.json",
	})
	require.NoError(t, err)

	urls := []string{
		"https://kept.example.com",
		"https://orphan-1.example.com",
		"https://orphan-2.example.com",
		"https://disabled-orphan.example.com",
	}
	enabled := []bool{true, true, true, false}
	for i, u := range urls {
		_, err := repo.UpsertSource(ctx, legado.BookSource{
			SourceID:       legado.SourceIDFromURL(u),
			BookSourceURL:  u,
			BookSourceName: fmt.Sprintf("源 %d", i),
			BookSourceType: legado.SourceTypeText,
			SubID:          sub.ID,
			Enabled:        enabled[i],
		}, true)
		require.NoError(t, err)
	}

	// Feed now only contains the kept source.
	feed, err := json.Marshal([]legado.BookSource{{
		BookSourceURL:  urls[0],
		BookSourceName: "源 0",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
	}})
	require.NoError(t, err)

	res, err := repo.RefreshRuleSubConditionalWithOptions(ctx, sub.ID,
		func(context.Context, legado.RuleSub) (legado.RuleSubFetchResult, error) {
			return legado.RuleSubFetchResult{Raw: feed}, nil
		},
		legado.RuleSubRefreshOptions{PruneRemoved: true},
	)
	require.NoError(t, err)
	require.Equal(t, 2, res.OrphanedEnabledCount, "two enabled sources vanished from the feed")
	require.ElementsMatch(t, []string{
		legado.SourceIDFromURL(urls[1]),
		legado.SourceIDFromURL(urls[2]),
	}, res.OrphanedEnabled)
	require.Equal(t, 1, res.Pruned, "only the disabled orphan may be pruned")

	for _, u := range urls[:3] {
		src, gerr := repo.GetSource(ctx, legado.SourceIDFromURL(u))
		require.NoError(t, gerr)
		require.NotNil(t, src, "enabled orphans must survive refresh: %s", u)
	}
	gone, err := repo.GetSource(ctx, legado.SourceIDFromURL(urls[3]))
	require.NoError(t, err)
	require.Nil(t, gone, "disabled orphan should be pruned")
}
