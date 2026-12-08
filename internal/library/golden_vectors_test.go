package library

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	sdkhash "github.com/fengyuanluo/bookroom-sdk/hash"
	"github.com/fengyuanluo/bookroom-sdk/protocol"
	"github.com/fengyuanluo/bookroom-sdk/relevance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateGoldenVectors = flag.Bool("update-golden", false, "rewrite testdata/golden_vectors.json")

type goldenVectorsFile struct {
	SchemaVersion  int                      `json:"schemaVersion"`
	FormatPriority []string                 `json:"formatPriority"`
	WorkKey        []goldenWorkKeyVector    `json:"workKey"`
	PartialMD5     []goldenPartialMD5Vector `json:"partialMd5"`
	Relevance      []goldenRelevanceVector  `json:"relevance"`
}

type goldenWorkKeyVector struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Authors     []string `json:"authors,omitempty"`
	ISBN        string   `json:"isbn,omitempty"`
	SeriesIndex *float64 `json:"seriesIndex,omitempty"`
	VolumeHint  string   `json:"volumeHint,omitempty"`
	FallbackID  string   `json:"fallbackId,omitempty"`
	Expected    string   `json:"expected"`
}

type goldenPartialMD5Vector struct {
	Name     string `json:"name"`
	Pattern  string `json:"pattern"` // "byte_i31_shift8": b[i] = byte(i*31 + i>>8)
	Size     int    `json:"size"`
	Expected string `json:"expected"`
}

