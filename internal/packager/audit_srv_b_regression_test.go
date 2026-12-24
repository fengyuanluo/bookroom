package packager

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"hash/crc32"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

func TestAudit_S5_06_ZIPForgedCompressedSizeBlocked(t *testing.T) {
	var raw bytes.Buffer
	zw := zip.NewWriter(&raw)
	fh := &zip.FileHeader{Name: "bomb.txt", Method: zip.Deflate}
	w, err := zw.CreateHeader(fh)
	require.NoError(t, err)
	_, err = w.Write(bytes.Repeat([]byte("A"), 2<<20))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	buf := append([]byte(nil), raw.Bytes()...)
	// Clear data-descriptor flag and forge compressed size to equal uncompressed size in LFH & CDH.
	lfhFlag := binary.LittleEndian.Uint16(buf[6:8])
	binary.LittleEndian.PutUint16(buf[6:8], lfhFlag&^0x08)
	cdOff := bytes.LastIndex(buf, []byte{0x50, 0x4b, 0x01, 0x02})
	require.Greater(t, cdOff, 0)
	cdFlag := binary.LittleEndian.Uint16(buf[cdOff+8 : cdOff+10])
	binary.LittleEndian.PutUint16(buf[cdOff+8:cdOff+10], cdFlag&^0x08)
	crc := binary.LittleEndian.Uint32(buf[cdOff+16 : cdOff+20])
	uncomp := binary.LittleEndian.Uint32(buf[cdOff+24 : cdOff+28])
	binary.LittleEndian.PutUint32(buf[14:18], crc)
	binary.LittleEndian.PutUint32(buf[18:22], uncomp)
	binary.LittleEndian.PutUint32(buf[22:26], uncomp)
	binary.LittleEndian.PutUint32(buf[cdOff+20:cdOff+24], uncomp)

	_, _, err = ExtractSingleBookBytesContext(context.Background(), buf, "zip", ExtractOptions{
		MaxBytes: 10 << 20,
		MaxRatio: 10,
	})
	assert.Error(t, err, "forged compressed size must not bypass ZIP ratio guard")
}

func buildMinimalRAR5ForTest(name string, unpackedSize uint64, packedData []byte) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x52, 0x61, 0x72, 0x21, 0x1a, 0x07, 0x01, 0x00})
	writeBlock := func(htype, flags uint64, body []byte, dataSize *uint64, data []byte) {
		var hdr bytes.Buffer
		var tmp [binary.MaxVarintLen64]byte
		putU := func(v uint64) {
			n := binary.PutUvarint(tmp[:], v)
			hdr.Write(tmp[:n])
		}
		putU(htype)
		putU(flags)
		if dataSize != nil {
			putU(*dataSize)
		}
		hdr.Write(body)
		var sizeAndHdr bytes.Buffer
		n := binary.PutUvarint(tmp[:], uint64(hdr.Len()))
		sizeAndHdr.Write(tmp[:n])
		sizeAndHdr.Write(hdr.Bytes())
		_ = binary.Write(&out, binary.LittleEndian, crc32.ChecksumIEEE(sizeAndHdr.Bytes()))
		out.Write(sizeAndHdr.Bytes())
		if len(data) > 0 {
			out.Write(data)
		}
	}
	writeBlock(1, 0, []byte{0x00}, nil, nil)
	var fh bytes.Buffer
	var tmp [binary.MaxVarintLen64]byte
	putU := func(v uint64) {
		n := binary.PutUvarint(tmp[:], v)
		fh.Write(tmp[:n])
	}
	putU(0)
	putU(unpackedSize)
	putU(0)
	putU(0)
	putU(0)
	putU(uint64(len(name)))
	fh.WriteString(name)
	ds := uint64(len(packedData))
	writeBlock(2, 0x02, fh.Bytes(), &ds, packedData)
	writeBlock(5, 0, []byte{0x00}, nil, nil)
	return out.Bytes()
}

func TestAudit_S5_07_RARNegativeUnpackedSizeBlocked(t *testing.T) {
	rarBytes := buildMinimalRAR5ForTest("book.txt", ^uint64(99), []byte("hello world"))
	_, _, err := ExtractSingleBookBytesContext(context.Background(), rarBytes, "rar", ExtractOptions{
		MaxBytes: 1 << 20,
		MaxRatio: 10,
	})
	assert.Error(t, err, "negative RAR5 UnPackedSize must be rejected")
}

