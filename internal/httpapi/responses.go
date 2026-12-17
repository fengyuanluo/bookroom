package httpapi

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"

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
}

func (f fileResponse) write(w http.ResponseWriter) error {
	var rs io.ReadSeeker
	if f.data != nil {
		rs = bytes.NewReader(f.data)
	} else {
		fh, err := os.Open(f.file.Path)
		if err != nil {
			http.Error(w, "file not found", http.StatusNotFound)
			return nil
		}
		defer fh.Close()
		rs = fh
	}
	h := w.Header()
	h.Set("Content-Type", f.file.MIME)
	h.Set("X-Content-Type-Options", "nosniff")
	if !f.attachment {
		// Inline file/cover/storage responses must never execute as a
		// same-origin document (F-45).
		h.Set("Content-Security-Policy", "sandbox")
	}
	if f.etag != "" {
		h.Set("ETag", `"`+f.etag+`"`)
	}
	if f.cache != "" {
		h.Set("Cache-Control", f.cache)
	}
	if f.attachment {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.file.Name}))
	}
	http.ServeContent(w, f.req, f.file.Name, f.file.Modified, rs)
	return nil
}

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
