package packager

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"hash/crc32"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func buildMinimal7zCopyArchive(t *testing.T, filename string, payload []byte) []byte {
	t.Helper()
	// Construct a spec-compliant 7z v0.4 archive with Copy (method 0x00) codec
	// so bodgit/sevenzip exercises real end-to-end 7z header parsing, CRC check, and extraction.
	writeUint64 := func(buf *bytes.Buffer, v uint64) {
		if v < 0x80 {
			buf.WriteByte(byte(v))
			return
		}
		// 2-byte encoding up to 16383
		buf.WriteByte(byte(0x80 | (v >> 8)))
		buf.WriteByte(byte(v & 0xff))
	}

	// Build NextHeader (Header = 0x01)
	var hdr bytes.Buffer
	hdr.WriteByte(0x01) // kHeader

	// kMainStreamsInfo (0x04)
	hdr.WriteByte(0x04)
	// kPackInfo (0x06)
	hdr.WriteByte(0x06)
	writeUint64(&hdr, 0) // PackPos = 0
	writeUint64(&hdr, 1) // NumPackStreams = 1
	hdr.WriteByte(0x09)  // kSize
	writeUint64(&hdr, uint64(len(payload)))
	hdr.WriteByte(0x00) // kEnd PackInfo

	// kUnPackInfo (0x07)
	hdr.WriteByte(0x07)
	hdr.WriteByte(0x0b)  // kFolder
	writeUint64(&hdr, 1) // NumFolders = 1
	hdr.WriteByte(0x00)  // External = 0
	// Folder: 1 coder, Copy (ID = {0x00})
	writeUint64(&hdr, 1) // NumCoders = 1
	hdr.WriteByte(0x01)  // CodecIdSize = 1, simple coder, no attrs
	hdr.WriteByte(0x00)  // CodecID = Copy (0x00)
	hdr.WriteByte(0x0c)  // kCodersUnPackSize
	writeUint64(&hdr, uint64(len(payload)))
	hdr.WriteByte(0x0a) // kCRC
	hdr.WriteByte(0x01) // AllAreDefined = 1
	_ = binary.Write(&hdr, binary.LittleEndian, crc32.ChecksumIEEE(payload))
	hdr.WriteByte(0x00) // kEnd UnPackInfo
	hdr.WriteByte(0x00) // kEnd MainStreamsInfo

	// kFilesInfo (0x05)
	hdr.WriteByte(0x05)
	writeUint64(&hdr, 1) // NumFiles = 1
	// kName (0x11)
	hdr.WriteByte(0x11)
	var nameBuf bytes.Buffer
	nameBuf.WriteByte(0x00) // External = 0
	for _, r := range filename {
		_ = binary.Write(&nameBuf, binary.LittleEndian, uint16(r))
	}
	_ = binary.Write(&nameBuf, binary.LittleEndian, uint16(0)) // NUL terminator
	writeUint64(&hdr, uint64(nameBuf.Len()))
	hdr.Write(nameBuf.Bytes())
	hdr.WriteByte(0x00) // kEnd FilesInfo
	hdr.WriteByte(0x00) // kEnd Header

	nextHdr := hdr.Bytes()
	var startHdr [20]byte
	binary.LittleEndian.PutUint64(startHdr[0:8], uint64(len(payload)))
	binary.LittleEndian.PutUint64(startHdr[8:16], uint64(len(nextHdr)))
	binary.LittleEndian.PutUint32(startHdr[16:20], crc32.ChecksumIEEE(nextHdr))

	var out bytes.Buffer
	out.Write([]byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}) // signature
	out.Write([]byte{0x00, 0x04})                       // version 0.4
	_ = binary.Write(&out, binary.LittleEndian, crc32.ChecksumIEEE(startHdr[:]))
	out.Write(startHdr[:])
	out.Write(payload)
	out.Write(nextHdr)
	return out.Bytes()
}

