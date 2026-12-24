// Package kosync implements the KOReader sync protocol. Positions are stored per (user, document); EPUB
// XPointers are also written into the Readest book config of the matching library book so that Readest and
// KOReader (with or without readest.koplugin) continue each other's reading. The mirroring follows Readest's
// own CrossPoint KOSync server (app/api/crosspoint/syncs/progress).
package kosync

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Error codes of the reference server (config/errors.lua).
const (
	CodeUnauthorized     = 2001
	CodeInvalidRequest   = 2003
	CodeInvalidDocument  = 2004
	CodeRegistrationOff  = 2005
	percentPages         = 100 // page count for books Readest has not paginated yet: whole percents
	maxProgressLength    = 4096
	maxDeviceLength      = 256
	readestDevice        = "Readest"
	readestDeviceID      = "readest"
	readestPositionScope = "/body"
	maxFutureSkewMs      = 60_000
)

// Fail builds a KOSync-style error.
func Fail(status, code int, msg string) *apperr.Error {
	return apperr.WithBody(status, model.KosyncError{Code: code, Message: msg})
}

// Service implements the protocol.
type Service struct {
	st *store.Store
}

// New builds the service.
func New(st *store.Store) *Service { return &Service{st: st} }

func validDocument(d string) bool {
	return d != "" && len(d) <= 128 && !strings.ContainsAny(d, ":/ \t\r\n")
}

func sameDevice(prev db.KosyncProgress, in model.KosyncProgressIn) bool {
	inDevID := deref(in.DeviceId)
	if inDevID != "" {
		return prev.DeviceID != "" && inDevID == prev.DeviceID
	}
	return prev.DeviceID == "" && in.Device == prev.Device
}

func clampClock(ts *int64, nowMs int64) *int64 {
	if ts == nil {
		return nil
	}
	if *ts > nowMs+maxFutureSkewMs {
		return new(nowMs)
	}
	return ts
}

