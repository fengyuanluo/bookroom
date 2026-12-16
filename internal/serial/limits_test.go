package serial_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/serial"
	"bookroom/internal/store"
)

func openSerialSvc(t *testing.T) (*serial.Service, context.Context) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return serial.New(st, dataDir), ctx
}

// F-20/B-12 regression: chapter-count and per-chapter/total byte budgets are
// enforced by the serial service itself (last line of defence even if the
// caller fetched an unbounded TOC).
func TestSerialIngestRejectsOversizedBooks(t *testing.T) {
	svc, ctx := openSerialSvc(t)

	tooMany := make([]serial.ChapterInput, serial.MaxChapters+1)
	for i := range tooMany {
		tooMany[i] = serial.ChapterInput{Index: i, Title: "章", Content: "正文"}
	}
	_, err := svc.IngestBook(ctx, serial.IngestInput{Title: "T", Format: "EPUB", Chapters: tooMany})
	require.Error(t, err)

	_, err = svc.IngestBook(ctx, serial.IngestInput{Title: "T", Format: "EPUB", Chapters: []serial.ChapterInput{
		{Index: 0, Title: "章", Content: strings.Repeat("x", serial.MaxChapterBytes+1)},
	}})
	require.Error(t, err)

	// Cumulative budget: many individually-legal chapters over the total cap.
	per := serial.MaxChapterBytes
	n := int(serial.MaxTotalChapterBytes)/per + 1
	big := make([]serial.ChapterInput, n)
	for i := range big {
		big[i] = serial.ChapterInput{Index: i, Title: "章", Content: strings.Repeat("y", per)}
	}
	_, err = svc.IngestBook(ctx, serial.IngestInput{Title: "T", Format: "TXT", Chapters: big})
	require.Error(t, err)

	// Oversized cover.
	_, err = svc.IngestBook(ctx, serial.IngestInput{
		Title: "T", Format: "EPUB",
		CoverBytes: make([]byte, (10<<20)+1),
		Chapters:   []serial.ChapterInput{{Index: 0, Title: "章", Content: "正文"}},
	})
	require.Error(t, err)
}

// Append must respect the same ceilings against the existing book, and a
// normal append still works through the streaming path.
func TestSerialAppendLimitsAndStreaming(t *testing.T) {
	svc, ctx := openSerialSvc(t)
	res, err := svc.IngestBook(ctx, serial.IngestInput{
		Title: "T", Author: "A", Format: "EPUB",
		Chapters: []serial.ChapterInput{
			{Index: 0, Title: "一", Content: "第一章正文。"},
			{Index: 1, Title: "二", Content: "第二章正文。"},
		},
	})
	require.NoError(t, err)

	_, err = svc.AppendChapters(ctx, res.WorkID, []serial.ChapterInput{
		{Index: 2, Title: "三", Content: strings.Repeat("z", serial.MaxChapterBytes+1)},
	}, nil, "")
	require.Error(t, err)

	res2, err := svc.AppendChapters(ctx, res.WorkID, []serial.ChapterInput{
		{Index: 2, Title: "三", Content: "第三章正文。"},
	}, nil, "")
	require.NoError(t, err)
	require.Equal(t, 3, res2.ChapterCount)
	require.FileExists(t, res2.FilePath)

	// Rebuild over the chapter cap is rejected before any file/DB mutation.
	tooMany := make([]serial.ChapterInput, serial.MaxChapters+1)
	for i := range tooMany {
		tooMany[i] = serial.ChapterInput{Index: i, Title: "章", Content: "正文"}
	}
	_, err = svc.RebuildAllChapters(ctx, res.WorkID, tooMany, nil, "")
	require.Error(t, err)
}
