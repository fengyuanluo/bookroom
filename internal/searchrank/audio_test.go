package searchrank_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/searchrank"
)

func TestAudioAndTextSourcesNeverMerge(t *testing.T) {
	cands := []searchrank.Candidate{
		{
			Name:       "三体",
			Author:     "刘慈欣",
			SourceID:   "src_text",
			SourceName: "Text Source",
			SourceType: 0,
			BookURL:    "https://text.example.com/1",
		},
		{
			Name:       "三体",
			Author:     "刘慈欣",
			SourceID:   "src_audio",
			SourceName: "Audio Source",
			SourceType: 1,
			BookURL:    "https://audio.example.com/1",
		},
		{
			Name:       "三体",
			Author:     "刘慈欣",
			SourceID:   "library",
			SourceName: "BookRoom 书库",
			SourceType: 1,
			InLibrary:  true,
			BookHash:   "0123456789abcdef0123456789abcdef",
			WorkID:     "wk_0123456789abcdef0123456789abcdef",
			Format:     "LEGADOAUDIO",
		},
	}

	merged := searchrank.MergeAndRank("三体", true, cands)
	require.Len(t, merged, 2, "same-title text and audio works must stay separate")

	var audioWork, textWork *searchrank.MergedWork
	for i := range merged {
		if merged[i].SourceType == 1 {
			audioWork = &merged[i]
		} else {
			textWork = &merged[i]
		}
	}
	require.NotNil(t, audioWork)
	require.NotNil(t, textWork)

	require.Contains(t, audioWork.Key, "audio:")
	require.NotContains(t, textWork.Key, "audio:")

	require.True(t, audioWork.InLibrary)
	require.Equal(t, "LEGADOAUDIO", audioWork.Format)
	require.Len(t, audioWork.Origins, 2)
	for _, o := range audioWork.Origins {
		require.Equal(t, 1, o.SourceType)
	}

	require.False(t, textWork.InLibrary)
	require.Len(t, textWork.Origins, 1)
	require.Equal(t, 0, textWork.Origins[0].SourceType)
}

func TestComputeWorkKeyAudioNamespace(t *testing.T) {
	textKey := searchrank.ComputeWorkKey(searchrank.WorkKeyInput{
		Title:   "三体",
		Authors: []string{"刘慈欣"},
	})
	audioByType := searchrank.ComputeWorkKey(searchrank.WorkKeyInput{
		Title:      "三体",
		Authors:    []string{"刘慈欣"},
		SourceType: 1,
	})
	audioByWorkType := searchrank.ComputeWorkKey(searchrank.WorkKeyInput{
		Title:    "三体",
		Authors:  []string{"刘慈欣"},
		WorkType: "audiobook",
	})
	require.NotEqual(t, textKey, audioByType)
	require.Equal(t, audioByType, audioByWorkType)
	require.Equal(t, "work:audio:三体::刘慈欣", audioByType)
}