// Put stores a position and mirrors an EPUB XPointer into Readest.
// Cross-device rewinds are rejected: a different device (or Readest updated further ahead) will not
// be overwritten by a stale lower percentage, whereas the same device may intentionally flip backward.
func (s *Service) Put(ctx context.Context, userID string, in model.KosyncProgressIn) (model.KosyncPutResult, error) {
	if !validDocument(in.Document) {
		return model.KosyncPutResult{}, Fail(http.StatusForbidden, CodeInvalidDocument, "Field 'document' not provided.")
	}
	if in.Progress == "" || in.Device == "" || len(in.Progress) > maxProgressLength ||
		len(in.Device) > maxDeviceLength || len(deref(in.DeviceId)) > maxDeviceLength ||
		math.IsNaN(in.Percentage) || math.IsInf(in.Percentage, 0) || in.Percentage < 0 || in.Percentage > 1 {
		return model.KosyncPutResult{}, Fail(http.StatusForbidden, CodeInvalidRequest, "Invalid request")
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	resultStamp := nowMs
	// F-36: identical repeat pushes (KOReader polls) short-circuit. Non-XPointer
	// repeats are answered from the read pool without taking the writer at all.
	if !strings.HasPrefix(in.Progress, readestPositionScope) {
		if prev, err := s.st.Q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: userID, Document: in.Document}); err == nil &&
			prev.Progress == in.Progress && prev.Percentage == in.Percentage &&
			prev.Device == in.Device && prev.DeviceID == deref(in.DeviceId) {
			return model.KosyncPutResult{Document: in.Document, Timestamp: prev.Timestamp / 1000}, nil
		}
	}
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		prev, prevErr := q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: userID, Document: in.Document})
		hasPrev := prevErr == nil
		if prevErr != nil && !store.IsNotFound(prevErr) {
			return prevErr
		}
		isSame := hasPrev && sameDevice(prev, in)
		if hasPrev && !isSame && in.Percentage < prev.Percentage {
			// Different device pushing a smaller percentage: do not rewind progress across devices.
			resultStamp = prev.Timestamp
			return nil
		}

		stamp := nowMs
		if hasPrev && prev.Timestamp >= stamp {
			stamp = prev.Timestamp + 1
		}

		isXPointer := strings.HasPrefix(in.Progress, readestPositionScope)
		var bookHash string
		var newLink bool
		if isXPointer {
			var err error
			bookHash, newLink, err = resolve(ctx, q, userID, in.Document, in.Metadata, true)
			if err != nil {
				return err
			}
		}

		var cfg db.BookConfig
		var hasCfg bool
		var cfgAt *int64
		var bookAt *int64
		if bookHash != "" {
			c, err := q.GetConfig(ctx, db.GetConfigParams{UserID: userID, BookHash: bookHash})
			if err == nil {
				cfg = c
				hasCfg = true
				cfgAt = clampClock(cfg.UpdatedAt, nowMs)
			} else if !store.IsNotFound(err) {
				return err
			}
			b, err := q.GetBook(ctx, db.GetBookParams{UserID: userID, BookHash: bookHash})
			if err != nil && !store.IsNotFound(err) {
				return err
			}
			var bProg *string
			if err == nil && b.DeletedAt == nil {
				bookAt = clampClock(b.UpdatedAt, nowMs)
				bProg = b.Progress
			}
			var cProg *string
			var cDel *int64
			if hasCfg {
				cProg = cfg.Progress
				cDel = clampClock(cfg.DeletedAt, nowMs)
			}
			rPair, _, rAt, hasReadest := library.EffectiveFileReading(bProg, bookAt, cProg, cfgAt, cDel)
			if hasReadest {
				readestPct := rPair[0] / rPair[1]
				if in.Percentage < readestPct {
					// If Readest holds a higher percentage and this isn't a same-device intentional backward flip
					// from the exact position we previously mirrored, do not rewind cross-device progress.
					readestMovedAhead := !hasPrev || newLink || !isSame ||
						(rAt != nil && *rAt > prev.Timestamp) ||
						(cfg.Xpointer == nil || *cfg.Xpointer != prev.Progress) ||
						rPair[0] > math.Max(1, math.Round(prev.Percentage*rPair[1]))
					if readestMovedAhead {
						if hasPrev && (rAt == nil || prev.Timestamp >= *rAt) {
							resultStamp = prev.Timestamp
						} else if rAt != nil {
							resultStamp = *rAt
						}
						return nil
					}
				}
			}
			if cfgAt != nil && *cfgAt >= stamp {
				stamp = *cfgAt + 1
			}
			if bookAt != nil && *bookAt >= stamp {
				stamp = *bookAt + 1
			}
		}

		// F-36: XPointer repeat already mirrored into book_configs: no writes, no
		// clock bump, no cache invalidation.
		if hasPrev && isSame && prev.Progress == in.Progress && prev.Percentage == in.Percentage &&
			bookHash != "" && hasCfg && cfg.DeletedAt == nil && cfg.Xpointer != nil && *cfg.Xpointer == in.Progress {
			resultStamp = prev.Timestamp
			return nil
		}
		resultStamp = stamp
		if err := q.UpsertKosyncProgress(ctx, db.UpsertKosyncProgressParams{
			UserID: userID, Document: in.Document, Progress: in.Progress, Percentage: in.Percentage,
			Device: in.Device, DeviceID: deref(in.DeviceId), Timestamp: stamp,
		}); err != nil {
			return err
		}
		if bookHash == "" {
			return nil
		}
		return mirror(ctx, q, userID, bookHash, cfg, hasCfg, in.Progress, in.Percentage, stamp)
	})
	if err != nil {
		return model.KosyncPutResult{}, err
	}
	return model.KosyncPutResult{Document: in.Document, Timestamp: resultStamp / 1000}, nil
}

// mirror writes the XPointer into book_configs and books using the resolved monotonic progress clock.
func mirror(ctx context.Context, q *db.Queries, userID, bookHash string, cfg db.BookConfig, exists bool, xp string, pct float64, stamp int64) error {
	stored := parsePages(cfg.Progress)
	total := float64(percentPages)
	if stored != nil {
		total = stored[1]
	}
	pages := []float64{math.Max(1, math.Round(pct*total)), total}
	pagesJSON, err := json.Marshal(pages)
	if err != nil {
		return err
	}
	if !exists {
		cfg = db.BookConfig{UserID: userID, BookHash: bookHash, CreatedAt: &stamp}
	} else if cfg.CreatedAt == nil {
		cfg.CreatedAt = &stamp
	}
	cfg.Xpointer, cfg.Progress, cfg.UpdatedAt, cfg.DeletedAt = &xp, new(string(pagesJSON)), &stamp, nil
	if err := q.UpsertConfig(ctx, db.UpsertConfigParams{
		UserID: cfg.UserID, BookHash: cfg.BookHash, MetaHash: cfg.MetaHash, Location: cfg.Location, Xpointer: cfg.Xpointer,
		Progress: cfg.Progress, RsvpPosition: cfg.RsvpPosition, SearchConfig: cfg.SearchConfig, ViewSettings: cfg.ViewSettings,
		TtsPacks: cfg.TtsPacks, CreatedAt: cfg.CreatedAt, UpdatedAt: cfg.UpdatedAt, DeletedAt: cfg.DeletedAt,
	}); err != nil {
		return err
	}
	if err := q.SetBookProgressIfOlder(ctx, db.SetBookProgressIfOlderParams{
		Progress: new(string(pagesJSON)), UpdatedAt: &stamp, SyncedAt: stamp, UserID: userID, BookHash: bookHash,
	}); err != nil {
		return err
	}
	if lb, err := q.GetLibraryBook(ctx, bookHash); err == nil {
		return library.SyncWorkStateTx(ctx, q, userID, lb.WorkID, stamp)
	} else if !store.IsNotFound(err) {
		return err
	}
	return nil
}

