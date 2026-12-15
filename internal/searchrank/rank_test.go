package searchrank_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/searchrank"
)

func TestUnifiedClassifyAndScorePreparedParity(t *testing.T) {
	// Unified single-direction scale: higher = stronger match (Tier == Bucket).
	require.Equal(t, searchrank.BucketExact, searchrank.TierExact)
	require.Greater(t, searchrank.TierExact, searchrank.TierTag)
	require.Greater(t, searchrank.TierTag, searchrank.TierContains)
	require.Greater(t, searchrank.TierContains, searchrank.TierOther)
	require.Greater(t, searchrank.TierOther, searchrank.TierNone)
	require.Equal(t, searchrank.TierTag, searchrank.Classify("三体", "三体全集", "刘慈欣", "", true), "non-derivative prefix match must classify as TierTag (3)")

	// Traditional/Simplified folding and punctuation normalization.
	require.Equal(t, searchrank.Fold("三體·全集"), searchrank.Fold("三体 全集"))
	require.Equal(t, searchrank.TierExact, searchrank.Classify("三體", "三体", "刘慈欣", "科幻", true))
	require.Equal(t, searchrank.TierExact, searchrank.Classify("刘慈欣", "球状闪电", "劉慈欣", "科幻", true))
	require.Equal(t, searchrank.TierTag, searchrank.Classify("科幻", "漫游银河", "某作者", "科幻,悬疑", true))
	require.Equal(t, searchrank.TierContains, searchrank.Classify("三体", "重读三体故事", "某人", "", true))
	require.Equal(t, searchrank.TierNone, searchrank.Classify("三体", "红楼梦", "曹雪芹", "古典", true))
	require.Equal(t, searchrank.TierOther, searchrank.Classify("三体", "红楼梦", "曹雪芹", "古典", false))

	// Derivative titles demoted below direct matches in ScorePrepared.
	pq := searchrank.PrepareQuery("三体")
	direct := searchrank.ScorePrepared(pq, searchrank.ScoreCandidate{Title: "三体全集", Authors: []string{"刘慈欣"}})
	deriv := searchrank.ScorePrepared(pq, searchrank.ScoreCandidate{Title: "三体深度解读", Authors: []string{"某人"}})
	require.Greater(t, direct.Bucket, searchrank.BucketNone)
	require.Greater(t, direct.Score, deriv.Score)

	// ISBN-10 and ISBN-13 normalization and exact matching.
	isbn13, ok := searchrank.NormalizeISBN("978-7-5366-9293-0")
	require.True(t, ok)
	require.Equal(t, "9787536692930", isbn13)
	pqISBN := searchrank.PrepareQuery("978-7-5366-9293-0")
	isbnScore := searchrank.ScorePrepared(pqISBN, searchrank.ScoreCandidate{Title: "Three Body", ISBN: "9787536692930"})
	require.Equal(t, searchrank.BucketExact, isbnScore.Bucket)
}

func TestMergeAndRankDeduplicatesAndOrdersInLibraryFirst(t *testing.T) {
	hits := []searchrank.Candidate{
		{Name: "三体深度解读", Author: "书评人", SourceID: "ext1", SourceName: "Ext1", BookURL: "https://a/1"},
		{Name: "三体", Author: "刘慈欣", SourceID: "ext2", SourceName: "Ext2", BookURL: "https://b/1"},
		{Name: "三體", Author: "劉慈欣", SourceID: "library", SourceName: "BookRoom 书库", InLibrary: true, BookHash: "abc123", WorkID: "wk_1"},
		{Name: "不相关书", Author: "甲", SourceID: "ext1", SourceName: "Ext1", BookURL: "https://a/2"},
	}

	// Precision mode filters non-matching results and merges T2S duplicates into one work with 2 origins.
	merged := searchrank.MergeAndRank("三体", true, hits)
	require.Len(t, merged, 2)
	require.Equal(t, "三体", merged[0].Name)
	require.True(t, merged[0].InLibrary)
	require.Equal(t, "abc123", merged[0].BookHash)
	require.Len(t, merged[0].Origins, 2)
	require.Equal(t, searchrank.TierExact, merged[0].Tier)
	require.Equal(t, "三体深度解读", merged[1].Name)
}

func TestClassifyEmptyQueryPrecision(t *testing.T) {
	require.Equal(t, searchrank.TierNone, searchrank.Classify("   ", "三体", "刘慈欣", "科幻", true))
	require.Equal(t, searchrank.TierOther, searchrank.Classify("   ", "三体", "刘慈欣", "科幻", false))
	require.Empty(t, searchrank.MergeAndRank("   ", true, []searchrank.Candidate{{Name: "三体", Author: "刘慈欣"}}))
	require.Len(t, searchrank.MergeAndRank("   ", false, []searchrank.Candidate{{Name: "三体", Author: "刘慈欣"}}), 1)
}
