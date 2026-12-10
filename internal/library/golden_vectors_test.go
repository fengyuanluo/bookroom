package library

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkhash "bookroom/internal/hash"
	"bookroom/internal/searchrank"
)

type goldenVectorsFile struct {
	SchemaVersion  int                      `json:"schemaVersion"`
	FormatPriority []string                 `json:"formatPriority"`
	PartialMD5     []goldenPartialMD5Vector `json:"partialMd5"`
}

type goldenPartialMD5Vector struct {
	Name     string `json:"name"`
	Pattern  string `json:"pattern"`
	Size     int    `json:"size"`
	Expected string `json:"expected"`
}

func goldenPatternBytes(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*31 + i>>8)
	}
	return b
}

func TestGoldenVectorsAndSearchRank(t *testing.T) {
	path := filepath.Join("testdata", "golden_vectors.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var gv goldenVectorsFile
	require.NoError(t, json.Unmarshal(raw, &gv))

	// 1. Format priority SSoT matches internal/hash table and library.FormatPriority.
	tbl := sdkhash.FormatPriorityTable()
	require.Len(t, gv.FormatPriority, len(tbl))
	for i, want := range gv.FormatPriority {
		assert.Equal(t, want, string(tbl[i]))
		assert.Equal(t, i, FormatPriority(Format(want)))
	}

	// 2. PartialMD5 vectors must stay byte-for-byte identical to Readest / KOReader.
	for _, tc := range gv.PartialMD5 {
		t.Run("partialMd5/"+tc.Name, func(t *testing.T) {
			require.Equal(t, "byte_i31_shift8", tc.Pattern)
			got, err := PartialMD5(bytes.NewReader(goldenPatternBytes(tc.Size)), int64(tc.Size))
			require.NoError(t, err)
			assert.Equal(t, tc.Expected, got)
		})
	}

	// 3. Unified searchrank CJK/Traditional/ISBN/WorkKey invariants.
	assert.Equal(t,
		searchrank.ComputeWorkKey(searchrank.WorkKeyInput{Title: "三体", Authors: []string{"刘慈欣"}}),
		searchrank.ComputeWorkKey(searchrank.WorkKeyInput{Title: "三體", Authors: []string{"劉慈欣"}}),
	)
	pq := searchrank.PrepareQuery("三体")
	exact := searchrank.ScorePrepared(pq, searchrank.ScoreCandidate{Title: "三体", Authors: []string{"刘慈欣"}, HasCover: true})
	trad := searchrank.ScorePrepared(pq, searchrank.ScoreCandidate{Title: "三體", Authors: []string{"劉慈欣"}, HasCover: true})
	miss := searchrank.ScorePrepared(pq, searchrank.ScoreCandidate{Title: "百年孤独", Authors: []string{"加西亚·马尔克斯"}})
	assert.Equal(t, searchrank.BucketExact, exact.Bucket)
	assert.Equal(t, searchrank.BucketExact, trad.Bucket)
	assert.Equal(t, searchrank.BucketNone, miss.Bucket)
}
