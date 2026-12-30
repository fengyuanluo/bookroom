package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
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

// fileResponse serves a file (or pre-rendered bytes) with Range, conditional requests, HEAD,
// and S3 presigned 307 redirects. It satisfies every generated response interface that returns
// or probes file bytes.
type fileResponse struct {
	req        *http.Request
	file       library.File
	data       []byte
	etag       string
	attachment bool
	cache      string
	release    func()
	blobs      blobstore.Store
	sizeKnown  bool
	statSize   func(context.Context) (int64, error)
}

func (f fileResponse) write(w http.ResponseWriter) error {
	if f.release != nil {
		defer f.release()
	}
	isRemote := f.blobs != nil && f.blobs.Backend() == blobstore.BackendS3 && f.file.BlobKey != ""
	var disp string
	if f.attachment {
		disp = blobstore.FormatAttachmentDisposition(f.file.Name)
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
		h.Set("Content-Disposition", disp)
	}
	origSize := f.file.Size
	if origSize <= 0 && f.data != nil {
		origSize = int64(len(f.data))
	}
	if origSize > 0 {
		h.Set("X-Content-Length", strconv.FormatInt(origSize, 10))
	}
	compressibleText := !isRemote && f.data == nil && library.IsCompressibleTextMIME(f.file.MIME)
	if compressibleText {
		addVaryHeader(h, "Accept-Encoding")
	}
	if f.etag != "" {
		h.Set("ETag", `"`+f.etag+`"`)
	}

	reqCtx := context.Background()
	if f.req != nil {
		reqCtx = f.req.Context()
	}

	// Pre-check 304 and HEAD before touching the filesystem / FUSE mount / S3.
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
		if f.req.Method == http.MethodHead && f.data == nil {
			if f.file.Size > 0 && (f.req.Header.Get("Range") == "" || isRemote) {
				h.Set("Accept-Ranges", "bytes")
				h.Set("Content-Length", strconv.FormatInt(f.file.Size, 10))
				if !f.file.Modified.IsZero() {
					h.Set("Last-Modified", f.file.Modified.UTC().Format(http.TimeFormat))
				}
				w.WriteHeader(http.StatusOK)
				return nil
			}
			// Never emit a 307 to a GET-presigned S3 URL in response to HEAD (SigV4 method mismatch).
			if isRemote {
				sz := f.file.Size
				if sz <= 0 && !f.sizeKnown {
					var err error
					if f.statSize != nil {
						sz, err = f.statSize(reqCtx)
					} else {
						var info blobstore.ObjectInfo
						info, err = f.blobs.Stat(reqCtx, f.file.BlobKey)
						sz = info.Size
					}
					if err != nil {
						writeOpenFileError(w, f.file.BlobKey, err)
						return nil
					}
				}
				h.Set("Accept-Ranges", "bytes")
				h.Set("Content-Length", strconv.FormatInt(sz, 10))
				if sz > 0 {
					h.Set("X-Content-Length", strconv.FormatInt(sz, 10))
				}
				if !f.file.Modified.IsZero() {
					h.Set("Last-Modified", f.file.Modified.UTC().Format(http.TimeFormat))
				}
				w.WriteHeader(http.StatusOK)
				return nil
			}
		}
	}

	if f.data != nil {
		http.ServeContent(w, f.req, f.file.Name, f.file.Modified, bytes.NewReader(f.data))
		return nil
	}

	if isRemote {
		opts := blobstore.PresignGetOptions{
			ContentType: f.file.MIME,
		}
		if f.attachment {
			opts.ContentDisposition = disp
		}
		signedURL, ok, err := f.blobs.PresignGet(reqCtx, f.file.BlobKey, opts)
		if err != nil || !ok {
			if err == nil {
				err = errors.New("presigned URL unavailable")
			}
			writeOpenFileError(w, f.file.BlobKey, err)
			return nil
		}
		// Never cache a 307 containing an expiring presigned signature; payload headers are
		// carried on the presigned S3 response via response-content-{type,disposition}.
		// Preserve existing Vary tokens (e.g. Vary: Origin set by corsMiddleware).
		h.Del("Content-Type")
		h.Del("Content-Length")
		h.Del("Content-Disposition")
		h.Set("Cache-Control", "private, no-store")
		h.Set("Location", signedURL)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return nil
	}

	if f.file.HotCache != nil && f.file.Hash != "" {
		preferGzip := compressibleText && f.req != nil && f.req.Method == http.MethodGet &&
			f.req.Header.Get("Range") == "" && acceptsGzip(f.req.Header.Get("Accept-Encoding"))
		res, err := f.file.HotCache.ResolveOpen(reqCtx, f.file.Hash, f.file.Path, f.file.Size, compressibleText, preferGzip)
		if err != nil {
			writeOpenFileError(w, f.file.Path, err)
			return nil
		}
		defer res.File.Close()
		if res.IsGzip {
			h.Set("Content-Encoding", "gzip")
			addVaryHeader(h, "Accept-Encoding")
			h.Set("Content-Length", strconv.FormatInt(res.Size, 10))
			if f.etag != "" {
				h.Set("ETag", `W/"`+f.etag+`"`)
			}
			if !f.file.Modified.IsZero() {
				h.Set("Last-Modified", f.file.Modified.UTC().Format(http.TimeFormat))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.Copy(w, res.File)
			return nil
		}
		http.ServeContent(w, f.req, f.file.Name, f.file.Modified, res.File)
		return nil
	}

	fh, err := os.Open(f.file.Path)
	if err != nil {
		writeOpenFileError(w, f.file.Path, err)
		return nil
	}
	defer fh.Close()
	http.ServeContent(w, f.req, f.file.Name, f.file.Modified, fh)
	return nil
}

func writeOpenFileError(w http.ResponseWriter, path string, err error) {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, blobstore.ErrNotExist) {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	if ae, ok := apperr.As(err); ok && ae.Status == http.StatusNotFound {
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

func (f fileResponse) VisitDownloadBookResponse(w http.ResponseWriter) error      { return f.write(w) }
func (f fileResponse) VisitHeadDownloadBookResponse(w http.ResponseWriter) error  { return f.write(w) }
func (f fileResponse) VisitGetBookCoverResponse(w http.ResponseWriter) error      { return f.write(w) }
func (f fileResponse) VisitHeadBookCoverResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f fileResponse) VisitOpdsDownloadResponse(w http.ResponseWriter) error      { return f.write(w) }
func (f fileResponse) VisitHeadOpdsDownloadResponse(w http.ResponseWriter) error  { return f.write(w) }
func (f fileResponse) VisitOpdsCoverResponse(w http.ResponseWriter) error         { return f.write(w) }
func (f fileResponse) VisitHeadOpdsCoverResponse(w http.ResponseWriter) error     { return f.write(w) }
func (f fileResponse) VisitStorageGetObjectResponse(w http.ResponseWriter) error  { return f.write(w) }
func (f fileResponse) VisitHeadStorageObjectResponse(w http.ResponseWriter) error { return f.write(w) }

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