func TestExtractZIPPriorityGBKAndGuards(t *testing.T) {
	// 1. ZIP containing ad README.txt + GBK novel.txt + valid EPUB -> picks EPUB by priority.
	var epubBuf bytes.Buffer
	require.NoError(t, WriteReproducibleEPUB(&epubBuf, EPUBMeta{
		Identifier: "urn:test:1", Title: "三体", Author: "刘慈欣",
	}, []EPUBChapter{{Index: 0, Title: "第一章", CleanXHTML: func() []byte { x, _ := BuildChapterXHTML("第一章", "正文"); return x }()}}))

	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w1, _ := zw.Create("README说明.txt")
	_, _ = w1.Write([]byte("广告网站"))
	w2, _ := zw.Create("novel.txt")
	gbkBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("第一章 你好世界"))
	require.NoError(t, err)
	_, _ = w2.Write(gbkBytes)
	w3, _ := zw.Create("book.epub")
	_, _ = w3.Write(epubBuf.Bytes())
	require.NoError(t, zw.Close())

	assert.Equal(t, "zip", SniffArchiveKind(zbuf.Bytes()))
	res, payload, err := ExtractSingleBookBytes(zbuf.Bytes(), "zip", ExtractOptions{TranscodeTXTToUTF8: true})
	require.NoError(t, err)
	assert.Equal(t, EPUB, res.Format)
	assert.Equal(t, "book.epub", res.OriginalEntryName)
	assert.True(t, LooksLikeEPUBHeader(payload))

	// 2. ZIP with only GBK TXT transcodes cleanly to UTF-8.
	var ztxt bytes.Buffer
	zw2 := zip.NewWriter(&ztxt)
	wt, _ := zw2.Create("story.txt")
	_, _ = wt.Write(gbkBytes)
	require.NoError(t, zw2.Close())
	res2, payload2, err := ExtractSingleBookBytes(ztxt.Bytes(), "zip", ExtractOptions{TranscodeTXTToUTF8: true})
	require.NoError(t, err)
	assert.Equal(t, TXT, res2.Format)
	assert.Equal(t, "第一章 你好世界", string(payload2))

	// 3. Path traversal in ZIP is rejected.
	var zbad bytes.Buffer
	zw3 := zip.NewWriter(&zbad)
	wb, _ := zw3.Create("../evil.txt")
	_, _ = wb.Write([]byte("boom"))
	require.NoError(t, zw3.Close())
	_, _, err = ExtractSingleBookBytes(zbad.Bytes(), "zip", ExtractOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "traversal")
}

func TestExtractPureGo7zArchive(t *testing.T) {
	var epubBuf bytes.Buffer
	chXHTML, _ := BuildChapterXHTML("序章", "这是 7z 压缩包内的正版 EPUB 内容。")
	require.NoError(t, WriteReproducibleEPUB(&epubBuf, EPUBMeta{
		Identifier: "urn:test:7z", Title: "七压测试", Author: "测试作者",
	}, []EPUBChapter{{Index: 0, Title: "序章", CleanXHTML: chXHTML}}))

	archive7z := buildMinimal7zCopyArchive(t, "nested/sevenzip-book.epub", epubBuf.Bytes())
	assert.Equal(t, "7z", SniffArchiveKind(archive7z))

	res, extracted, err := ExtractSingleBookBytes(archive7z, "7z", ExtractOptions{TranscodeTXTToUTF8: true})
	require.NoError(t, err)
	assert.Equal(t, EPUB, res.Format)
	assert.Equal(t, "sevenzip-book.epub", res.OriginalEntryName)
	assert.Equal(t, epubBuf.Bytes(), extracted)
}

type releaseAfterFirstRead struct {
	data        []byte
	done        chan struct{}
	reads       int
	releaseOnce bool
}

func (r *releaseAfterFirstRead) Read(p []byte) (int, error) {
	r.reads++
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	if !r.releaseOnce {
		r.releaseOnce = true
		<-r.done
	}
	return 0, io.EOF
}

