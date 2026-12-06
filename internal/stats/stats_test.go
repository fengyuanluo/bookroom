package stats

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func openStatsStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "stats.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "reader", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))
	return st, "u1"
}

func TestStatsSummaryDailyBooksAndDST(t *testing.T) {
	st, uid := openStatsStore(t)
	ctx := context.Background()
	svc := New(st)

	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)

	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.UpsertStatBook(ctx, db.UpsertStatBookParams{UserID: uid, BookHash: "b1", Title: "Book One", Authors: "Auth 1", UpdatedAt: now}))
	require.NoError(t, st.WQ.UpsertStatBook(ctx, db.UpsertStatBookParams{UserID: uid, BookHash: "b2", Title: "Book Two", Authors: "Auth 2", UpdatedAt: now}))

	// 2025-03-09 is spring-forward in America/New_York (02:00 EST -> 03:00 EDT).
	// Put the same (b1, page 1) before 02:00 (01:30 EST) and after 03:00 (03:30 EDT) on 2025-03-09
	// to verify distinct page deduplication across the DST jump on the transition day.
	evTimes := []struct {
		book string
		page int64
		at   time.Time
		dur  int64
	}{
		{"b1", 1, time.Date(2025, 3, 8, 23, 30, 0, 0, ny), 40},  // Mar 8 in NY (Mar 9 in UTC!)
		{"b1", 1, time.Date(2025, 3, 9, 1, 30, 0, 0, ny), 30},   // Mar 9 before spring-forward
		{"b1", 1, time.Date(2025, 3, 9, 3, 30, 0, 0, ny), 50},   // Mar 9 after spring-forward (same page!)
		{"b2", 5, time.Date(2025, 3, 9, 20, 0, 0, 0, ny), 100},  // Mar 9 evening
		{"b2", 6, time.Date(2025, 3, 10, 10, 0, 0, 0, ny), 120}, // Mar 10 (EDT)
		// Fall-back day 2025-11-02 (02:00 EDT -> 01:00 EST).
		{"b1", 2, time.Date(2025, 11, 2, 0, 30, 0, 0, ny), 45},
		{"b1", 2, time.Date(2025, 11, 2, 23, 30, 0, 0, ny), 55},
	}
	for _, ev := range evTimes {
		require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
			UserID: uid, BookHash: ev.book, Page: ev.page, StartTime: ev.at.Unix(), Duration: ev.dur, TotalPages: 100, UpdatedAt: now,
		}))
	}

	tzNY := "America/New_York"
	from := openapi_types.Date{Time: time.Date(2025, 3, 8, 0, 0, 0, 0, time.UTC)}
	to := openapi_types.Date{Time: time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)}
	rng, err := NewRange(&from, &to, &tzNY)
	require.NoError(t, err)

	sum, err := svc.Summary(ctx, uid, rng)
	require.NoError(t, err)
	assert.Equal(t, int64(40+30+50+100+120), sum.TotalSeconds)
	assert.Equal(t, int64(3), sum.TotalPages) // (b1,1), (b2,5), (b2,6)
	assert.Equal(t, 2, sum.BooksRead)
	assert.Equal(t, 3, sum.ReadingDays)
	assert.Equal(t, 3, sum.LongestStreak)

	daily, err := svc.Daily(ctx, uid, rng)
	require.NoError(t, err)
	require.Len(t, daily.Items, 3)
	assert.Equal(t, "2025-03-08", daily.Items[0].Date.Format(time.DateOnly))
	assert.Equal(t, int64(40), daily.Items[0].Seconds)
	assert.Equal(t, int64(1), daily.Items[0].Pages)
	assert.Equal(t, "2025-03-09", daily.Items[1].Date.Format(time.DateOnly))
	assert.Equal(t, int64(180), daily.Items[1].Seconds)
	assert.Equal(t, int64(2), daily.Items[1].Pages, "same page before/after DST jump counted once")
	assert.Equal(t, "2025-03-10", daily.Items[2].Date.Format(time.DateOnly))
	assert.Equal(t, int64(120), daily.Items[2].Seconds)
	assert.Equal(t, int64(1), daily.Items[2].Pages)

	// Full year span covering both spring-forward and fall-back.
	yearTo := openapi_types.Date{Time: time.Date(2025, 11, 5, 0, 0, 0, 0, time.UTC)}
	yearRng, err := NewRange(&from, &yearTo, &tzNY)
	require.NoError(t, err)
	yearDaily, err := svc.Daily(ctx, uid, yearRng)
	require.NoError(t, err)
	require.Len(t, yearDaily.Items, 4)
	assert.Equal(t, "2025-11-02", yearDaily.Items[3].Date.Format(time.DateOnly))
	assert.Equal(t, int64(100), yearDaily.Items[3].Seconds)
	assert.Equal(t, int64(1), yearDaily.Items[3].Pages)

	// Half-hour offset timezone (Asia/Kolkata +05:30).
	tzIN := kolkata.String()
	inRng, err := NewRange(&from, &to, &tzIN)
	require.NoError(t, err)
	inDaily, err := svc.Daily(ctx, uid, inRng)
	require.NoError(t, err)
	assert.NotEmpty(t, inDaily.Items)

	// Books aggregation sorted by total seconds descending.
	books, err := svc.Books(ctx, uid, rng, 10)
	require.NoError(t, err)
	require.Len(t, books.Items, 2)
	assert.Equal(t, "b2", books.Items[0].BookHash)
	assert.Equal(t, "Book Two", books.Items[0].Title)
	assert.Equal(t, int64(220), books.Items[0].Seconds)
	assert.Equal(t, int64(2), books.Items[0].Pages)
	assert.Equal(t, "b1", books.Items[1].BookHash)
	assert.Equal(t, int64(120), books.Items[1].Seconds)
	assert.Equal(t, int64(1), books.Items[1].Pages)

	// Deleting b1 stats at a cutoff drops earlier events but preserves later ones.
	cutoffMs := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	require.NoError(t, st.WQ.DeleteStatBook(ctx, db.DeleteStatBookParams{
		UserID: uid, BookHash: "b1", Title: "", Authors: "", Now: cutoffMs,
	}))
	afterSum, err := svc.Summary(ctx, uid, yearRng)
	require.NoError(t, err)
	// b1's March events (40+30+50) are dropped, b1's November events (45+55=100) remain, plus b2 (220).
	assert.Equal(t, int64(320), afterSum.TotalSeconds)
}

