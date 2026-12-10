package packager

import (
	"fmt"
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
	var b strings.Builder
	b.WriteString(strings.TrimSpace(meta.Title) + "\n")
	if meta.Author != "" {
		b.WriteString("作者：" + strings.TrimSpace(meta.Author) + "\n")
	}
	if desc := strings.TrimSpace(meta.Description); desc != "" {
		b.WriteString("\n简介：\n" + desc + "\n")
	}
	b.WriteString("\n" + strings.Repeat("=", 40) + "\n\n")
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	for _, ch := range chapters {
		if _, err := fmt.Fprintf(w, "%s\n\n", strings.TrimSpace(ch.Title)); err != nil {
			return err
		}
		for _, p := range normalizeParagraphs(ch.Content) {
			if _, err := fmt.Fprintf(w, "　　%s\n\n", p); err != nil {
				return err
			}
		}
	}
	return nil
}