type notifyWriter struct {
	out   bytes.Buffer
	first chan struct{}
}

func (w *notifyWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if n > 0 {
		select {
		case w.first <- struct{}{}:
		default:
		}
	}
	return n, err
}

func TestStreamDecodeTextToUTF8IsStreamingAndBounded(t *testing.T) {
	chunk := bytes.Repeat([]byte("hello streaming "), 4096) // ~64 KiB
	rel := make(chan struct{})
	r := &releaseAfterFirstRead{data: chunk, done: rel}
	w := &notifyWriter{first: make(chan struct{}, 1)}

	done := make(chan error, 1)
	var n int64
	go func() {
		var err error
		n, err = StreamDecodeTextToUTF8(r, w, 1<<20)
		done <- err
	}()

	select {
	case <-w.first:
		// First output arrived while the reader is still open: no whole-input buffering.
		close(rel)
	case <-time.After(2 * time.Second):
		close(rel)
		t.Fatal("StreamDecodeTextToUTF8 buffered the whole input before writing output")
	}
	require.NoError(t, <-done)
	assert.Equal(t, int64(len(chunk)), n)
	assert.Equal(t, chunk, w.out.Bytes())

	// Decoded output exceeding maxBytes returns an archive_bomb error.
	var out bytes.Buffer
	_, err := StreamDecodeTextToUTF8(bytes.NewReader(chunk), &out, 32)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "archive_bomb")

	// Invalid UTF-8 GBK stream still transcodes in streaming mode.
	gbk, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("你好世界"))
	require.NoError(t, err)
	out.Reset()
	nGBK, err := StreamDecodeTextToUTF8(bytes.NewReader(gbk), &out, 1024)
	require.NoError(t, err)
	assert.Equal(t, int64(len("你好世界")), nGBK)
	assert.Equal(t, "你好世界", out.String())
}

func TestBuildChapterXHTMLStripsIllegalXMLControls(t *testing.T) {
	title := "标题\x00\x01"
	text := "第一段\x00\x0b正文\ufffe\n第二段\x1f内容\x0c"
	xhtml, sum := BuildChapterXHTML(title, text)
	require.NotEmpty(t, sum)
	assert.NotContains(t, string(xhtml), "\x00")
	assert.NotContains(t, string(xhtml), "\x0b")
	assert.NotContains(t, string(xhtml), "\x1f")
	assert.NotContains(t, string(xhtml), "\ufffe")
	dec := xml.NewDecoder(bytes.NewReader(xhtml))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "generated XHTML must be valid XML 1.0")
	}
	assert.Contains(t, string(xhtml), "第一段正文")
	assert.Contains(t, string(xhtml), "第二段内容")
}

func TestValidateBookReaderAtRejectsArchivePathTraversalAndContextCancel(t *testing.T) {
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w1, _ := zw.Create("nested/ok.txt")
	_, _ = w1.Write([]byte("safe"))
	w2, _ := zw.Create("../escape.txt")
	_, _ = w2.Write([]byte("evil"))
	require.NoError(t, zw.Close())
	err := ValidateBookBytes(zbuf.Bytes(), CBZ)
	require.Error(t, err)

	// EPUB with traversal entry also rejected.
	var ebuf bytes.Buffer
	ezw := zip.NewWriter(&ebuf)
	c1, _ := ezw.Create("META-INF/container.xml")
	_, _ = c1.Write([]byte(`<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`))
	c2, _ := ezw.Create("../evil.xhtml")
	_, _ = c2.Write([]byte("x"))
	require.NoError(t, ezw.Close())
	require.Error(t, ValidateBookBytes(ebuf.Bytes(), EPUB))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = ExtractSingleBookBytesContext(ctx, zbuf.Bytes(), "zip", ExtractOptions{})
	require.ErrorIs(t, err, context.Canceled)
}
