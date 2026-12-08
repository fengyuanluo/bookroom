package kosync

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// regression: INV-1.7 — short books (total < 50 pages) must not lock out same-device small forward progress
// or intentional backward flips due to Readest [max(1, round(pct*total)), total] integer-page rounding.
func TestShortBookRoundingDoesNotBlockForwardOrFlip(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	workID := "wk_" + strings.Repeat("6", 32)
	epubHash := strings.Repeat("e", 32)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: workID, PrimaryHash: epubHash, Title: "Short Pamphlet", Authors: `["Author"]`,
			NormTitle: "shortpamphlet", NormAuthor: "author", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: epubHash, WorkID: workID, Format: "EPUB", Size: 512, FileName: epubHash + ".epub",
			OriginalFilename: "short.epub", FilenameMd5: epubHash, CreatedAt: now, UpdatedAt: now,
		})
	}))

	// Seed a 10-page Readest book config so mirror() preserves total=10.
	cfgAt := now - 10_000
	require.NoError(t, st.WQ.UpsertConfig(ctx, db.UpsertConfigParams{
		UserID: uid, BookHash: epubHash, Xpointer: new("/body/DocFragment[1]/body/p[1]"),
		Progress: new(`[1,10]`), CreatedAt: &cfgAt, UpdatedAt: &cfgAt,
	}))

	// 1. total=10: establish device dev-1 at 0.15, intentionally flip back to 0.02 -> mirror [1, 10] (0.10),
	// then same device advances to 0.04 -> MUST succeed (math.Max(1, ...) prevents 1 > 0 lockout).
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[15]", Percentage: 0.15,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[2]", Percentage: 0.02,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err := svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	require.NotNil(t, got.Progress)
	assert.Equal(t, "/body/DocFragment[1]/body/p[2]", *got.Progress)

	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[4]", Percentage: 0.04,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	require.NotNil(t, got.Progress)
	assert.Equal(t, "/body/DocFragment[1]/body/p[4]", *got.Progress)
	assert.InDelta(t, 0.04, *got.Percentage, 1e-6)

	// 2. total=10: 0.26 -> mirror [3, 10] (0.30), then same device advances to 0.29 -> MUST succeed.
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[26]", Percentage: 0.26,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[29]", Percentage: 0.29,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	require.NotNil(t, got.Progress)
	assert.Equal(t, "/body/DocFragment[1]/body/p[29]", *got.Progress)
	assert.InDelta(t, 0.29, *got.Percentage, 1e-6)

	// 3. Same device intentionally flips backward from 0.29 -> 0.12 -> MUST succeed.
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[12]", Percentage: 0.12,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/DocFragment[1]/body/p[12]", *got.Progress)
	assert.InDelta(t, 0.12, *got.Percentage, 1e-6)

	// 4. Different device sending 0.05 < 0.12 is still rejected.
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[5]", Percentage: 0.05,
		Device: "PocketBook", DeviceId: new("dev-2"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/DocFragment[1]/body/p[12]", *got.Progress)

	// 5. Readest advancing ahead to [5, 10] still protects against stale KOSync writes.
	later := time.Now().UnixMilli() + 5000
	require.NoError(t, st.WQ.UpsertConfig(ctx, db.UpsertConfigParams{
		UserID: uid, BookHash: epubHash, Xpointer: new("/body/DocFragment[1]/body/p[50]"),
		Progress: new(`[5,10]`), CreatedAt: &cfgAt, UpdatedAt: &later,
	}))
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: epubHash, Progress: "/body/DocFragment[1]/body/p[40]", Percentage: 0.40,
		Device: "KOReader", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, epubHash)
	require.NoError(t, err)
	assert.Equal(t, "/body/DocFragment[1]/body/p[50]", *got.Progress)
}

