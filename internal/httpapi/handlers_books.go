package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/stats"
)

func (s *Server) ListBooks(ctx context.Context, r api.ListBooksRequestObject) (api.ListBooksResponseObject, error) {
	p := r.Params
	_ = p.Stream // BookRoom primary library server always returns application/json (ADR 0016).
	if p.Sources != nil {
		var want []string
		for _, raw := range *p.Sources {
			for _, part := range strings.Split(raw, ",") {
				if src := strings.TrimSpace(part); src != "" {
					want = append(want, src)
				}
			}
		}
		if len(want) > 0 && !slices.Contains(want, library.LibrarySourceID) {
			return api.ListBooks200JSONResponse{Items: []api.Book{}, Total: 0}, nil
		}
	}
	lq := library.ListQuery{
		Q:         deref(p.Q),
		Precision: p.Precision,
		Shelf:     p.Shelf,
		Recursive: p.Recursive != nil && *p.Recursive,
		Tag:       deref(p.Tag),
		Cursor:    deref(p.Cursor),
		Desc:      p.Order == nil || *p.Order != "asc",
	}
	if p.Format != nil {
		lq.Format = string(*p.Format)
	}
	if p.Status != nil {
		lq.Status = string(*p.Status)
	}
	if p.WorkType != nil {
		lq.WorkType = string(*p.WorkType)
	}
	if p.Sort != nil {
		lq.Sort = string(*p.Sort)
	}
	if p.Limit != nil {
		lq.Limit = *p.Limit
	}
	page, err := s.Lib.List(rc(ctx), currentUser(ctx).ID, lq)
	if err != nil {
		return nil, err
	}
	return api.ListBooks200JSONResponse(modelBookPageToAPI(page)), nil
}

const maxImportCoverBytes = 10 << 20

func (s *Server) UploadBook(ctx context.Context, r api.UploadBookRequestObject) (api.UploadBookResponseObject, error) {
	u := currentUser(ctx)
	// Upload spool/ingest is a long task: bound it globally and per user
	// so concurrent uploads cannot saturate CPU/disk (F-07).
	release, err := s.acquireLongTask(rc(ctx), u.ID, longTaskWeightImport)
	if err != nil {
		return nil, err
	}
	defer release()
	var (
		tmpPath  string
		filename string
		shelf    string
		workID   string
		seedMeta *library.Metadata
		cover    []byte
		coverExt string
	)
	defer func() {
		if tmpPath != "" {
			os.Remove(tmpPath)
		}
	}()
	const maxUploadMultipartParts = 16
	for partCount := 1; ; partCount++ {
		if partCount > maxUploadMultipartParts {
			return nil, apperr.BadRequest("too many multipart parts")
		}
		part, err := r.Body.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, apperr.BadRequest("invalid multipart body: " + err.Error())
		}
		switch part.FormName() {
		case "shelf":
			b, err := io.ReadAll(io.LimitReader(part, 4096))
			part.Close()
			if err != nil {
				return nil, apperr.BadRequest("invalid shelf field")
			}
			shelf = strings.TrimSpace(string(b))
		case "workId":
			b, err := io.ReadAll(io.LimitReader(part, 256))
			part.Close()
			if err != nil {
				return nil, apperr.BadRequest("invalid workId field")
			}
			if w := strings.TrimSpace(string(b)); w != "" {
				if !library.IsWorkID(w) {
					return nil, apperr.BadRequest("invalid workId")
				}
				if !u.IsAdmin {
					return nil, apperr.Forbidden("admin only")
				}
				hasWork, err := s.Lib.HasWork(rc(ctx), w)
				if err != nil {
					return nil, err
				}
				if !hasWork {
					return nil, apperr.NotFound("no such work")
				}
				workID = w
			}
		case "metadata":
			b, err := io.ReadAll(io.LimitReader(part, 1<<20+1))
			part.Close()
			if err != nil {
				return nil, apperr.BadRequest("invalid metadata field")
			}
			if len(b) > 1<<20 {
				return nil, apperr.TooLarge("metadata exceeds 1 MiB")
			}
			if len(strings.TrimSpace(string(b))) > 0 {
				var im api.ImportBookMetadata
				if err := json.Unmarshal(b, &im); err != nil {
					return nil, apperr.BadRequest("invalid metadata JSON")
				}
				m, err := validateAndConvertImportMetadata(&im)
				if err != nil {
					return nil, err
				}
				seedMeta = m
			}
		case "cover":
			b, err := io.ReadAll(io.LimitReader(part, maxImportCoverBytes+1))
			part.Close()
			if err != nil {
				return nil, apperr.BadRequest("invalid cover field")
			}
			if len(b) > maxImportCoverBytes {
				return nil, apperr.TooLarge("cover exceeds 10 MiB")
			}
			if len(b) > 0 {
				ext := library.SniffImage(b)
				if ext == "" {
					return nil, apperr.BadRequest("unsupported cover image format")
				}
				cover, coverExt = b, ext
			}
		case "file":
			if tmpPath != "" {
				part.Close()
				return nil, apperr.BadRequest("send one file per request")
			}
			rawName := part.FileName()
			if strings.TrimSpace(rawName) == "" {
				part.Close()
				return nil, apperr.BadRequest("the file part needs a filename")
			}
			if hasUnsafeImportPath(rawName) {
				s.Log.Warn("upload filename contained path traversal or separators; sanitized", "user", u.ID, "filename", rawName)
			}
			name := sanitizeFilename(rawName)
			if _, ok := library.FormatOf(name); !ok {
				part.Close()
				return nil, apperr.Unsupported("unsupported file type: " + path.Ext(name))
			}
			tmp, err := s.Lib.Spool(part)
			part.Close()
			if err != nil {
				return nil, err
			}
			tmpPath, filename = tmp, name
		default:
			part.Close()
		}
	}
	if tmpPath == "" {
		return nil, apperr.BadRequest("missing file part")
	}
	book, created, err := s.Lib.IngestSpooledFile(rc(ctx), tmpPath, filename, library.IngestOptions{
		AddedBy:      u.ID,
		Shelf:        shelf,
		WorkID:       workID,
		SeedMetadata: seedMeta,
		SeedCover:    cover,
		SeedCoverExt: coverExt,
	})
	tmpPath = "" // ownership transferred to IngestSpooledFile
	if err != nil {
		return nil, err
	}
	if created {
		return api.UploadBook201JSONResponse(modelBookToAPI(book)), nil
	}
	return api.UploadBook200JSONResponse(modelBookToAPI(book)), nil
}

