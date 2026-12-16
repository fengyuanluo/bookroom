// Package stats aggregates KOReader page events (stat_pages) into reading time per day and per book. Nothing
// is precomputed: events are the source of truth (docs/adr/0008-reading-stats-raw-events.md).
package stats

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Service computes statistics.
type Service struct {
	st *store.Store

	mu    sync.Mutex
	cache map[string]summaryCacheEntry
}

type summaryCacheEntry struct {
	version int64
	expires time.Time
	out     model.StatsSummary
}

// New builds the service.
func New(st *store.Store) *Service { return &Service{st: st} }

// Range is an inclusive date range in a time zone.
type Range struct {
	From, To         time.Time // start of the first day and start of the day after the last, in Loc
	FromDate, ToDate time.Time // UTC calendar dates (midnight UTC) for the inclusive bounds
	Loc              *time.Location
}

// NewRange resolves optional dates (default: the last 30 days) and an optional IANA zone.
func NewRange(from, to *time.Time, tz *string) (Range, error) {
	loc := time.Local
	if tz != nil && *tz != "" {
		l, err := time.LoadLocation(*tz)
		if err != nil {
			return Range{}, apperr.BadRequest("unknown time zone " + *tz)
		}
		loc = l
	}
	now := time.Now().In(loc)
	ey, em, ed := now.Date()
	if to != nil {
		ey, em, ed = to.Date()
	}
	ny, nm, nd := nextCalendarDay(ey, em, ed)
	end := dayStart(ny, nm, nd, loc)

	sy, sm, sd := time.Date(ny, nm, nd-30, 12, 0, 0, 0, time.UTC).Date()
	if from != nil {
		sy, sm, sd = from.Date()
	}
	start := dayStart(sy, sm, sd, loc)
	fromDate := time.Date(sy, sm, sd, 0, 0, 0, 0, time.UTC)
	toDate := time.Date(ey, em, ed, 0, 0, 0, 0, time.UTC)
	if fromDate.After(toDate) || !start.Before(end) {
		return Range{}, apperr.BadRequest("from must not be after to")
	}
	if toDate.After(fromDate.AddDate(20, 0, 0)) {
		return Range{}, apperr.BadRequest("date range must not exceed 20 years")
	}
	return Range{From: start, To: end, FromDate: fromDate, ToDate: toDate, Loc: loc}, nil
}

func nextCalendarDay(y int, m time.Month, d int) (int, time.Month, int) {
	return time.Date(y, m, d+1, 12, 0, 0, 0, time.UTC).Date()
}

// dayStart returns the first valid instant of local calendar day (y, m, d) in loc.
// Zones with midnight spring-forward transitions (e.g. America/Havana) skip 00:00:00, so
// time.Date(..., 0, 0, 0, loc) slips into D-1; in that case the transition boundEnd is used.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if ty, tm, td := t.Date(); ty == y && tm == m && td == d {
		return t
	}
	if _, boundEnd := t.ZoneBounds(); !boundEnd.IsZero() {
		inLoc := boundEnd.In(loc)
		if ty, tm, td := inLoc.Date(); ty == y && tm == m && td == d {
			return inLoc
		}
	}
	noon := time.Date(y, m, d, 12, 0, 0, 0, loc)
	for cur := t; cur.Before(noon); cur = cur.Add(time.Minute) {
		if ty, tm, td := cur.Date(); ty == y && tm == m && td == d {
			return cur
		}
	}
	return time.Date(y, m, d, 1, 0, 0, 0, loc)
}

func utcDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// activeBucketsQuery mirrors StatActiveBuckets but is scanned row-by-row so streak computation never
// materializes the full 15-minute bucket history in memory.
const activeBucketsQuery = `
SELECT DISTINCT CAST((p.start_time / 900) * 900 AS INTEGER) AS bucket
FROM stat_pages p
LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash
WHERE p.user_id = ? AND p.start_time >= 0 AND p.duration >= 0
  AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at)
ORDER BY bucket ASC`

