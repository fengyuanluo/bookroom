package library

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Tags must ignore JSON null and non-string array elements instead of failing the scan.
func TestTagsSkipsNullAndNonStringElements(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := int64(1700000000000)
	_, err := st.W.ExecContext(ctx, `
INSERT INTO works (id, primary_hash, title, authors, tags, created_at, updated_at)
VALUES ('wk_tags', 'hash_tags', 'Tags', '[]', '["a",null,1,"a","  ","b"]', ?, ?)`, now, now)
	require.NoError(t, err)
	_ = uid

	tags, err := svc.Tags(ctx)
	require.NoError(t, err)
	byName := map[string]int{}
	for _, tg := range tags {
		byName[tg.Name] = tg.Count
	}
	require.Equal(t, map[string]int{"a": 2, "b": 1}, byName)
}

func writeTempFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func TestDetectSpoolFormat(t *testing.T) {
	var epubBuf bytes.Buffer
	zw := zip.NewWriter(&epubBuf)
	mw, err := zw.Create("mimetype")
	require.NoError(t, err)
	_, err = mw.Write([]byte("application/epub+zip"))
	require.NoError(t, err)
	_, err = zw.Create("META-INF/container.xml")
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	mobi := make([]byte, 200)
	copy(mobi, "Palm database header")
	copy(mobi[60:], "BOOKMOBI")

	cases := []struct {
		name string
		data []byte
		want Format
		ok   bool
	}{
		{"book.pdf", []byte("%PDF-1.7\n..."), PDF, true},
		{"book.epub", epubBuf.Bytes(), EPUB, true},
		{"book.mobi", mobi, MOBI, true},
		{"book.fb2", []byte("\xef\xbb\xbf  <FictionBook xmlns=\"http://www.gribuser.ru/xml/fictionbook/2.0\">"), FB2, true},
		{"book.txt", []byte("第一章 开始\n纯文本正文，UTF-8。\n"), TXT, true},
		{"book.gbk.txt", []byte{0xD6, 0xD0, 0xCE, 0xC4, 0x0A}, TXT, true}, // 中文 in GB18030
		{"binary.bin", []byte{0x00, 0x01, 0x02, 0x00, 0x03}, "", false},
		{"page.html", []byte("<!DOCTYPE html><html><body>err</body></html>"), "", false},
		{"archive.zip", []byte("PK\x03\x04not-an-epub"), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, tc.name, tc.data)
			got, ok := DetectSpoolFormat(p)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}
