package model

import "time"

// StatsSummary aggregates reading activity and day streaks across a date range.
type StatsSummary struct {
	BooksRead     int
	CurrentStreak int
	From          time.Time
	LongestStreak int
	ReadingDays   int
	To            time.Time
	TotalPages    int64
	TotalSeconds  int64
}

// DailyStat holds reading totals for a single calendar day.
type DailyStat struct {
	Date    time.Time
	Pages   int64
	Seconds int64
}

// DailyStats bundles per-day reading stats in a timezone.
type DailyStats struct {
	Items    []DailyStat
	Timezone string
}

// BookStat holds reading totals for one book.
type BookStat struct {
	Authors    string
	BookHash   string
	LastReadAt time.Time
	Pages      int64
	Seconds    int64
	Title      string
}

// BookStats wraps per-book reading totals.
type BookStats struct {
	Items []BookStat
}