type goldenRelevanceVector struct {
	Name           string   `json:"name"`
	Query          string   `json:"query"`
	Title          string   `json:"title"`
	Authors        []string `json:"authors,omitempty"`
	ISBN           string   `json:"isbn,omitempty"`
	Description    string   `json:"description,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	HasCover       bool     `json:"hasCover,omitempty"`
	ExpectedBucket int      `json:"expectedBucket"`
	ExpectedScore  float64  `json:"expectedScore"`
	IsDerivative   bool     `json:"isDerivative"`
	PrecisionMatch bool     `json:"precisionMatch"`
}

func goldenPatternBytes(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*31 + i>>8)
	}
	return b
}

func TestCrossLanguageGoldenVectors(t *testing.T) {
	path := filepath.Join("testdata", "golden_vectors.json")

	if *updateGoldenVectors {
		vol2 := 2.0
		gv := goldenVectorsFile{
			SchemaVersion: 1,
			FormatPriority: func() []string {
				tbl := sdkhash.FormatPriorityTable()
				out := make([]string, len(tbl))
				for i, f := range tbl {
					out[i] = string(f)
				}
				return out
			}(),
			WorkKey: []goldenWorkKeyVector{
				{Name: "cjk_title_author", Title: "三体", Authors: []string{"刘慈欣"}},
				{Name: "cjk_traditional_folding", Title: "三體", Authors: []string{"劉慈欣"}},
				{Name: "cjk_edition_suffix_stripped", Title: "三体（全集）", Authors: []string{"刘慈欣"}},
				{Name: "cjk_volume_marker", Title: "三体 第2卷", Authors: []string{"刘慈欣"}},
				{Name: "series_index_volume", Title: "Dune", Authors: []string{"Frank Herbert"}, SeriesIndex: &vol2},
				{Name: "latin_punctuation_case", Title: "The Lord of the Rings!", Authors: []string{"J.R.R. Tolkien"}},
				{Name: "isbn10_fallback", Title: "", ISBN: "0-441-17271-7"},
				{Name: "isbn13_fallback", Title: "Untitled", ISBN: "978-7-5366-9293-0"},
				{Name: "anon_fallback_id", Title: "Unknown Draft", FallbackID: "item_42"},
				{Name: "anon_deterministic_hash", Title: "Orphan Notes", VolumeHint: "Part 1"},
			},
			PartialMD5: []goldenPartialMD5Vector{
				{Name: "small_500", Pattern: "byte_i31_shift8", Size: 500},
				{Name: "exact_1k", Pattern: "byte_i31_shift8", Size: 1024},
				{Name: "over_1k", Pattern: "byte_i31_shift8", Size: 1025},
				{Name: "two_chunks_2k", Pattern: "byte_i31_shift8", Size: 2048},
				{Name: "three_k", Pattern: "byte_i31_shift8", Size: 3000},
				{Name: "medium_200k", Pattern: "byte_i31_shift8", Size: 200000},
				{Name: "large_1050k", Pattern: "byte_i31_shift8", Size: 1050000},
			},
			Relevance: []goldenRelevanceVector{
				{Name: "cjk_exact_title", Query: "三体", Title: "三体", Authors: []string{"刘慈欣"}, HasCover: true},
				{Name: "cjk_trad_to_simp", Query: "三体", Title: "三體", Authors: []string{"劉慈欣"}, HasCover: true},
				{Name: "isbn_exact_match", Query: "9780441172719", Title: "Dune", Authors: []string{"Frank Herbert"}, ISBN: "978-0-441-17271-9"},
				{Name: "title_author_split", Query: "刘慈欣 三体", Title: "三体", Authors: []string{"刘慈欣"}},
				{Name: "cjk_prefix_match", Query: "凡人修仙", Title: "凡人修仙传", Authors: []string{"忘语"}},
				{Name: "cjk_derivative_doujin", Query: "三体", Title: "三体同人", Authors: []string{"佚名"}},
				{Name: "cjk_derivative_trad_setting", Query: "三体", Title: "三體設定集", Authors: []string{"官方"}},
				{Name: "cjk_contextual_jiedu", Query: "三体", Title: "三体解读", Authors: []string{"评论家"}},
				{Name: "junk_author_only_match", Query: "未知", Title: "某小说", Authors: []string{"未知作者"}},
				{Name: "no_match", Query: "量子力学", Title: "百年孤独", Authors: []string{"加西亚·马尔克斯"}},
			},
		}
		for i := range gv.WorkKey {
			tc := &gv.WorkKey[i]
			tc.Expected = protocol.ComputeWorkKey(protocol.WorkKeyInput{
				Title: tc.Title, Authors: tc.Authors, ISBN: tc.ISBN, SeriesIndex: tc.SeriesIndex,
				VolumeHint: tc.VolumeHint, FallbackID: tc.FallbackID,
			})
		}
		for i := range gv.PartialMD5 {
			tc := &gv.PartialMD5[i]
			sum, err := PartialMD5(bytes.NewReader(goldenPatternBytes(tc.Size)), int64(tc.Size))
			require.NoError(t, err)
			tc.Expected = sum
		}
		for i := range gv.Relevance {
			tc := &gv.Relevance[i]
			d := relevance.ScoreDetail(tc.Query, relevance.Candidate{
				Title: tc.Title, Authors: tc.Authors, ISBN: tc.ISBN, Description: tc.Description,
				Tags: tc.Tags, HasCover: tc.HasCover,
			})
			tc.ExpectedBucket = int(d.Bucket)
			tc.ExpectedScore = d.Score
			tc.IsDerivative = d.IsDerivative
			tc.PrecisionMatch = d.PrecisionMatch
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		raw, err := json.MarshalIndent(gv, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(raw, '\n'), 0o644))
	}

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var gv goldenVectorsFile
	require.NoError(t, json.Unmarshal(raw, &gv))

	totalCases := len(gv.WorkKey) + len(gv.PartialMD5) + len(gv.Relevance)
	require.GreaterOrEqual(t, totalCases, 20, "golden vectors must cover at least 20 cross-language cases")

	// 1. Format priority SSoT matches SDK table and library.FormatPriority.
	tbl := sdkhash.FormatPriorityTable()
	require.Len(t, gv.FormatPriority, len(tbl))
	for i, want := range gv.FormatPriority {
		assert.Equal(t, want, string(tbl[i]))
		assert.Equal(t, i, FormatPriority(Format(want)))
	}

	// 2. ComputeWorkKey vectors.
	for _, tc := range gv.WorkKey {
		t.Run("workKey/"+tc.Name, func(t *testing.T) {
			got := protocol.ComputeWorkKey(protocol.WorkKeyInput{
				Title: tc.Title, Authors: tc.Authors, ISBN: tc.ISBN, SeriesIndex: tc.SeriesIndex,
				VolumeHint: tc.VolumeHint, FallbackID: tc.FallbackID,
			})
			assert.Equal(t, tc.Expected, got)
		})
	}

	// 3. PartialMD5 vectors.
	for _, tc := range gv.PartialMD5 {
		t.Run("partialMd5/"+tc.Name, func(t *testing.T) {
			require.Equal(t, "byte_i31_shift8", tc.Pattern)
			got, err := PartialMD5(bytes.NewReader(goldenPatternBytes(tc.Size)), int64(tc.Size))
			require.NoError(t, err)
			assert.Equal(t, tc.Expected, got)
		})
	}

	// 4. Relevance scoring vectors (CJK / Traditional-Simplified / ISBN / derivative / junk-author).
	for _, tc := range gv.Relevance {
		t.Run("relevance/"+tc.Name, func(t *testing.T) {
			d := relevance.ScoreDetail(tc.Query, relevance.Candidate{
				Title: tc.Title, Authors: tc.Authors, ISBN: tc.ISBN, Description: tc.Description,
				Tags: tc.Tags, HasCover: tc.HasCover,
			})
			assert.Equal(t, tc.ExpectedBucket, int(d.Bucket))
			assert.InDelta(t, tc.ExpectedScore, d.Score, 1e-9)
			assert.Equal(t, tc.IsDerivative, d.IsDerivative)
			assert.Equal(t, tc.PrecisionMatch, d.PrecisionMatch)
		})
	}
}