func parsePages(p *string) []float64 {
	if p == nil {
		return nil
	}
	var v []float64
	if json.Unmarshal([]byte(*p), &v) != nil || len(v) != 2 || v[1] <= 0 {
		return nil
	}
	return v
}

func bookExists(ctx context.Context, q *db.Queries, userID, bookHash string) (live bool, tombstoned bool, err error) {
	if _, err := q.GetLibraryBook(ctx, bookHash); err == nil {
		return true, false, nil
	} else if !store.IsNotFound(err) {
		return false, false, err
	}
	if b, err := q.GetBook(ctx, db.GetBookParams{UserID: userID, BookHash: bookHash}); err == nil {
		if b.DeletedAt == nil {
			return true, false, nil
		}
		return false, true, nil
	} else if !store.IsNotFound(err) {
		return false, false, err
	}
	return false, false, nil
}

// resolve finds the library book a document stands for: a saved link, the user's live book with that hash
// (binary checksum mode), the book whose file name hashes to it (file-name mode), or an EPUB with the same
// title and first author. New links are saved when save is set.
func resolve(ctx context.Context, q *db.Queries, userID, document string, metadata *map[string]any, save bool) (string, bool, error) {
	staleDeleted := false
	if h, err := q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: userID, Document: document}); err == nil {
		live, _, err := bookExists(ctx, q, userID, h)
		if err != nil {
			return "", false, err
		}
		if live {
			return h, false, nil
		}
		// Stale link: drop it before re-resolving so ON CONFLICT DO NOTHING cannot keep the dead target.
		if err := q.DeleteKosyncLink(ctx, db.DeleteKosyncLinkParams{UserID: userID, Document: document}); err != nil {
			return "", false, err
		}
		staleDeleted = true
	} else if !store.IsNotFound(err) {
		return "", false, err
	}
	link := ""
	direct := false
	if b, err := q.GetBook(ctx, db.GetBookParams{UserID: userID, BookHash: document}); err == nil {
		if b.DeletedAt == nil {
			link, direct = document, true
		}
	} else if !store.IsNotFound(err) {
		return "", false, err
	}
	if link == "" {
		if _, err := q.GetLibraryBook(ctx, document); err == nil {
			link, direct = document, true
		} else if !store.IsNotFound(err) {
			return "", false, err
		}
	}
	if link == "" {
		if hashes, err := q.UserBookHashesByFilenameMD5(ctx, db.UserBookHashesByFilenameMD5Params{UserID: userID, FilenameMd5: document}); err != nil {
			return "", false, err
		} else if len(hashes) > 0 {
			link = hashes[0]
		}
	}
	if link == "" {
		if hashes, err := q.LibraryHashesByFilenameMD5(ctx, document); err != nil {
			return "", false, err
		} else if len(hashes) > 0 {
			link = hashes[0]
		}
	}
	if link == "" && metadata != nil {
		title, _ := (*metadata)["title"].(string)
		authors, _ := (*metadata)["authors"].(string)
		if title = strings.TrimSpace(title); title != "" {
			rows, err := q.UserBooksByTitle(ctx, db.UserBooksByTitleParams{UserID: userID, Title: title})
			if err != nil {
				return "", false, err
			}
			first := firstAuthor(authors)
			if first != "" {
				for _, r := range rows {
					if firstAuthor(r.Author) == first {
						link = r.BookHash
						break
					}
				}
			} else if hasSingleTarget(len(rows), func(i int) string { return anyString(rows[i].WorkID) }) {
				link = rows[0].BookHash
			}
			if link == "" {
				libRows, err := q.LibraryBooksByTitle(ctx, title)
				if err != nil {
					return "", false, err
				}
				if first != "" {
					for _, r := range libRows {
						if firstLibraryAuthor(r.Authors) == first {
							link = r.Hash
							break
						}
					}
				} else if hasSingleTarget(len(libRows), func(i int) string { return libRows[i].WorkID }) {
					link = libRows[0].Hash
				}
			}
		}
	}
	if link == "" {
		return "", false, nil
	}
	newLink := staleDeleted || !direct
	if save && (newLink || staleDeleted) {
		if err := q.DeleteKosyncLink(ctx, db.DeleteKosyncLinkParams{UserID: userID, Document: document}); err != nil {
			return "", false, err
		}
		if err := q.SaveKosyncLink(ctx, db.SaveKosyncLinkParams{UserID: userID, Document: document, BookHash: link}); err != nil {
			return "", false, err
		}
	}
	return link, newLink, nil
}