// regression: INV-1.7 — property test across total in [1, 1000] verifying same-device forward advances
// and intentional backward flips always persist without integer-page rounding lockout.
func TestPropertyKosyncSameDeviceProgressAcrossTotalPages(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	trial := 0

	prop := func(rawTotal uint16, rawBase uint16, rawDelta uint16, rawFlip uint16) bool {
		trial++
		total := int(rawTotal%1000) + 1 // [1, 1000]
		// Quantize percentages cleanly in [0.001, 0.990] with small step within single-page rounding buckets.
		p1 := float64(int(rawBase%900)+1) / 1000.0
		p2 := math.Min(1.0, p1+float64(int(rawDelta%40)+1)/1000.0)
		pFlip := float64(int(rawFlip%uint16(max(1, int(p1*1000))))) / 1000.0

		hash := fmt.Sprintf("%032x", trial)
		workID := "wk_" + hash
		oldAt := now - 5000
		if err := st.Tx(ctx, func(q *db.Queries) error {
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: workID, PrimaryHash: hash, Title: "Prop", Authors: `["Auth"]`,
				NormTitle: "prop", NormAuthor: "auth", Tags: "[]", WorkType: "published",
				LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: hash, WorkID: workID, Format: "EPUB", Size: 100, FileName: hash + ".epub",
				OriginalFilename: "p.epub", FilenameMd5: hash, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			return q.UpsertConfig(ctx, db.UpsertConfigParams{
				UserID: uid, BookHash: hash, Xpointer: new("/body/DocFragment[1]/body/p[1]"),
				Progress: new(fmt.Sprintf("[0,%d]", total)), CreatedAt: &oldAt, UpdatedAt: &oldAt,
			})
		}); err != nil {
			t.Logf("setup error: %v", err)
			return false
		}

		xp1 := fmt.Sprintf("/body/DocFragment[1]/body/p[%d]", trial*3+1)
		xp2 := fmt.Sprintf("/body/DocFragment[1]/body/p[%d]", trial*3+2)
		xp3 := fmt.Sprintf("/body/DocFragment[1]/body/p[%d]", trial*3+3)

		if _, err := svc.Put(ctx, uid, model.KosyncProgressIn{
			Document: hash, Progress: xp1, Percentage: p1, Device: "KR", DeviceId: new("d1"),
		}); err != nil {
			return false
		}
		got1, err := svc.Get(ctx, uid, hash)
		if err != nil || got1.Progress == nil || *got1.Progress != xp1 {
			t.Logf("initial put failed total=%d p1=%.3f got=%v", total, p1, got1.Progress)
			return false
		}
		if _, err := svc.Put(ctx, uid, model.KosyncProgressIn{
			Document: hash, Progress: xp2, Percentage: p2, Device: "KR", DeviceId: new("d1"),
		}); err != nil {
			return false
		}
		got2, err := svc.Get(ctx, uid, hash)
		if err != nil || got2.Progress == nil || *got2.Progress != xp2 {
			t.Logf("forward failed total=%d p1=%.3f p2=%.3f got=%v", total, p1, p2, got2.Progress)
			return false
		}

		if pFlip < p2 {
			if _, err := svc.Put(ctx, uid, model.KosyncProgressIn{
				Document: hash, Progress: xp3, Percentage: pFlip, Device: "KR", DeviceId: new("d1"),
			}); err != nil {
				return false
			}
			got3, err := svc.Get(ctx, uid, hash)
			if err != nil || got3.Progress == nil || *got3.Progress != xp3 {
				t.Logf("flip failed total=%d p2=%.3f pFlip=%.3f got=%v", total, p2, pFlip, got3.Progress)
				return false
			}
		}
		return true
	}

	require.NoError(t, quick.Check(prop, &quick.Config{MaxCount: 100}))
}

// regression: INV-1.7 — explicit floor-bound verification for [1, 100] (percentPages) and total=1 books.
func TestFloorBoundSameDeviceAndInitialGuard(t *testing.T) {
	st, _, svc, uid := openKosyncEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// 1. [1, 100] Readest floor (0.01) blocks unlinked/other-device 0.005, while same device owning
	// 0.002 advances cleanly to 0.005 without being locked out by [1, 100] rounding.
	work100 := "wk_" + strings.Repeat("a", 32)
	hash100 := strings.Repeat("a", 32)
	cfgAt := now - 5_000
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: work100, PrimaryHash: hash100, Title: "Floor100", Authors: `["A"]`,
			NormTitle: "floor100", NormAuthor: "a", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: hash100, WorkID: work100, Format: "EPUB", Size: 512, FileName: hash100 + ".epub",
			OriginalFilename: "f100.epub", FilenameMd5: hash100, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.UpsertConfig(ctx, db.UpsertConfigParams{
			UserID: uid, BookHash: hash100, Xpointer: new("/body/DocFragment[1]/body/p[1]"),
			Progress: new(`[1,100]`), CreatedAt: &cfgAt, UpdatedAt: &cfgAt,
		})
	}))

	// Another device sending 0.005 (< 1/100) before any link/prev ownership is rejected.
	_, err := svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: hash100, Progress: "/body/DocFragment[1]/body/p[2]", Percentage: 0.005,
		Device: "Foreign", DeviceId: new("foreign-1"),
	})
	require.NoError(t, err)
	got, err := svc.Get(ctx, uid, hash100)
	require.NoError(t, err)
	assert.Equal(t, "/body/DocFragment[1]/body/p[1]", *got.Progress)

	// Device dev-1 establishes at 0.02, intentionally flips back to 0.002 -> mirror [1, 100],
	// then advances 0.002 -> 0.005 -> MUST succeed (1 > max(1, round(0.002*100)) is false).
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: hash100, Progress: "/body/DocFragment[1]/body/p[10]", Percentage: 0.02,
		Device: "KR", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: hash100, Progress: "/body/DocFragment[1]/body/p[2]", Percentage: 0.002,
		Device: "KR", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	_, err = svc.Put(ctx, uid, model.KosyncProgressIn{
		Document: hash100, Progress: "/body/DocFragment[1]/body/p[5]", Percentage: 0.005,
		Device: "KR", DeviceId: new("dev-1"),
	})
	require.NoError(t, err)
	got, err = svc.Get(ctx, uid, hash100)
	require.NoError(t, err)
	assert.Equal(t, "/body/DocFragment[1]/body/p[5]", *got.Progress)
	assert.InDelta(t, 0.005, *got.Percentage, 1e-6)
}