// Summary totals a range in SQL and computes streaks from deduplicated active 15-minute buckets.
// F-35: results are cached per (user, range, tz, local date, data_version) with
// singleflight-style coalescing via the cache mutex held only for map access;
// concurrent misses may both compute but only one result is stored.
func (s *Service) Summary(ctx context.Context, userID string, r Range) (model.StatsSummary, error) {
	version, verr := s.st.DataVersion(ctx)
	key := ""
	if verr == nil {
		key = fmt.Sprintf("%s|%d|%d|%s|%s", userID, r.From.Unix(), r.To.Unix(), r.Loc.String(),
			time.Now().In(r.Loc).Format("2006-01-02"))
		s.mu.Lock()
		if entry, ok := s.cache[key]; ok && entry.version == version && time.Now().Before(entry.expires) {
			s.mu.Unlock()
			return entry.out, nil
		}
		s.mu.Unlock()
	}
	out, err := s.summaryUncached(ctx, userID, r)
	if err != nil {
		return out, err
	}
	if key != "" {
		s.mu.Lock()
		if s.cache == nil {
			s.cache = make(map[string]summaryCacheEntry)
		}
		if len(s.cache) >= 128 {
			clear(s.cache)
		}
		s.cache[key] = summaryCacheEntry{version: version, expires: time.Now().Add(5 * time.Minute), out: out}
		s.mu.Unlock()
	}
	return out, nil
}

func (s *Service) summaryUncached(ctx context.Context, userID string, r Range) (model.StatsSummary, error) {
	from, to := r.From.Unix(), r.To.Unix()
	agg, err := s.st.Q.StatSummaryRange(ctx, db.StatSummaryRangeParams{UserID: userID, FromS: from, ToS: to})
	if err != nil {
		return model.StatsSummary{}, err
	}
	out := model.StatsSummary{
		From:         r.FromDate,
		To:           r.ToDate,
		TotalSeconds: agg.TotalSeconds,
		TotalPages:   agg.TotalPages,
		BooksRead:    int(agg.BooksRead),
	}
	rows, err := s.st.QueryRead(ctx, activeBucketsQuery, userID)
	if err != nil {
		return model.StatsSummary{}, err
	}
	defer rows.Close()

	var (
		lastDay      time.Time
		curDayEnd    int64
		run, longest int
	)
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return model.StatsSummary{}, err
		}
		if lastDay.IsZero() || ts >= curDayEnd {
			t := time.Unix(ts, 0).In(r.Loc)
			y, m, d := t.Date()
			day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
			if !lastDay.IsZero() && day.Sub(lastDay) == 24*time.Hour {
				run++
			} else {
				run = 1
			}
			lastDay = day
			longest = max(longest, run)
			ny, nm, nd := nextCalendarDay(y, m, d)
			curDayEnd = dayStart(ny, nm, nd, r.Loc).Unix()
			if ts >= from && ts < to {
				out.ReadingDays++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return model.StatsSummary{}, err
	}
	if !lastDay.IsZero() {
		today := utcDate(time.Now().In(r.Loc))
		if lastDay.Equal(today) || lastDay.Equal(today.AddDate(0, 0, -1)) {
			out.CurrentStreak = run
		}
	}
	out.LongestStreak = longest
	return out, nil
}

// streaks returns the run of consecutive days ending today (or yesterday, so an unfinished day does not
// break it) and the longest run ever. days must be strictly ascending UTC midnights.
func streaks(days []time.Time, now time.Time) (current, longest int) {
	if len(days) == 0 {
		return 0, 0
	}
	run := 0
	for i, d := range days {
		if i > 0 && d.Sub(days[i-1]) == 24*time.Hour {
			run++
		} else {
			run = 1
		}
		longest = max(longest, run)
	}
	cursor := utcDate(now)
	idx, found := slices.BinarySearchFunc(days, cursor, time.Time.Compare)
	if !found {
		cursor = cursor.AddDate(0, 0, -1)
		idx, found = slices.BinarySearchFunc(days, cursor, time.Time.Compare)
	}
	for found && idx >= 0 && days[idx].Equal(cursor) {
		current++
		idx--
		cursor = cursor.AddDate(0, 0, -1)
	}
	return current, longest
}