func buildSolid7zCopyForTest(names []string, payloads [][]byte) []byte {
	writeUint64 := func(buf *bytes.Buffer, v uint64) {
		switch {
		case v < 0x80:
			buf.WriteByte(byte(v))
		case v < 1<<14:
			buf.WriteByte(byte(0x80 | (v >> 8)))
			buf.WriteByte(byte(v & 0xff))
		default:
			buf.WriteByte(0xe0)
			buf.WriteByte(byte(v & 0xff))
			buf.WriteByte(byte((v >> 8) & 0xff))
			buf.WriteByte(byte((v >> 16) & 0xff))
		}
	}
	var stream bytes.Buffer
	for _, p := range payloads {
		stream.Write(p)
	}
	raw := stream.Bytes()

	var hdr bytes.Buffer
	hdr.WriteByte(0x01)
	hdr.WriteByte(0x04)
	hdr.WriteByte(0x06)
	writeUint64(&hdr, 0)
	writeUint64(&hdr, 1)
	hdr.WriteByte(0x09)
	writeUint64(&hdr, uint64(len(raw)))
	hdr.WriteByte(0x00)
	hdr.WriteByte(0x07)
	hdr.WriteByte(0x0b)
	writeUint64(&hdr, 1)
	hdr.WriteByte(0x00)
	writeUint64(&hdr, 1)
	hdr.WriteByte(0x01)
	hdr.WriteByte(0x00)
	hdr.WriteByte(0x0c)
	writeUint64(&hdr, uint64(len(raw)))
	hdr.WriteByte(0x0a)
	hdr.WriteByte(0x01)
	_ = binary.Write(&hdr, binary.LittleEndian, crc32.ChecksumIEEE(raw))
	hdr.WriteByte(0x00)
	if len(payloads) > 1 {
		hdr.WriteByte(0x08)
		hdr.WriteByte(0x0d)
		writeUint64(&hdr, uint64(len(payloads)))
		hdr.WriteByte(0x09)
		for _, p := range payloads[:len(payloads)-1] {
			writeUint64(&hdr, uint64(len(p)))
		}
		hdr.WriteByte(0x00)
	}
	hdr.WriteByte(0x00)
	hdr.WriteByte(0x05)
	writeUint64(&hdr, uint64(len(names)))
	hdr.WriteByte(0x11)
	var nameBuf bytes.Buffer
	nameBuf.WriteByte(0x00)
	for _, nm := range names {
		for _, r := range nm {
			_ = binary.Write(&nameBuf, binary.LittleEndian, uint16(r))
		}
		_ = binary.Write(&nameBuf, binary.LittleEndian, uint16(0))
	}
	writeUint64(&hdr, uint64(nameBuf.Len()))
	hdr.Write(nameBuf.Bytes())
	hdr.WriteByte(0x00)
	hdr.WriteByte(0x00)

	nextHdr := hdr.Bytes()
	var out bytes.Buffer
	out.Write([]byte{0x37, 0x7a, 0xbc, 0xaf, 0x27, 0x1c, 0x00, 0x04})
	startHdrPos := out.Len()
	out.Write(make([]byte, 24))
	out.Write(raw)
	out.Write(nextHdr)

	var startHdr bytes.Buffer
	_ = binary.Write(&startHdr, binary.LittleEndian, uint64(len(raw)))
	_ = binary.Write(&startHdr, binary.LittleEndian, uint64(len(nextHdr)))
	_ = binary.Write(&startHdr, binary.LittleEndian, crc32.ChecksumIEEE(nextHdr))
	startCRC := crc32.ChecksumIEEE(startHdr.Bytes())
	buf := out.Bytes()
	binary.LittleEndian.PutUint32(buf[startHdrPos:startHdrPos+4], startCRC)
	copy(buf[startHdrPos+4:startHdrPos+24], startHdr.Bytes())
	return buf
}

func TestAudit_S5_12_SevenZipDuplicateAndSolidSkipCap(t *testing.T) {
	dup := buildSolid7zCopyForTest([]string{"book.txt", "book.txt"}, [][]byte{[]byte("first"), []byte("second")})
	_, _, err := ExtractSingleBookBytesContext(context.Background(), dup, "7z", ExtractOptions{})
	assert.Error(t, err, "duplicate 7z entry names must be rejected")

	// Solid preceding entries whose combined size exceeds MaxBytes*2 must be rejected before f.Open().
	solid := buildSolid7zCopyForTest(
		[]string{"pad1.bin", "pad2.bin", "book.txt"},
		[][]byte{bytes.Repeat([]byte("x"), 2048), bytes.Repeat([]byte("y"), 2048), []byte("valid text content")},
	)
	_, _, err = ExtractSingleBookBytesContext(context.Background(), solid, "7z", ExtractOptions{
		MaxBytes: 1024,
	})
	assert.Error(t, err, "solid 7z preceding skipped bytes above budget must be rejected")
}

