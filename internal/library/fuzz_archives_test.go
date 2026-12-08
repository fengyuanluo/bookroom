package library

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const maxFuzzArchiveBytes = 256 << 10

func makeSeedZIP(entries map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		if w, err := zw.Create(name); err == nil {
			_, _ = w.Write([]byte(body))
		}
	}
	_ = zw.Close()
	return buf.Bytes()
}

func FuzzValidateAndParseEPUB(f *testing.F) {
	f.Add(makeSeedZIP(map[string]string{
		"mimetype":               "application/epub+zip",
		"META-INF/container.xml": `<?xml version="1.0"?><container version="1.0"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"OEBPS/content.opf":      `<?xml version="1.0"?><package version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Seed</dc:title><dc:creator>Auth</dc:creator></metadata><manifest><item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/></manifest></package>`,
		"OEBPS/ch1.xhtml":        `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>Hello</p></body></html>`,
	}))
	f.Add(makeSeedZIP(map[string]string{
		"mimetype":               "application/epub+zip",
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`,
		"content.opf":            `<package><manifest><item id="c" href="evil.xhtml" media-type="application/xhtml+xml"/></manifest></package>`,
		"evil.xhtml":             `<html><body onclick="alert(1)"><script>x</script></body></html>`,
	}))
	f.Add(makeSeedZIP(map[string]string{
		"../escape.txt": "bad",
	}))
	f.Add([]byte("<!DOCTYPE html><html><title>Just a moment</title></html>"))
	f.Add([]byte("not a zip"))

	dir := f.TempDir()
	target := filepath.Join(dir, "fuzz.epub")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzArchiveBytes {
			return
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		err := ValidateBookFile(target, EPUB)
		m := Parse(context.Background(), target, EPUB, "fuzz.epub")
		if len(m.Cover) > maxCoverBytes {
			t.Fatalf("cover length %d exceeds maxCoverBytes", len(m.Cover))
		}
		if err == nil {
			zr, zerr := zip.OpenReader(target)
			if zerr != nil {
				t.Fatalf("ValidateBookFile succeeded on invalid zip: %v", zerr)
			}
			defer zr.Close()
			if len(zr.File) > maxZIPEntries {
				t.Fatalf("validated EPUB exceeded maxZIPEntries: %d", len(zr.File))
			}
			for _, e := range zr.File {
				if !validateZipEntryPath(e.Name) {
					t.Fatalf("validated EPUB allowed unsafe entry path %q", e.Name)
				}
				ext := strings.ToLower(path.Ext(e.Name))
				if ext == ".js" || ext == ".mjs" {
					t.Fatalf("validated EPUB allowed script entry %q", e.Name)
				}
			}
		}
	})
}

func FuzzValidateAndParseCBZ(f *testing.F) {
	f.Add(makeSeedZIP(map[string]string{
		"ComicInfo.xml": `<ComicInfo><Title>Vol 1</Title><Writer>A, B</Writer><PageCount>1</PageCount></ComicInfo>`,
		"001.png":       "\x89PNG\r\n\x1a\nseed",
	}))
	f.Add(makeSeedZIP(map[string]string{
		"../../escape.png": "bad",
	}))
	f.Add(makeSeedZIP(map[string]string{
		`dir\back.jpg`: "bad",
	}))
	f.Add([]byte("<html><head></head></html>"))
	f.Add([]byte("corrupt cbz bytes"))

	dir := f.TempDir()
	target := filepath.Join(dir, "fuzz.cbz")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzArchiveBytes {
			return
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		err := ValidateBookFile(target, CBZ)
		m := Parse(context.Background(), target, CBZ, "fuzz.cbz")
		if len(m.Cover) > maxCoverBytes {
			t.Fatalf("CBZ cover length %d exceeds maxCoverBytes", len(m.Cover))
		}
		if err == nil {
			zr, zerr := zip.OpenReader(target)
			if zerr != nil {
				t.Fatalf("ValidateBookFile succeeded on invalid CBZ zip: %v", zerr)
			}
			defer zr.Close()
			if len(zr.File) > maxZIPEntries {
				t.Fatalf("validated CBZ exceeded maxZIPEntries: %d", len(zr.File))
			}
			for _, e := range zr.File {
				if !validateZipEntryPath(e.Name) {
					t.Fatalf("validated CBZ allowed unsafe entry path %q", e.Name)
				}
			}
		}
	})
}

func FuzzValidateAndParseCBR(f *testing.F) {
	f.Add([]byte("Rar!\x1a\x07\x00"))
	f.Add([]byte("Rar!\x1a\x07\x01\x00cbr-payload"))
	f.Add([]byte("Rar!\x1a\x07\x00\xcf\x90s\x00\x00\x0d\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("<html>not a rar</html>"))
	f.Add([]byte(""))

	dir := f.TempDir()
	target := filepath.Join(dir, "fuzz.cbr")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzArchiveBytes {
			return
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = ValidateBookFile(target, CBR)
		m := Parse(ctx, target, CBR, "fuzz.cbr")
		if len(m.Cover) > maxCoverBytes {
			t.Fatalf("CBR cover length %d exceeds maxCoverBytes", len(m.Cover))
		}
	})
}
