package library

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

var seedNow = time.Now().UnixMilli()

// seed fills a library of n works (every 10th work also carrying a second PDF format, so 22k files across
// 20k works) where a third of works are materialized in the user's shelves (ADR 0014, ADR 0018).
func seed(b *testing.B, n int) (*Service, string) {
	b.Helper()
	dir := b.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	lib, err := New(st, dir, 1<<30, false)
	if err != nil {
		b.Fatal(err)
	}
	const uid = "u1"
	now := seedNow
	err = st.Tx(ctx, func(q *db.Queries) error {
		if err := q.CreateUser(ctx, db.CreateUserParams{
			ID: uid, Username: "u", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		for i := range n {
			h := fmt.Sprintf("%032x", i)
			wid := "wk_" + h
			title := fmt.Sprintf("第%d卷 修仙传说 Book %d", i, i)
			authors := fmt.Sprintf(`["作者%d"]`, i%500)
			w := db.Work{
				ID:           wid,
				PrimaryHash:  h,
				Title:        title,
				Authors:      authors,
				NormTitle:    store.NormWorkTitle(title),
				NormAuthor:   store.NormWorkAuthorsJSON(authors),
				Tags:         fmt.Sprintf(`["tag%d"]`, i%50),
				WorkType:     string(model.WorkTypeUnknown),
				LockedFields: "[]",
				CreatedAt:    now + int64(i),
				UpdatedAt:    now + int64(i),
			}
			if err := q.InsertWork(ctx, insertWorkParams(&w)); err != nil {
				return err
			}
			lb := db.LibraryBook{
				Hash:             h,
				WorkID:           wid,
				Format:           "EPUB",
				Size:             1,
				FileName:         "f.epub",
				OriginalFilename: "f.epub",
				FilenameMd5:      h,
				CreatedAt:        now + int64(i),
				UpdatedAt:        now + int64(i),
			}
			if err := q.InsertLibraryBook(ctx, insertBookParams(&lb)); err != nil {
				return err
			}
			if i%10 == 0 {
				h2 := fmt.Sprintf("f%031x", i)
				lb2 := db.LibraryBook{
					Hash:             h2,
					WorkID:           wid,
					Format:           "PDF",
					Size:             2,
					FileName:         "f.pdf",
					OriginalFilename: "f.pdf",
					FilenameMd5:      h2,
					CreatedAt:        now + int64(i),
					UpdatedAt:        now + int64(i),
				}
				if err := q.InsertLibraryBook(ctx, insertBookParams(&lb2)); err != nil {
					return err
				}
			}
			if i%3 == 0 {
				shelf := fmt.Sprintf("小说/分类%d", i%20)
				row := BookRow(&w, &lb, uid, now)
				row.GroupID = new(GroupID(shelf))
				row.GroupName = new(shelf)
				row.GroupUpdatedAt = &now
				if err := q.UpsertBook(ctx, ToUpsertBookParams(&row)); err != nil {
					return err
				}
				if err := q.UpsertUserWorkState(ctx, db.UpsertUserWorkStateParams{
					UserID:         uid,
					WorkID:         wid,
					GroupName:      shelf,
					GroupUpdatedAt: now,
					UpdatedAt:      now,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := st.W.ExecContext(ctx, "ANALYZE"); err != nil {
		b.Fatal(err)
	}
	return lib, uid
}

// BenchmarkList20k measures the native list endpoint's query and duplicate scanner at 20,000 works.
// Run: go test ./internal/library -bench List20k -benchtime 20x
func BenchmarkList20k(b *testing.B) {
	lib, uid := seed(b, 20000)
	ctx := context.Background()
	shelf := "小说/分类7"
	cases := []struct {
		name string
		q    ListQuery
	}{
		{"newest", ListQuery{Sort: "added", Desc: true, Limit: 50}},
		{"title", ListQuery{Sort: "title", Limit: 50}},
		{"format-pdf", ListQuery{Format: "PDF", Sort: "added", Desc: true, Limit: 50}},
		{"search-2-chars", ListQuery{Q: "修仙", Limit: 50}},
		{"search-rare", ListQuery{Q: "Book 19999", Limit: 50}},
		{"shelf", ListQuery{Shelf: &shelf, Limit: 50}},
		{"tag", ListQuery{Tag: "tag7", Limit: 50}},
		// Work i was added at now+i, so position 15000 of the newest-first order is work 4999.
		{"deep-page-keyset", ListQuery{Sort: "added", Desc: true, Limit: 50,
			Cursor: cursor{Sort: "added", Desc: true, Num: new(seedNow + 4999), WorkID: fmt.Sprintf("wk_%032x", 4999)}.encode()}},
		{"deep-page-offset", ListQuery{Sort: "added", Desc: true, Limit: 50, Cursor: EncodeCursor(15000)}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := lib.List(ctx, uid, c.q); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("shelves", func(b *testing.B) {
		for b.Loop() {
			if _, err := lib.Shelves(ctx, uid); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("explore-catalog", func(b *testing.B) {
		for b.Loop() {
			if _, err := lib.ExploreCatalog(ctx, uid); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("explore-relevance-rare", func(b *testing.B) {
		for b.Loop() {
			if _, err := lib.List(ctx, uid, ListQuery{Q: "Book 19999", Sort: "relevance", Limit: 50}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("scan-duplicates-20k", func(b *testing.B) {
		for b.Loop() {
			if _, err := lib.ScanDuplicates(ctx, uid, 50, ""); err != nil {
				b.Fatal(err)
			}
		}
	})
}
