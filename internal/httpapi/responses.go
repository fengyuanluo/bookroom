package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/library"
	"bookroom/internal/opds"
)

// rawJSONResponse writes pre-serialized JSON bytes without re-encoding per request.
type rawJSONResponse []byte

func (r rawJSONResponse) VisitGetOpenAPIResponse(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(r)))
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(r)
	return err
}

// fileResponse serves a file (or pre-rendered bytes) with Range, conditional requests and HEAD via
// http.ServeContent. It satisfies every generated response interface that returns file bytes.
type fileResponse struct {
	req        *http.Request
	file       library.File
	data       []byte
	etag       string
	attachment bool
	cache      string
	release    func()
}

func (f fileResponse) write(w http.ResponseWriter) error {
	if f.release != nil {
		defer f.release()
	}
	h := w.Header()
	h.Set("Content-Type", f.file.MIME)
	h.Set("X-Content-Type-Options", "nosniff")
	if !f.attachment {
		// Inline file/cover/storage responses must never execute as a
		// same-origin document (F-45).
		h.Set("Content-Security-Policy", "sandbox")
	}
	if f.cache != "" {
		h.Set("Cache-Control", f.cache)
	}
	if f.attachment {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.file.Name}))
	}
	origSize := f.file.Size
	if origSize <= 0 && f.data != nil {
		origSize = int64(len(f.data))
	}
	if origSize > 0 {
		h.Set("X-Content-Length", strconv.FormatInt(origSize, 10))
	}
	compressibleText := library.IsCompressibleTextMIME(f.file.MIME)
	if compressibleText {
		addVaryHeader(h, "Accept-Encoding")
	}
	if f.etag != "" {
		h.Set("ETag", `"`+f.etag+`"`)
	}

	// Pre-check 304 and HEAD before touching the filesystem / FUSE mount.
	if f.req != nil && (f.req.Method == http.MethodGet || f.req.Method == http.MethodHead) {
		if f.etag != "" && ifNoneMatch(f.req.Header.Get("If-None-Match"), `"`+f.etag+`"`) {
			if compressibleText && f.req.Header.Get("Range") == "" && acceptsGzip(f.req.Header.Get("Accept-Encoding")) {
				h.Set("ETag", `W/"`+f.etag+`"`)
			}
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		if f.req.Header.Get("If-None-Match") == "" && !f.file.Modified.IsZero() {
			if ims := strings.TrimSpace(f.req.Header.Get("If-Modified-Since")); ims != "" {
				if t, err := http.ParseTime(ims); err == nil && !f.file.Modified.Truncate(time.Second).After(t) {
					w.WriteHeader(http.StatusNotModified)
					return nil
				}
			}
		}
		if f.req.Method == http.MethodHead && f.data == nil && f.file.Size > 0 && f.req.Header.Get("Range") == "" {
			h.Set("Accept-Ranges", "bytes")
			h.Set("Content-Length", strconv.FormatInt(f.file.Size, 10))
			if !f.file.Modified.IsZero() {
				h.Set("Last-Modified", f.file.Modified.UTC().Format(http.TimeFormat))
			}
			w.WriteHeader(http.StatusOK)
			return nil
		}
	}

	if f.data != nil {
		http.ServeContent(w, f.req, f.file.Name, f.file.Modified, bytes.NewReader(f.data))
		return nil
	}

	servePath := f.file.Path
	if f.file.HotCache != nil && f.file.Hash != "" {
		reqCtx := context.Background()
		if f.req != nil {
			reqCtx = f.req.Context()
		}
		resolvedPath, gzPath, gzSize, _, err := f.file.HotCache.Resolve(reqCtx, f.file.Hash, f.file.Path, f.file.Size, compressibleText)
		if err != nil {
			writeOpenFileError(w, f.file.Path, err)
			return nil
		}
		servePath = resolvedPath
		if gzPath != "" && gzSize > 0 && f.req != nil && f.req.Method == http.MethodGet &&
			f.req.Header.Get("Range") == "" && acceptsGzip(f.req.Header.Get("Accept-Encoding")) {
			if gzFile, gerr := os.Open(gzPath); gerr == nil {
				defer gzFile.Close()
				h.Set("Content-Encoding", "gzip")
				addVaryHeader(h, "Accept-Encoding")
				h.Set("Content-Length", strconv.FormatInt(gzSize, 10))
				if f.etag != "" {
					h.Set("ETag", `W/"`+f.etag+`"`)
				}
				if !f.file.Modified.IsZero() {
					h.Set("Last-Modified", f.file.Modified.UTC().Format(http.TimeFormat))
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.Copy(w, gzFile)
				return nil
			}
		}
	}

	fh, err := os.Open(servePath)
	if err != nil {
		writeOpenFileError(w, servePath, err)
		return nil
	}
	defer fh.Close()
	http.ServeContent(w, f.req, f.file.Name, f.file.Modified, fh)
	return nil
}

func writeOpenFileError(w http.ResponseWriter, path string, err error) {
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	slog.Warn("httpapi: open library file failed", "path", path, "err", err)
	http.Error(w, "storage temporarily unavailable", http.StatusServiceUnavailable)
}

func addVaryHeader(h http.Header, val string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), val) {
				return
			}
		}
	}
	h.Add("Vary", val)
}

var _ = slices.Contains[[]string, string]

func (f fileResponse) VisitDownloadBookResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f fileResponse) VisitGetBookCoverResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f fileResponse) VisitOpdsDownloadResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f fileResponse) VisitOpdsCoverResponse(w http.ResponseWriter) error        { return f.write(w) }
func (f fileResponse) VisitStorageGetObjectResponse(w http.ResponseWriter) error { return f.write(w) }

// feedResponse writes an OPDS document with its exact media type (profile and kind parameters included).
type feedResponse struct{ opds.Feed }

func (f feedResponse) write(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", f.ContentType+";charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(f.Body)))
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(f.Body)
	return err
}

func (f feedResponse) VisitOpdsRootResponse(w http.ResponseWriter) error       { return f.write(w) }
func (f feedResponse) VisitOpdsBooksResponse(w http.ResponseWriter) error      { return f.write(w) }
func (f feedResponse) VisitOpdsShelfResponse(w http.ResponseWriter) error      { return f.write(w) }
func (f feedResponse) VisitOpdsTagsResponse(w http.ResponseWriter) error       { return f.write(w) }
func (f feedResponse) VisitOpdsSearchResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f feedResponse) VisitOpdsOpenSearchResponse(w http.ResponseWriter) error { return f.write(w) }
