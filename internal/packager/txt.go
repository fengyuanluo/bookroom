package packager

import (
	"bufio"
	"context"
	"io"
	"strings"
)

// TXTChapter is one chapter written to a one-shot static TXT snapshot.
type TXTChapter struct {
	Title   string
	Content string
}

// WriteStaticTXT exports chapters as a clean UTF-8 TXT snapshot (one-shot only; not eligible for in-place serial updates).
func WriteStaticTXT(w io.Writer, meta EPUBMeta, chapters []TXTChapter) error {
	i := 0
	return WriteStaticTXTStream(context.Background(), w, meta, func() (TXTChapter, bool, error) {
		if i >= len(chapters) {
			return TXTChapter{}, false, nil
		}
		ch := chapters[i]
		i++
		return ch, true, nil
	})
}

// WriteStaticTXTStream is WriteStaticTXT with chapters pulled lazily, buffered
// output (no per-paragraph Fprintf to the underlying writer) and ctx checks (F-20).
func WriteStaticTXTStream(ctx context.Context, w io.Writer, meta EPUBMeta, next func() (TXTChapter, bool, error)) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	write := func(s string) error {
		_, err := bw.WriteString(s)
		return err
	}
	if err := write(strings.TrimSpace(cleanXMLText(meta.Title)) + "\n"); err != nil {
		return err
	}
	if author := strings.TrimSpace(cleanXMLText(meta.Author)); author != "" {
		if err := write("作者：" + author + "\n"); err != nil {
			return err
		}
	}
	if desc := strings.TrimSpace(cleanXMLText(meta.Description)); desc != "" {
		if err := write("\n简介：\n" + desc + "\n"); err != nil {
			return err
		}
	}
	if err := write("\n" + strings.Repeat("=", 40) + "\n\n"); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, ok, err := next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if err := write(strings.TrimSpace(cleanXMLText(ch.Title)) + "\n\n"); err != nil {
			return err
		}
		for _, p := range normalizeParagraphs(ch.Content) {
			if err := write("　　" + p + "\n\n"); err != nil {
				return err
			}
		}
	}
	return bw.Flush()
}