// Daily returns reading time per day with activity, aggregated in SQL. Ranges spanning a DST transition
// split around each transition day so both constant-offset spans and 23/25-hour days are exact.
func (s *Service) Daily(ctx context.Context, userID string, r Range) (model.DailyStats, error) {
	out := model.DailyStats{Timezone: r.Loc.String(), Items: []model.DailyStat{}}
	appendFixed := func(from, to time.Time, offsetSec int) error {
		rows, err := s.st.Q.StatDailyAgg(ctx, db.StatDailyAggParams{
			OffsetS: int64(offsetSec), UserID: userID, FromS: from.Unix(), ToS: to.Unix(),
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			out.Items = append(out.Items, model.DailyStat{
				Date:    time.Unix(row.DayNum*86400, 0).UTC(),
				Seconds: row.Seconds,
				Pages:   row.Pages,
			})
		}
		return nil
	}

	cur := r.From
	for cur.Before(r.To) {
		_, off := cur.Zone()
		_, boundEnd := cur.ZoneBounds()
		if boundEnd.IsZero() || !boundEnd.Before(r.To) {
			if err := appendFixed(cur, r.To, off); err != nil {
				return model.DailyStats{}, err
			}
			break
		}
		ty, tm, td := boundEnd.In(r.Loc).Date()
		dstDayStart := dayStart(ty, tm, td, r.Loc)
		if dstDayStart.Before(cur) {
			dstDayStart = cur
		}
		if cur.Before(dstDayStart) {
			if err := appendFixed(cur, dstDayStart, off); err != nil {
				return model.DailyStats{}, err
			}
		}
		ny, nm, nd := nextCalendarDay(ty, tm, td)
		dstDayEnd := dayStart(ny, nm, nd, r.Loc)
		if !dstDayEnd.After(cur) {
			cy, cm, cd := cur.In(r.Loc).Date()
			cy, cm, cd = nextCalendarDay(cy, cm, cd)
			dstDayEnd = dayStart(cy, cm, cd, r.Loc)
		}
		segEnd := dstDayEnd
		if segEnd.After(r.To) {
			segEnd = r.To
		}
		agg, err := s.st.Q.StatSummaryRange(ctx, db.StatSummaryRangeParams{
			UserID: userID, FromS: dstDayStart.Unix(), ToS: segEnd.Unix(),
		})
		if err != nil {
			return model.DailyStats{}, err
		}
		if agg.TotalPages > 0 {
			out.Items = append(out.Items, model.DailyStat{
				Date:    time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC),
				Seconds: agg.TotalSeconds,
				Pages:   agg.TotalPages,
			})
		}
		cur = dstDayEnd
	}
	return out, nil
}

// Books returns reading time per book, most read first, aggregated in SQL.
func (s *Service) Books(ctx context.Context, userID string, r Range, limit int) (model.BookStats, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.st.Q.StatBooksAgg(ctx, db.StatBooksAggParams{
		UserID: userID, FromS: r.From.Unix(), ToS: r.To.Unix(), Lim: int64(limit),
	})
	if err != nil {
		return model.BookStats{}, err
	}
	out := model.BookStats{Items: make([]model.BookStat, 0, len(rows))}
	for _, row := range rows {
		out.Items = append(out.Items, model.BookStat{
			BookHash:   row.BookHash,
			Title:      row.Title,
			Authors:    row.Authors,
			Seconds:    row.Seconds,
			Pages:      row.Pages,
			LastReadAt: time.Unix(row.LastRead, 0).UTC(),
		})
	}
	return out, nil
}