type importResult struct {
	hash    string
	created bool
	claimed *atomic.Bool
}

func (s *Server) ImportBook(ctx context.Context, r api.ImportBookRequestObject) (api.ImportBookResponseObject, error) {
	u := currentUser(ctx)
	req := r.Body
	shelf := deref(req.Shelf)
	status := deref(req.ReadingStatus)
	if status != "" {
		switch status {
		case "unread", "reading", "finished", "abandoned":
		default:
			return nil, apperr.BadRequest("readingStatus must be unread, reading, finished or abandoned")
		}
	}
	var workID string
	if req.WorkId != nil && *req.WorkId != "" {
		workID = strings.TrimSpace(*req.WorkId)
		if !library.IsWorkID(workID) {
			return nil, apperr.BadRequest("invalid workId")
		}
		if !u.IsAdmin {
			return nil, apperr.Forbidden("admin only")
		}
		hasWork, err := s.Lib.HasWork(rc(ctx), workID)
		if err != nil {
			return nil, err
		}
		if !hasWork {
			return nil, apperr.NotFound("no such work")
		}
	}
	materialize := req.Materialize == nil || *req.Materialize
	expectedHash := strings.TrimSpace(deref(req.ExpectedHash))
	if expectedHash != "" && !library.IsHash(expectedHash) {
		return nil, apperr.BadRequest("invalid expectedHash")
	}
	seedMeta, err := validateAndConvertImportMetadata(req.Metadata)
	if err != nil {
		return nil, err
	}
	var hdrs map[string]string
	if req.Headers != nil {
		hdrs = *req.Headers
	}

	if expectedHash != "" && workID != "" {
		has, err := s.Lib.HasBook(rc(ctx), expectedHash)
		if err != nil {
			return nil, err
		}
		if has {
			existingWorkID, err := s.Lib.WorkIDForHash(rc(ctx), expectedHash)
			if err != nil {
				return nil, err
			}
			if existingWorkID != workID {
				return nil, apperr.Conflict("file already belongs to another work")
			}
		}
	}

	sfKey := strings.Join([]string{
		req.Url,
		expectedHash,
		workID,
		deref(req.CoverUrl),
		deref(req.Filename),
		string(deref(req.Format)),
		importAuthScope(hdrs),
		importSeedMetaDigest(seedMeta),
	}, "\x00")
	baseCtx := rc(ctx)
	if err := baseCtx.Err(); err != nil {
		return nil, err
	}
	var (
		v       any
		impErr  error
		shared  bool
		leaderF bool
	)
	// A retry can land on a singleflight call whose leader was already aborted (its waiter
	// context canceled when the last waiter disconnected). Forget that dead call and run once
	// more so the retry is never poisoned by an aborted leader. A live leader is never
	// forgotten (F-41): a retry joins the in-flight import instead of starting a second copy.
	for attempt := 0; ; attempt++ {
		waitCtx, releaseWaiter := s.acquireImportWaiter(baseCtx, sfKey)
		if err := baseCtx.Err(); err != nil {
			releaseWaiter()
			return nil, err
		}
		var isLeader atomic.Bool
		ch := s.importGroup.DoChan(sfKey, func() (any, error) {
			isLeader.Store(true)
			// If the shared waiter context was canceled while this leader was running (all
			// waiters left), detach the key so a fresh retry does not join the aborting call.
			defer func() {
				if waitCtx.Err() != nil {
					s.importGroup.Forget(sfKey)
				}
			}()
			sfCtx, cancel := context.WithTimeout(waitCtx, 30*time.Minute)
			defer cancel()
			release, aerr := s.acquireLongTask(sfCtx, u.ID, longTaskWeightImport)
			if aerr != nil {
				return nil, aerr
			}
			defer release()

			resp, err := s.importFetcher().FetchBookStream(sfCtx, importFetchRequest{
				URL:      req.Url,
				Headers:  hdrs,
				MaxBytes: s.Cfg.MaxUpload,
			})
			if err != nil {
				return nil, err
			}
			mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			mediaType = strings.ToLower(strings.TrimSpace(mediaType))
			if mediaType == "text/html" || mediaType == "application/xhtml+xml" {
				resp.Body.Close()
				return nil, apperr.Unsupported("upstream returned HTML instead of a book file")
			}
			filename, err := resolveImportFilename(
				resp.Header.Get("Content-Disposition"),
				deref(req.Filename),
				resp.FinalURL,
				string(deref(req.Format)),
				mediaType,
			)
			if err != nil {
				resp.Body.Close()
				if ae, ok := apperr.As(err); ok && ae.Status == http.StatusBadRequest {
					s.Log.Warn("rejected unsafe upstream import filename", "user", u.ID, "url", sanitizeLogURL(req.Url), "err", ae.Detail)
				}
				return nil, err
			}
			tmp, err := s.Lib.Spool(&upstreamStreamReader{r: resp.Body})
			resp.Body.Close()
			if err != nil {
				return nil, mapImportSpoolError(err, s.Cfg.MaxUpload)
			}
			cleanTmp := true
			defer func() {
				if cleanTmp {
					os.Remove(tmp)
				}
			}()

			var seedCover []byte
			var seedCoverExt string
			if req.CoverUrl != nil && *req.CoverUrl != "" {
				needCover := true
				if h, _, herr := library.PartialMD5File(tmp); herr == nil {
					if _, hasCover, merr := s.Lib.Metadata(sfCtx, h); merr == nil && hasCover {
						needCover = false
					}
				}
				if needCover {
					seedCover, seedCoverExt = s.fetchImportCover(sfCtx, expectedHash, req.Url, *req.CoverUrl, hdrs)
				}
			}
			cleanTmp = false
			book, created, err := s.Lib.IngestSpooledFile(sfCtx, tmp, filename, library.IngestOptions{
				AddedBy:      u.ID,
				ExpectHash:   expectedHash,
				WorkID:       workID,
				SeedMetadata: seedMeta,
				SeedCover:    seedCover,
				SeedCoverExt: seedCoverExt,
			})
			if err != nil {
				return nil, err
			}
			return importResult{hash: book.Hash, created: created, claimed: &atomic.Bool{}}, nil
		})
		select {
		case res := <-ch:
			v, impErr, shared = res.Val, res.Err, res.Shared
		case <-baseCtx.Done():
			releaseWaiter()
			return nil, baseCtx.Err()
		}
		leaderF = isLeader.Load()
		releaseWaiter()
		if waitCtx.Err() != nil {
			// The shared context died (all waiters gone): detach the key so a retry never
			// joins the aborting singleflight call.
			s.importGroup.Forget(sfKey)
		}
		if impErr == nil || attempt > 0 || baseCtx.Err() != nil || !errors.Is(impErr, context.Canceled) {
			break
		}
		// Wait for the aborted call's key to clear, then retry fresh.
		s.importGroup.Forget(sfKey)
	}
	if impErr != nil {
		return nil, impErr
	}
	res := v.(importResult)
	if shared && !leaderF && seedMeta != nil {
		if err := s.Lib.FillMetadata(rc(ctx), res.hash, seedMeta); err != nil {
			return nil, err
		}
	}
	book, err := s.Lib.EnsureUserBook(rc(ctx), u.ID, res.hash, shelf, status, materialize)
	if err != nil {
		return nil, err
	}
	if res.created && res.claimed.CompareAndSwap(false, true) {
		return api.ImportBook201JSONResponse(modelBookToAPI(book)), nil
	}
	return api.ImportBook200JSONResponse(modelBookToAPI(book)), nil
}