func TestStreaks(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2025, 5, day, 0, 0, 0, 0, time.UTC) }
	now := time.Date(2025, 5, 10, 14, 0, 0, 0, time.UTC)

	cur, longest := streaks(nil, now)
	assert.Equal(t, 0, cur)
	assert.Equal(t, 0, longest)

	// Active yesterday and day before (not yet today): current streak stays alive.
	cur, longest = streaks([]time.Time{d(1), d(2), d(3), d(4), d(8), d(9)}, now)
	assert.Equal(t, 2, cur)
	assert.Equal(t, 4, longest)

	// Active today extends streak.
	cur, longest = streaks([]time.Time{d(8), d(9), d(10)}, now)
	assert.Equal(t, 3, cur)
	assert.Equal(t, 3, longest)

	// Gap of 2 days breaks current streak.
	cur, longest = streaks([]time.Time{d(6), d(7), d(8)}, now)
	assert.Equal(t, 0, cur)
	assert.Equal(t, 3, longest)
}

func TestAmericaHavanaMidnightSpringForwardAndMaxRange(t *testing.T) {
	st, uid := openStatsStore(t)
	ctx := context.Background()
	svc := New(st)

	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.UpsertStatBook(ctx, db.UpsertStatBookParams{UserID: uid, BookHash: "b1", Title: "Havana", Authors: "A", UpdatedAt: now}))

	// 2025-03-09 in America/Havana skips 00:00:00..00:59:59 (jumps directly to 01:00:00 CDT).
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 1, StartTime: time.Date(2025, 3, 8, 23, 30, 0, 0, havana).Unix(), Duration: 40, TotalPages: 50, UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 2, StartTime: time.Date(2025, 3, 9, 1, 15, 0, 0, havana).Unix(), Duration: 60, TotalPages: 50, UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 3, StartTime: time.Date(2025, 3, 10, 12, 0, 0, 0, havana).Unix(), Duration: 90, TotalPages: 50, UpdatedAt: now,
	}))
	// Negative duration/start_time rows must be excluded from stats SQL queries.
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 4, StartTime: time.Date(2025, 3, 10, 12, 0, 0, 0, havana).Unix(), Duration: -100, TotalPages: 50, UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
		UserID: uid, BookHash: "b1", Page: 5, StartTime: -10, Duration: 100, TotalPages: 50, UpdatedAt: now,
	}))

	tz := "America/Havana"
	from := openapi_types.Date{Time: time.Date(2025, 3, 8, 0, 0, 0, 0, time.UTC)}
	to := openapi_types.Date{Time: time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)}
	rng, err := NewRange(&from, &to, &tz)
	require.NoError(t, err)

	sum, err := svc.Summary(ctx, uid, rng)
	require.NoError(t, err)
	assert.Equal(t, "2025-03-08", sum.From.Format(time.DateOnly))
	assert.Equal(t, "2025-03-10", sum.To.Format(time.DateOnly))
	assert.Equal(t, int64(190), sum.TotalSeconds)
	assert.Equal(t, int64(3), sum.TotalPages)
	assert.Equal(t, 3, sum.ReadingDays)
	assert.Equal(t, 3, sum.LongestStreak)

	daily, err := svc.Daily(ctx, uid, rng)
	require.NoError(t, err)
	require.Len(t, daily.Items, 3)
	assert.Equal(t, "2025-03-08", daily.Items[0].Date.Format(time.DateOnly))
	assert.Equal(t, int64(40), daily.Items[0].Seconds)
	assert.Equal(t, "2025-03-09", daily.Items[1].Date.Format(time.DateOnly))
	assert.Equal(t, int64(60), daily.Items[1].Seconds)
	assert.Equal(t, "2025-03-10", daily.Items[2].Date.Format(time.DateOnly))
	assert.Equal(t, int64(90), daily.Items[2].Seconds)

	// Ranges > 20 years must be rejected.
	tooFar := openapi_types.Date{Time: time.Date(2045, 3, 9, 0, 0, 0, 0, time.UTC)}
	_, err = NewRange(&from, &tooFar, &tz)
	require.Error(t, err)
}