func TestAudit_S5_08_S5_15_CoverXHTMLSanitizedAndMagicSniffed(t *testing.T) {
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	var epubBuf bytes.Buffer
	err := WriteReproducibleEPUB(&epubBuf, EPUBMeta{
		Title:      "Cover & Lang Test",
		Author:     "Tester",
		Language:   "en\x01",
		CoverBytes: gifBytes,
		CoverMIME:  "image/jpeg", // intentionally mismatched hint
	}, []EPUBChapter{{Index: 0, Title: "Ch1", CleanXHTML: []byte("<html/>")}})
	require.NoError(t, err)

	zr, err := zip.NewReader(bytes.NewReader(epubBuf.Bytes()), int64(epubBuf.Len()))
	require.NoError(t, err)

	var coverXHTML, opfXML []byte
	var foundGIF bool
	for _, f := range zr.File {
		if f.Name == "OEBPS/images/cover.gif" {
			foundGIF = true
		}
		if f.Name == "OEBPS/cover.xhtml" || f.Name == "OEBPS/content.opf" {
			rc, oerr := f.Open()
			require.NoError(t, oerr)
			b, rerr := io.ReadAll(rc)
			_ = rc.Close()
			require.NoError(t, rerr)
			if f.Name == "OEBPS/cover.xhtml" {
				coverXHTML = b
			} else {
				opfXML = b
			}
		}
	}
	assert.True(t, foundGIF, "GIF magic bytes must override mismatched CoverMIME hint")
	assert.Contains(t, string(opfXML), `media-type="image/gif"`)
	require.NotEmpty(t, coverXHTML)

	dec := xml.NewDecoder(bytes.NewReader(coverXHTML))
	for {
		_, err = dec.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "cover.xhtml must be strictly well-formed XML even with C0 control in Language")
	}

	ext, mime := detectCoverFormat([]byte("\x89PNG\r\n\x1a\nxxxx"), "image/jpeg")
	assert.Equal(t, "png", ext)
	assert.Equal(t, "image/png", mime)
}

func TestAudit_S5_16_S5_17_E1_08_TXTControlsAndArchivePath(t *testing.T) {
	var txtBuf bytes.Buffer
	err := WriteStaticTXT(&txtBuf, EPUBMeta{
		Title:       "Bad\x00Title\x01",
		Author:      "Auth\x00or",
		Description: "Desc\x02Line",
	}, []TXTChapter{{Title: "Ch\x001", Content: "Hello\x00World\x01\nSecond line"}})
	require.NoError(t, err)
	assert.NotContains(t, txtBuf.String(), "\x00")
	assert.NotContains(t, txtBuf.String(), "\x01")
	assert.NoError(t, ValidateBookBytes(txtBuf.Bytes(), TXT))

	assert.Error(t, ValidateBookBytes([]byte("hello\x01world"), TXT))
	assert.Error(t, ValidateBookBytes([]byte("hello\x0bworld"), TXT))
	assert.Error(t, ValidateBookBytes([]byte("hello\xef\xbf\xbe"), TXT))
	assert.Error(t, ValidateBookBytes([]byte("hello\xef\xbf\xbf"), TXT))
	assert.NoError(t, ValidateBookBytes([]byte("hello\tworld\r\nsecond line\n"), TXT))

	assert.Error(t, validateArchivePath("dir/book\r\n.txt"))
	assert.Error(t, validateArchivePath("dir/book\n.txt"))
	assert.Error(t, validateArchivePath("dir/book\x01.txt"))
	assert.NoError(t, validateArchivePath("dir/book.txt"))
}

func TestAudit_S5_18_Big5GB18030AndLargeUTF8Detection(t *testing.T) {
	big5Orig := "繁體中文測試，這是一段標準的繁體中文小說內容。「你好！」"
	big5Bytes, err := traditionalchinese.Big5.NewEncoder().Bytes([]byte(big5Orig))
	require.NoError(t, err)
	assert.Equal(t, big5Orig, string(DecodeTextBytesToUTF8(big5Bytes)))

	var big5Stream bytes.Buffer
	_, err = StreamDecodeTextToUTF8(bytes.NewReader(big5Bytes), &big5Stream, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, big5Orig, big5Stream.String())

	gbOrig := "第一章 简体中文测试，这是一段标准的简体中文小说内容。“你好！”"
	gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(gbOrig))
	require.NoError(t, err)
	assert.Equal(t, gbOrig, string(DecodeTextBytesToUTF8(gbBytes)))

	largePrefix := strings.Repeat("a", 8192) + "中文内容"
	var utf8Stream bytes.Buffer
	_, err = StreamDecodeTextToUTF8(strings.NewReader(largePrefix), &utf8Stream, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, largePrefix, utf8Stream.String())
}
