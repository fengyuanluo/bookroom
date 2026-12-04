// Package stats aggregates KOReader page events (stat_pages) into reading time per day and per book. Nothing
// is precomputed: events are the source of truth (docs/adr/0008-reading-stats-raw-events.md).
package stats

import (
	"context"
	"slices"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Service computes statistics.
type Service struct {
	st *store.Store
}

// New builds the service.
func New(st *store.Store) *Service { return &Service{st: st} }

// Range is an inclusive date range in a time zone.
type Range struct {
	From, To time.Time // midnight of the first day and of the day after the last, in Loc
	Loc      *time.Location
}

// NewRange resolves optional dates (default: the last 30 days) and an optional IANA zone.
func NewRange(from, to *openapi_types.Date, tz *string) (Range, error) {
	loc := time.Local
	if tz != nil && *tz != "" {
		l, err := time.LoadLocation(*tz)
		if err != nil {
			return Range{}, apperr.BadRequest("unknown time zone " + *tz)
		}
		loc = l
	}
	now := time.Now().In(loc)
	end := midnight(now, loc).AddDate(0, 0, 1)
	if to != nil {
		end = midnight(to.Time, loc).AddDate(0, 0, 1)
	}
	start := end.AddDate(0, 0, -30)
	if from != nil {
		start = midnight(from.Time, loc)
	}
	if !start.Before(end) {
		return Range{}, apperr.BadRequest("from must not be after to")
	}
	return Range{From: start, To: end, Loc: loc}, nil
}

func midnight(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

func utcDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Summary totals a range in SQL and computes streaks from deduplicated active 15-minute buckets.
func (s *Service) Summary(ctx context.Context, userID string, r Range) (api.StatsSummary, error) {
	from, to := r.From.Unix(), r.To.Unix()
	agg, err := s.st.Q.StatSummaryRange(ctx, db.StatSummaryRangeParams{UserID: userID, FromS: from, ToS: to})
	if err != nil {
		return api.StatsSummary{}, err
	}
	buckets, err := s.st.Q.StatActiveBuckets(ctx, userID)
	if err != nil {
		return api.StatsSummary{}, err
	}
	out := api.StatsSummary{
		From:         openapi_types.Date{Time: r.From},
		To:           openapi_types.Date{Time: r.To.AddDate(0, 0, -1)},
		TotalSeconds: agg.TotalSeconds,
		TotalPages:   agg.TotalPages,
		BooksRead:    int(agg.BooksRead),
	}
	var allDays []time.Time
	var curDayEnd int64
	for _, ts := range buckets {
		if len(allDays) == 0 || ts >= curDayEnd {
			t := time.Unix(ts, 0).In(r.Loc)
			allDays = append(allDays, utcDate(t))
			curDayEnd = midnight(t, r.Loc).AddDate(0, 0, 1).Unix()
			if ts >= from && ts < to {
				out.ReadingDays++
			}
		}
	}
	out.CurrentStreak, out.LongestStreak = streaks(allDays, time.Now().In(r.Loc))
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
func (s *Service) Daily(ctx context.Context, userID string, r Range) (api.DailyStats, error) {
	out := api.DailyStats{Timezone: r.Loc.String(), Items: []api.DailyStat{}}
	appendFixed := func(from, to time.Time, offsetSec int) error {
		rows, err := s.st.Q.StatDailyAgg(ctx, db.StatDailyAggParams{
			OffsetS: int64(offsetSec), UserID: userID, FromS: from.Unix(), ToS: to.Unix(),
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			out.Items = append(out.Items, api.DailyStat{
				Date:    openapi_types.Date{Time: time.Unix(row.DayNum*86400, 0).UTC()},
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
				return api.DailyStats{}, err
			}
			break
		}
		dstDayStart := midnight(boundEnd.In(r.Loc), r.Loc)
		if dstDayStart.Before(cur) {
			dstDayStart = cur
		}
		if cur.Before(dstDayStart) {
			if err := appendFixed(cur, dstDayStart, off); err != nil {
				return api.DailyStats{}, err
			}
		}
		dstDayEnd := dstDayStart.AddDate(0, 0, 1)
		if !dstDayEnd.After(cur) {
			dstDayEnd = cur.AddDate(0, 0, 1)
		}
		segEnd := dstDayEnd
		if segEnd.After(r.To) {
			segEnd = r.To
		}
		agg, err := s.st.Q.StatSummaryRange(ctx, db.StatSummaryRangeParams{
			UserID: userID, FromS: dstDayStart.Unix(), ToS: segEnd.Unix(),
		})
		if err != nil {
			return api.DailyStats{}, err
		}
		if agg.TotalPages > 0 {
			out.Items = append(out.Items, api.DailyStat{
				Date:    openapi_types.Date{Time: utcDate(dstDayStart)},
				Seconds: agg.TotalSeconds,
				Pages:   agg.TotalPages,
			})
		}
		cur = dstDayEnd
	}
	return out, nil
}

// Books returns reading time per book, most read first, aggregated in SQL.
func (s *Service) Books(ctx context.Context, userID string, r Range, limit int) (api.BookStats, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.st.Q.StatBooksAgg(ctx, db.StatBooksAggParams{
		UserID: userID, FromS: r.From.Unix(), ToS: r.To.Unix(), Lim: int64(limit),
	})
	if err != nil {
		return api.BookStats{}, err
	}
	out := api.BookStats{Items: make([]api.BookStat, 0, len(rows))}
	for _, row := range rows {
		out.Items = append(out.Items, api.BookStat{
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