type importCallWaiter struct {
	waiters int
	ctx     context.Context
	cancel  context.CancelFunc
}

// acquireImportWaiter registers one waiter for a singleflight import key. The shared leader
// context is canceled once the last waiter disconnects, stopping orphaned upstream fetches.
// The waiter entry is removed only when the last waiter leaves; a retry that races the
// aborted leader joins the dying singleflight call and retries with Forget (see ImportBook).
func (s *Server) acquireImportWaiter(baseCtx context.Context, key string) (context.Context, func()) {
	s.importMu.Lock()
	if s.importWaiters == nil {
		s.importWaiters = map[string]*importCallWaiter{}
	}
	w := s.importWaiters[key]
	if w == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), 30*time.Minute)
		w = &importCallWaiter{ctx: ctx, cancel: cancel}
		s.importWaiters[key] = w
	}
	w.waiters++
	s.importMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			s.importMu.Lock()
			w.waiters--
			if w.waiters <= 0 {
				// Cancel the shared context, but do not let a fresh caller join the
				// aborted call: drop the waiter entry once nobody is waiting.
				w.cancel()
				if s.importWaiters[key] == w {
					delete(s.importWaiters, key)
				}
			}
			s.importMu.Unlock()
		})
	}
	return w.ctx, release
}

func importAuthScope(hdrs map[string]string) string {
	if len(hdrs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(hdrs))
	for k := range hdrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	canon := make(map[string]string, len(hdrs))
	for _, k := range keys {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		v := strings.TrimSpace(hdrs[k])
		if ck != "" && v != "" {
			canon[ck] = v
		}
	}
	if len(canon) == 0 {
		return ""
	}
	canonKeys := make([]string, 0, len(canon))
	for k := range canon {
		canonKeys = append(canonKeys, k)
	}
	sort.Strings(canonKeys)
	h := sha256.New()
	for _, k := range canonKeys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(canon[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

type upstreamStreamReader struct {
	r io.Reader
}

type upstreamReadErr struct {
	err error
}

func (e upstreamReadErr) Error() string { return e.err.Error() }
func (e upstreamReadErr) Unwrap() error { return e.err }

func (u *upstreamStreamReader) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, upstreamReadErr{err: err}
	}
	return n, err
}

func mapImportSpoolError(err error, maxUpload int64) error {
	if errors.Is(err, errImportTimeout) {
		return apperr.New(http.StatusGatewayTimeout, "upstream-timeout", "upstream read timed out")
	}
	if errors.Is(err, errImportTooLarge) {
		return apperr.TooLarge(fmt.Sprintf("file exceeds %d bytes", maxUpload))
	}
	var ue upstreamReadErr
	if errors.As(err, &ue) {
		return apperr.Upstream("failed reading upstream book stream", nil)
	}
	return err
}

func (s *Server) fetchImportCover(ctx context.Context, hash, bookURL, coverURL string, bookHeaders map[string]string) ([]byte, string) {
	bookU, bErr := url.Parse(bookURL)
	covU, cErr := url.Parse(strings.TrimSpace(coverURL))
	if cErr != nil || covU.Host == "" {
		return nil, ""
	}
	var covHeaders map[string]string
	if bErr == nil && sameImportOrigin(bookU, covU) {
		covHeaders = bookHeaders
	}
	resp, err := s.importFetcher().FetchBookStream(ctx, importFetchRequest{
		URL:      coverURL,
		Headers:  covHeaders,
		MaxBytes: maxImportCoverBytes,
		Accept:   "image/*",
	})
	if err != nil {
		s.Log.Warn("import cover fetch failed", "hash", hash, "coverUrl", sanitizeLogURL(coverURL), "err", err)
		return nil, ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImportCoverBytes+1))
	resp.Body.Close()
	if err != nil || len(data) == 0 || len(data) > maxImportCoverBytes {
		return nil, ""
	}
	ext := library.SniffImage(data)
	if ext == "" {
		return nil, ""
	}
	return data, ext
}

func sameImportOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return ""
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		port(a) == port(b)
}

func sanitizeLogURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid-url]"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.ForceQuery = false
	return u.String()
}

func validateAndConvertImportMetadata(im *api.ImportBookMetadata) (*library.Metadata, error) {
	if im == nil {
		return nil, nil
	}
	if im.WorkType != nil && *im.WorkType != "" && !im.WorkType.Valid() {
		return nil, apperr.BadRequest("invalid workType")
	}
	var wn *model.WebnovelInfo
	if im.Webnovel != nil {
		cp := *im.Webnovel
		if cp.Status != nil {
			if *cp.Status == "" {
				cp.Status = nil
			} else if !cp.Status.Valid() {
				return nil, apperr.BadRequest("invalid webnovel.status")
			}
		}
		if cp.WordCount != nil && *cp.WordCount < 0 {
			return nil, apperr.BadRequest("webnovel.wordCount must be >= 0")
		}
		if cp.ChapterCount != nil && *cp.ChapterCount < 0 {
			return nil, apperr.BadRequest("webnovel.chapterCount must be >= 0")
		}
		wn = apiWebnovelToModel(&cp)
	}
	m := &library.Metadata{
		Title:       deref(im.Title),
		Series:      deref(im.Series),
		SeriesIndex: im.SeriesIndex,
		Description: deref(im.Description),
		Publisher:   deref(im.Publisher),
		Published:   deref(im.Published),
		Language:    deref(im.Language),
		ISBN:        deref(im.Isbn),
		Webnovel:    wn,
	}
	if im.Authors != nil {
		m.Authors = *im.Authors
	}
	if im.Tags != nil {
		m.Tags = *im.Tags
	}
	if im.WorkType != nil && *im.WorkType != "" {
		m.WorkType = model.WorkType(*im.WorkType)
	}
	return m, nil
}