func firstAuthor(s string) string {
	s = strings.NewReplacer(" and ", ",", " & ", ",", "、", ",").Replace(strings.ToLower(s))
	first, _, _ := strings.Cut(s, ",")
	return strings.TrimSpace(first)
}

func firstLibraryAuthor(authorsJSON string) string {
	var authors []string
	if json.Unmarshal([]byte(authorsJSON), &authors) == nil && len(authors) > 0 {
		return firstAuthor(authors[0])
	}
	return firstAuthor(authorsJSON)
}

// Get returns the newest position: KOSync's own or Readest's XPointer, whichever is newer.
// If the document resolves or links to a deleted book, orphaned kosync_progress is cleaned up and {} is returned.
func (s *Service) Get(ctx context.Context, userID, document string) (model.KosyncProgress, error) {
	if !validDocument(document) {
		return model.KosyncProgress{}, Fail(http.StatusForbidden, CodeInvalidDocument, "Field 'document' not provided.")
	}
	var best model.KosyncProgress
	var bestAt int64 = -1
	q := s.st.Q
	if linkHash, err := q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: userID, Document: document}); err == nil {
		live, _, err := bookExists(ctx, q, userID, linkHash)
		if err != nil {
			return best, err
		}
		if !live {
			_ = s.st.WQ.DeleteKosyncLink(ctx, db.DeleteKosyncLinkParams{UserID: userID, Document: document})
			_ = s.st.WQ.DeleteKosyncProgress(ctx, db.DeleteKosyncProgressParams{UserID: userID, Document: document})
			return best, nil
		}
	} else if !store.IsNotFound(err) {
		return best, err
	} else {
		live, tombstoned, err := bookExists(ctx, q, userID, document)
		if err != nil {
			return best, err
		}
		if !live {
			hasCfg := false
			if !tombstoned {
				if _, cfgErr := q.GetConfig(ctx, db.GetConfigParams{UserID: userID, BookHash: document}); cfgErr == nil {
					hasCfg = true
				} else if !store.IsNotFound(cfgErr) {
					return best, cfgErr
				}
			}
			if tombstoned || hasCfg {
				_ = s.st.WQ.DeleteKosyncProgress(ctx, db.DeleteKosyncProgressParams{UserID: userID, Document: document})
				return best, nil
			}
		}
	}

	if kp, err := q.GetKosyncProgress(ctx, db.GetKosyncProgressParams{UserID: userID, Document: document}); err == nil {
		best = model.KosyncProgress{Document: &document, Progress: &kp.Progress, Percentage: &kp.Percentage,
			Device: &kp.Device, Timestamp: new(kp.Timestamp / 1000)}
		if kp.DeviceID != "" {
			best.DeviceId = &kp.DeviceID
		}
		bestAt = kp.Timestamp
	} else if !store.IsNotFound(err) {
		return best, err
	}
	bookHash, _, err := resolve(ctx, q, userID, document, nil, false)
	if err != nil {
		return best, err
	}
	if bookHash != "" {
		cfg, err := q.GetConfig(ctx, db.GetConfigParams{UserID: userID, BookHash: bookHash})
		if err == nil && cfg.Xpointer != nil && *cfg.Xpointer != "" && cfg.DeletedAt == nil {
			cfgAt := clampClock(cfg.UpdatedAt, time.Now().UnixMilli())
			if cfgAt != nil && *cfgAt > bestAt {
				pct := 0.0
				if p := parsePages(cfg.Progress); p != nil {
					pct = p[0] / p[1]
				}
				best = model.KosyncProgress{Document: &document, Progress: cfg.Xpointer, Percentage: &pct,
					Device: new(readestDevice), DeviceId: new(readestDeviceID), Timestamp: new(*cfgAt / 1000)}
			}
		} else if err != nil && !store.IsNotFound(err) {
			return best, err
		}
	}
	return best, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func anyString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return ""
	}
}

// hasSingleTarget reports whether n title-matched EPUB rows unambiguously identify a single work
// (or a single standalone non-library book when n == 1).
func hasSingleTarget(n int, workIDAt func(int) string) bool {
	if n == 0 {
		return false
	}
	if n == 1 {
		return true
	}
	w0 := workIDAt(0)
	if w0 == "" {
		return false
	}
	for i := 1; i < n; i++ {
		if workIDAt(i) != w0 {
			return false
		}
	}
	return true
}