func importSeedMetaDigest(m *library.Metadata) string {
	if m == nil {
		return ""
	}
	type canonMeta struct {
		Title       string            `json:"t,omitempty"`
		Authors     []string          `json:"a,omitempty"`
		Series      string            `json:"s,omitempty"`
		SeriesIndex *float64          `json:"si,omitempty"`
		Description string            `json:"d,omitempty"`
		Publisher   string            `json:"p,omitempty"`
		Published   string            `json:"pd,omitempty"`
		Language    string            `json:"l,omitempty"`
		ISBN        string            `json:"i,omitempty"`
		Tags        []string          `json:"tg,omitempty"`
		WorkType    model.WorkType    `json:"wt,omitempty"`
		Webnovel    *api.WebnovelInfo `json:"wn,omitempty"`
	}
	cleanSlice := func(in []string) []string {
		var out []string
		for _, s := range in {
			if v := strings.TrimSpace(s); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	cm := canonMeta{
		Title:       strings.TrimSpace(m.Title),
		Authors:     cleanSlice(m.Authors),
		Series:      strings.TrimSpace(m.Series),
		SeriesIndex: m.SeriesIndex,
		Description: strings.TrimSpace(m.Description),
		Publisher:   strings.TrimSpace(m.Publisher),
		Published:   strings.TrimSpace(m.Published),
		Language:    strings.TrimSpace(m.Language),
		ISBN:        strings.TrimSpace(m.ISBN),
		Tags:        cleanSlice(m.Tags),
		WorkType:    m.WorkType,
		Webnovel:    modelWebnovelToAPI(m.Webnovel),
	}
	if cm.WorkType == model.WorkTypeUnknown {
		cm.WorkType = ""
	}
	b, err := json.Marshal(cm)
	if err != nil || string(b) == "{}" {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hasUnsafeImportPath(raw string) bool {
	return strings.Contains(raw, "/") ||
		strings.Contains(raw, `\`) ||
		strings.Contains(raw, "..") ||
		strings.ContainsRune(raw, '\x00')
}

func decodeRFC5987Value(v string) (string, bool) {
	v = strings.TrimSpace(v)
	v = strings.Trim(v, `"`)
	parts := strings.SplitN(v, "'", 3)
	if len(parts) != 3 {
		return "", false
	}
	charset := strings.ToLower(strings.TrimSpace(parts[0]))
	if charset != "utf-8" && charset != "utf8" && charset != "us-ascii" && charset != "iso-8859-1" {
		return "", false
	}
	unescaped, err := url.PathUnescape(parts[2])
	if err != nil {
		return "", false
	}
	if charset == "iso-8859-1" {
		var b strings.Builder
		b.Grow(len(unescaped))
		for i := range len(unescaped) {
			b.WriteRune(rune(unescaped[i]))
		}
		return b.String(), true
	}
	if !utf8.ValidString(unescaped) {
		return "", false
	}
	return unescaped, true
}

func parseContentDispositionFilename(cd string) string {
	cd = strings.TrimSpace(cd)
	if cd == "" {
		return ""
	}
	// Scan semicolon-separated parameters manually first so RFC 5987 filename* takes precedence
	// (including ISO-8859-1) and malformed sibling parameters do not silently drop it.
	var extName, plainName string
	for _, seg := range strings.Split(cd, ";")[1:] {
		k, v, ok := strings.Cut(seg, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "filename*":
			if dec, ok := decodeRFC5987Value(v); ok && dec != "" {
				extName = dec
			}
		case "filename":
			if unq := strings.Trim(v, `"`); unq != "" {
				// Go's mime.FormatMediaType emits percent-encoded plain filenames for non-ASCII
				// values (filename=%5B…%E6…), so decode before using it as a name.
				if dec, derr := url.PathUnescape(unq); derr == nil && utf8.ValidString(dec) {
					unq = dec
				}
				plainName = unq
			}
		}
	}
	if extName != "" {
		return extName
	}
	if _, params, err := mime.ParseMediaType(cd); err == nil {
		if fn := strings.TrimSpace(params["filename"]); fn != "" {
			if dec, derr := url.PathUnescape(fn); derr == nil && utf8.ValidString(dec) {
				fn = dec
			}
			return fn
		}
	}
	return plainName
}

// resolveImportFilename picks the filename to store an imported book under. reqFilename is only
// used when the response carries no usable Content-Disposition; URLs are never valid filenames.
func resolveImportFilename(contentDisposition, reqFilename, finalURL, reqFormat, mediaType string) (string, error) {
	raw := ""
	if fn := strings.TrimSpace(parseContentDispositionFilename(contentDisposition)); fn != "" {
		if hasUnsafeImportPath(fn) {
			return "", apperr.BadRequest("invalid upstream Content-Disposition filename: path traversal or separators are not allowed")
		}
		raw = fn
	}
	if raw == "" {
		if reqFn := strings.TrimSpace(reqFilename); reqFn != "" {
			if hasUnsafeImportPath(reqFn) {
				return "", apperr.BadRequest("invalid import filename: path traversal or separators are not allowed")
			}
			raw = reqFn
		}
	}
	if raw == "" && finalURL != "" {
		if u, err := url.Parse(finalURL); err == nil {
			seg := path.Base(u.Path)
			if dec, derr := url.PathUnescape(seg); derr == nil {
				seg = dec
			}
			if seg != "" && seg != "." && seg != "/" {
				if hasUnsafeImportPath(seg) {
					return "", apperr.BadRequest("invalid import URL filename: path traversal or separators are not allowed")
				}
				raw = seg
			}
		}
	}
	name := sanitizeFilename(raw)
	if _, ok := library.FormatOf(name); ok {
		return name, nil
	}
	if reqFormat != "" {
		f := library.Format(strings.ToUpper(strings.TrimSpace(reqFormat)))
		if _, ok := library.FormatOf("book." + f.Ext()); ok {
			return name + "." + f.Ext(), nil
		}
	}
	if ext := extFromContentType(mediaType); ext != "" {
		return name + "." + ext, nil
	}
	return "", apperr.Unsupported("cannot determine supported book format")
}

const maxSanitizedFilenameBytes = 240

func sanitizeFilename(raw string) string {
	raw = strings.ReplaceAll(raw, `\`, "/")
	base := path.Base(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	clean = strings.Trim(clean, ".")
	if clean == "" || strings.Contains(clean, "..") {
		return "book"
	}
	if len(clean) > maxSanitizedFilenameBytes {
		ext := path.Ext(clean)
		if len(ext) > 16 {
			ext = ""
		}
		stem := strings.TrimSuffix(clean, ext)
		budget := maxSanitizedFilenameBytes - len(ext)
		var tb strings.Builder
		for _, r := range stem {
			if tb.Len()+utf8.RuneLen(r) > budget {
				break
			}
			tb.WriteRune(r)
		}
		truncStem := strings.Trim(strings.TrimSpace(tb.String()), ".")
		if truncStem == "" {
			truncStem = "book"
		}
		clean = truncStem + ext
	}
	return clean
}

func extFromContentType(mt string) string {
	switch mt {
	case "application/epub+zip":
		return "epub"
	case "application/pdf":
		return "pdf"
	case "text/plain":
		return "txt"
	case "text/markdown":
		return "md"
	case "application/x-mobipocket-ebook":
		return "mobi"
	case "application/vnd.amazon.ebook":
		return "azw"
	case "application/vnd.amazon.mobi8-ebook":
		return "azw3"
	case "application/vnd.comicbook+zip":
		return "cbz"
	case "application/vnd.comicbook-rar":
		return "cbr"
	case "application/x-fictionbook+xml":
		return "fb2"
	case "application/x-zip-compressed-fb2":
		return "fbz"
	default:
		return ""
	}
}

func (s *Server) GetBook(ctx context.Context, r api.GetBookRequestObject) (api.GetBookResponseObject, error) {
	b, err := s.Lib.Get(rc(ctx), currentUser(ctx).ID, r.Hash)
	if err != nil {
		return nil, err
	}
	return api.GetBook200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) UpdateBookMetadata(ctx context.Context, r api.UpdateBookMetadataRequestObject) (api.UpdateBookMetadataResponseObject, error) {
	b, err := s.Lib.UpdateMetadata(rc(ctx), currentUser(ctx).ID, r.Hash, apiBookMetadataPatchToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.UpdateBookMetadata200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) DeleteBook(ctx context.Context, r api.DeleteBookRequestObject) (api.DeleteBookResponseObject, error) {
	if err := s.Lib.Delete(rc(ctx), r.Hash); err != nil {
		return nil, err
	}
	return api.DeleteBook204Response{}, nil
}

func (s *Server) bookDownloadResponse(ctx context.Context, hash string) (fileResponse, error) {
	release, err := s.acquireDownloadSlot(currentUser(ctx).ID)
	if err != nil {
		return fileResponse{}, err
	}
	f, err := s.Lib.BookFile(rc(ctx), hash)
	if err != nil {
		release()
		return fileResponse{}, err
	}
	return fileResponse{
		req:        ginCtx(ctx).Request,
		file:       f,
		etag:       hash,
		attachment: true,
		cache:      "private, max-age=31536000, immutable",
		release:    release,
		blobs:      s.Lib.BlobStore(),
		sizeKnown:  true,
	}, nil
}

func (s *Server) DownloadBook(ctx context.Context, r api.DownloadBookRequestObject) (api.DownloadBookResponseObject, error) {
	return s.bookDownloadResponse(ctx, r.Hash)
}

func (s *Server) HeadDownloadBook(ctx context.Context, r api.HeadDownloadBookRequestObject) (api.HeadDownloadBookResponseObject, error) {
	return s.bookDownloadResponse(ctx, r.Hash)
}

func coverCacheControl(v *string, coverHash string) string {
	if v != nil && *v != "" && coverHash != "" && *v == coverHash {
		return "private, max-age=31536000, immutable"
	}
	return "private, max-age=300"
}

func (s *Server) coverResponse(ctx context.Context, hash string, v *string, w *int) (fileResponse, error) {
	cov, err := s.Lib.CoverRepresentation(rc(ctx), hash, w)
	if err != nil {
		return fileResponse{}, err
	}
	return fileResponse{
		req:   ginCtx(ctx).Request,
		file:  cov.File,
		data:  cov.Data,
		etag:  cov.ETag,
		cache: coverCacheControl(v, cov.CoverHash),
		blobs: s.Lib.BlobStore(),
		statSize: func(sctx context.Context) (int64, error) {
			return s.Lib.CoverSize(sctx, cov.File.BlobKey)
		},
	}, nil
}

func (s *Server) GetBookCover(ctx context.Context, r api.GetBookCoverRequestObject) (api.GetBookCoverResponseObject, error) {
	return s.coverResponse(ctx, r.Hash, r.Params.V, r.Params.W)
}

func (s *Server) HeadBookCover(ctx context.Context, r api.HeadBookCoverRequestObject) (api.HeadBookCoverResponseObject, error) {
	return s.coverResponse(ctx, r.Hash, r.Params.V, r.Params.W)
}

// optionalNullable decodes a json.RawMessage member: absent → (nil, false); null → (nil, true).
func optionalNullable(raw json.RawMessage) (*string, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true, nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, apperr.BadRequest("expected a string or null")
	}
	return &v, true, nil
}

func (s *Server) UpdateBookState(ctx context.Context, r api.UpdateBookStateRequestObject) (api.UpdateBookStateResponseObject, error) {
	shelf, shelfSet, err := optionalNullable(r.Body.Shelf)
	if err != nil {
		return nil, err
	}
	status, statusSet, err := optionalNullable(r.Body.ReadingStatus)
	if err != nil {
		return nil, err
	}
	if status != nil && *status != "" {
		switch *status {
		case "unread", "reading", "finished", "abandoned":
		default:
			return nil, apperr.BadRequest("readingStatus must be unread, reading, finished or abandoned")
		}
	}
	b, err := s.Lib.SetState(rc(ctx), currentUser(ctx).ID, r.Hash, shelf, shelfSet, status, statusSet)
	if err != nil {
		return nil, err
	}
	return api.UpdateBookState200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) SetMetadataLocks(ctx context.Context, r api.SetMetadataLocksRequestObject) (api.SetMetadataLocksResponseObject, error) {
	b, err := s.Lib.SetLocks(rc(ctx), currentUser(ctx).ID, r.Hash, apiMetadataFieldsToModel(r.Body.Fields))
	if err != nil {
		return nil, err
	}
	return api.SetMetadataLocks200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) ListShelves(ctx context.Context, r api.ListShelvesRequestObject) (api.ListShelvesResponseObject, error) {
	items, hiddenPaths, err := s.Lib.ShelvesWithHidden(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	if r.Params.IncludeHidden != nil && !*r.Params.IncludeHidden {
		filtered := make([]model.ShelfNode, 0, len(items))
		for _, sh := range items {
			if !sh.Hidden {
				filtered = append(filtered, sh)
			}
		}
		items = filtered
	}
	if hiddenPaths == nil {
		hiddenPaths = []string{}
	}
	hp := slices.Clone(hiddenPaths)
	return api.ListShelves200JSONResponse{
		Items:       modelShelvesToAPI(items),
		HiddenPaths: &hp,
	}, nil
}

func (s *Server) SetShelfVisibility(ctx context.Context, r api.SetShelfVisibilityRequestObject) (api.SetShelfVisibilityResponseObject, error) {
	norm, hiddenPaths, err := s.Lib.SetShelfVisibility(rc(ctx), currentUser(ctx).ID, r.Body.Path, r.Body.Hidden)
	if err != nil {
		return nil, err
	}
	if hiddenPaths == nil {
		hiddenPaths = []string{}
	}
	return api.SetShelfVisibility200JSONResponse{
		Path:        norm,
		Hidden:      r.Body.Hidden,
		HiddenPaths: slices.Clone(hiddenPaths),
	}, nil
}

func (s *Server) RenameShelf(ctx context.Context, r api.RenameShelfRequestObject) (api.RenameShelfResponseObject, error) {
	n, err := s.Lib.RenameShelf(rc(ctx), currentUser(ctx).ID, r.Body.From, r.Body.To)
	if err != nil {
		return nil, err
	}
	return api.RenameShelf200JSONResponse{Moved: n}, nil
}

func (s *Server) ListTags(ctx context.Context, _ api.ListTagsRequestObject) (api.ListTagsResponseObject, error) {
	items, err := s.Lib.Tags(rc(ctx))
	if err != nil {
		return nil, err
	}
	return api.ListTags200JSONResponse{Items: modelTagsToAPI(items)}, nil
}

func (s *Server) GetStatsSummary(ctx context.Context, r api.GetStatsSummaryRequestObject) (api.GetStatsSummaryResponseObject, error) {
	rng, err := stats.NewRange(datePtrToTimePtr(r.Params.From), datePtrToTimePtr(r.Params.To), r.Params.Tz)
	if err != nil {
		return nil, err
	}
	out, err := s.Stats.Summary(rc(ctx), currentUser(ctx).ID, rng)
	if err != nil {
		return nil, err
	}
	return api.GetStatsSummary200JSONResponse(modelStatsSummaryToAPI(out)), nil
}

func (s *Server) GetStatsDaily(ctx context.Context, r api.GetStatsDailyRequestObject) (api.GetStatsDailyResponseObject, error) {
	rng, err := stats.NewRange(datePtrToTimePtr(r.Params.From), datePtrToTimePtr(r.Params.To), r.Params.Tz)
	if err != nil {
		return nil, err
	}
	out, err := s.Stats.Daily(rc(ctx), currentUser(ctx).ID, rng)
	if err != nil {
		return nil, err
	}
	return api.GetStatsDaily200JSONResponse(modelDailyStatsToAPI(out)), nil
}

func (s *Server) GetStatsBooks(ctx context.Context, r api.GetStatsBooksRequestObject) (api.GetStatsBooksResponseObject, error) {
	rng, err := stats.NewRange(datePtrToTimePtr(r.Params.From), datePtrToTimePtr(r.Params.To), r.Params.Tz)
	if err != nil {
		return nil, err
	}
	limit := 0
	if r.Params.Limit != nil {
		limit = *r.Params.Limit
	}
	out, err := s.Stats.Books(rc(ctx), currentUser(ctx).ID, rng, limit)
	if err != nil {
		return nil, err
	}
	return api.GetStatsBooks200JSONResponse(modelBookStatsToAPI(out)), nil
}

func deref[T ~string](s *T) string {
	if s == nil {
		return ""
	}
	return string(*s)
}
