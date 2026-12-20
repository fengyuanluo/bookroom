package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestTxRollbackOnPanicDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer st.Close()

	now := time.Now().UnixMilli()
	assert.Panics(t, func() {
		_ = st.Tx(ctx, func(q *db.Queries) error {
			err := q.CreateUser(ctx, db.CreateUserParams{
				ID: "u-panic", Username: "panicker", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
			})
			require.NoError(t, err)
			panic("boom inside tx")
		})
	})

	// Single-connection write pool s.W must still be usable immediately and panicked write rolled back.
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err = st.Tx(tctx, func(q *db.Queries) error {
		return q.CreateUser(tctx, db.CreateUserParams{
			ID: "u-ok", Username: "survivor", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
		})
	})
	require.NoError(t, err)

	_, err = st.Q.GetUser(ctx, "u-panic")
	assert.True(t, store.IsNotFound(err), "panicked tx must have rolled back")
	u, err := st.Q.GetUser(ctx, "u-ok")
	require.NoError(t, err)
	assert.Equal(t, "survivor", u.Username)
}

func TestIndexesAndIncrementalSyncQueryPlans(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "plan.db"))
	require.NoError(t, err)
	defer st.Close()

	explain := func(q string, args ...any) string {
		rows, err := st.R.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		require.NoError(t, err)
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			lines = append(lines, detail)
		}
		require.NoError(t, rows.Err())
		return strings.Join(lines, "\n")
	}

	// PullConfigs UNION uses both updated_at and deleted_at indexes instead of scanning book_configs.
	plan := explain(`
		SELECT c1.* FROM book_configs c1 WHERE c1.user_id = ?1 AND c1.updated_at > ?2
		UNION
		SELECT c2.* FROM book_configs c2 WHERE c2.user_id = ?1 AND c2.deleted_at > ?2
		ORDER BY updated_at DESC`, "u1", int64(100))
	assert.Contains(t, plan, "book_configs_updated", plan)
	assert.Contains(t, plan, "book_configs_deleted", plan)
	assert.NotContains(t, plan, "SCAN book_configs", plan)

	// PullNotes UNION uses both updated_at and deleted_at indexes instead of scanning book_notes.
	plan = explain(`
		SELECT n1.* FROM book_notes n1 WHERE n1.user_id = ?1 AND n1.updated_at > ?2
		UNION
		SELECT n2.* FROM book_notes n2 WHERE n2.user_id = ?1 AND n2.deleted_at > ?2
		ORDER BY updated_at DESC`, "u1", int64(100))
	assert.Contains(t, plan, "book_notes_updated", plan)
	assert.Contains(t, plan, "book_notes_deleted", plan)
	assert.NotContains(t, plan, "SCAN book_notes", plan)

	// Expired refresh token cleanup uses refresh_tokens_expires index.
	plan = explain(`DELETE FROM refresh_tokens WHERE expires_at < ?`, int64(100))
	assert.Contains(t, plan, "refresh_tokens_expires", plan)

	// KOSync title lookup UNION uses both expression indexes on books(user_id, lower(title)) and source_title.
	plan = explain(`
		SELECT b1.book_hash,
		       COALESCE((SELECT l.work_id FROM library_books l WHERE l.hash = b1.book_hash), '') AS work_id,
		       b1.title, b1.source_title, b1.author, b1.updated_at,
		       COALESCE((SELECT CASE WHEN w.primary_hash = b1.book_hash THEN 1 ELSE 0 END FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.hash = b1.book_hash), 0) AS is_primary,
		       COALESCE((SELECT l.created_at FROM library_books l WHERE l.hash = b1.book_hash), 0) AS lib_created_at
		FROM books b1
		WHERE b1.user_id = ?1 AND b1.deleted_at IS NULL AND b1.format = 'EPUB' AND lower(b1.title) = lower(?2)
		UNION
		SELECT b2.book_hash,
		       COALESCE((SELECT l.work_id FROM library_books l WHERE l.hash = b2.book_hash), '') AS work_id,
		       b2.title, b2.source_title, b2.author, b2.updated_at,
		       COALESCE((SELECT CASE WHEN w.primary_hash = b2.book_hash THEN 1 ELSE 0 END FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.hash = b2.book_hash), 0) AS is_primary,
		       COALESCE((SELECT l.created_at FROM library_books l WHERE l.hash = b2.book_hash), 0) AS lib_created_at
		FROM books b2
		WHERE b2.user_id = ?1 AND b2.deleted_at IS NULL AND b2.format = 'EPUB' AND b2.source_title IS NOT NULL AND lower(b2.source_title) = lower(?2)
		ORDER BY is_primary DESC, updated_at DESC, lib_created_at DESC`, "u1", "Dune")
	assert.Contains(t, plan, "books_title_lower (user_id=? AND <expr>=?)", plan)
	assert.Contains(t, plan, "books_source_title_lower (user_id=? AND <expr>=?)", plan)

	// KOSync library_books & works fallback uses filename_md5 and works_title indexes.
	plan = explain(`SELECT l.hash FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.filename_md5 = ? ORDER BY CASE WHEN l.hash = w.primary_hash THEN 1 ELSE 0 END DESC, l.created_at DESC`, "abcd")
	assert.Contains(t, plan, "library_books_filename_md5", plan)
	plan = explain(`SELECT l.hash, l.work_id, w.title, w.authors, w.updated_at FROM library_books l JOIN works w ON w.id = l.work_id WHERE l.format = 'EPUB' AND w.title = ? COLLATE NOCASE ORDER BY CASE WHEN l.hash = w.primary_hash THEN 1 ELSE 0 END DESC, l.created_at DESC, l.hash ASC`, "Dune")
	assert.Contains(t, plan, "works_title", plan)

	// Works partial indexes for ISBN and norm_group, plus covering indexes for Explore facets and user_work_states.
	plan = explain(`SELECT * FROM works WHERE isbn = ? AND isbn != '' ORDER BY created_at ASC, id ASC`, "9787536692930")
	assert.Contains(t, plan, "works_isbn", plan)
	plan = explain(`SELECT * FROM works WHERE norm_title = ? AND norm_author = ? AND norm_title != '' AND norm_author != ''`, "三体", "刘慈欣")
	assert.Contains(t, plan, "works_norm_group", plan)
	plan = explain(`SELECT format, COUNT(DISTINCT work_id) FROM library_books GROUP BY format`)
	assert.Contains(t, plan, "library_books_format_work", plan)
	plan = explain(`SELECT group_name, COUNT(*) FROM user_work_states WHERE user_id = ? AND group_name != '' GROUP BY group_name`, "u1")
	assert.Contains(t, plan, "user_work_states_shelf", plan)
	plan = explain(`SELECT reading_status, COUNT(*) FROM user_work_states WHERE user_id = ? AND reading_status != '' GROUP BY reading_status`, "u1")
	assert.Contains(t, plan, "user_work_states_status", plan)
	plan = explain(`SELECT DISTINCT CAST((p.start_time / 900) * 900 AS INTEGER) AS bucket FROM stat_pages p LEFT JOIN stat_books b ON b.user_id = p.user_id AND b.book_hash = p.book_hash WHERE p.user_id = ?1 AND p.start_time >= 0 AND p.duration >= 0 AND p.deleted_at IS NULL AND (b.deleted_at IS NULL OR p.start_time * 1000 >= b.deleted_at) ORDER BY bucket ASC`, "u1")
	assert.Contains(t, plan, "stat_pages_active", plan)

	// [P1-5] Partial index proofs on `user_work_states`: explicit `!= ''` prevents full-table `SCAN u` on count & List!
	plan = explain(`SELECT COUNT(*) FROM user_work_states u WHERE u.user_id = ? AND u.group_name != '' AND u.group_name = ?`, "u1", "SciFi")
	assert.Contains(t, plan, "user_work_states_shelf", plan)
	assert.NotContains(t, plan, "SCAN", plan)

	plan = explain(`SELECT COUNT(*) FROM user_work_states u WHERE u.user_id = ? AND u.group_name != '' AND (u.group_name = ? OR (u.group_name >= ? AND u.group_name < ?))`, "u1", "SciFi", "SciFi/", "SciFi0")
	assert.Contains(t, plan, "user_work_states_shelf", plan)
	assert.NotContains(t, plan, "SCAN", plan)

	plan = explain(`SELECT COUNT(*) FROM user_work_states u WHERE u.user_id = ? AND u.reading_status != '' AND u.reading_status = ?`, "u1", "reading")
	assert.Contains(t, plan, "user_work_states_status", plan)
	assert.NotContains(t, plan, "SCAN", plan)

	plan = explain(`SELECT w.id FROM works w LEFT JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id WHERE u.group_name != '' AND u.group_name = ? ORDER BY w.created_at DESC, w.id DESC LIMIT 51`, "u1", "SciFi")
	assert.Contains(t, plan, "user_work_states_shelf", plan)
	assert.NotContains(t, plan, "SCAN u", plan)

	plan = explain(`SELECT w.id FROM works w LEFT JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id WHERE u.reading_status != '' AND u.reading_status = ? ORDER BY w.created_at DESC, w.id DESC LIMIT 51`, "u1", "reading")
	assert.Contains(t, plan, "user_work_states_status", plan)
	assert.NotContains(t, plan, "SCAN u", plan)

	// [P1-5] Row-value keyset pagination on COLLATE NOCASE columns: `(w.title, w.id) > (? COLLATE NOCASE, ?)` must SEARCH, never SCAN!
	plan = explain(`SELECT w.id FROM works w LEFT JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id WHERE (w.title, w.id) > (? COLLATE NOCASE, ?) ORDER BY w.title COLLATE NOCASE ASC, w.id ASC LIMIT 51`, "u1", "Dune", "wk_"+strings.Repeat("0", 32))
	assert.Contains(t, plan, "SEARCH w USING", plan)
	assert.Contains(t, plan, "works_title", plan)
	assert.NotContains(t, plan, "SCAN", plan)

	plan = explain(`SELECT w.id FROM works w LEFT JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id WHERE (w.authors, w.id) < (? COLLATE NOCASE, ?) ORDER BY w.authors COLLATE NOCASE DESC, w.id DESC LIMIT 51`, "u1", `["Herbert"]`, "wk_"+strings.Repeat("f", 32))
	assert.Contains(t, plan, "SEARCH w USING", plan)
	assert.Contains(t, plan, "works_authors", plan)
	assert.NotContains(t, plan, "SCAN", plan)

	// [P1-10] & [P2-17]: kosync_links(book_hash) index serves single-hash and work-subquery deletes without SCAN; dead books_status_live is gone.
	plan = explain(`DELETE FROM kosync_links WHERE book_hash = ?`, strings.Repeat("a", 32))
	assert.Contains(t, plan, "kosync_links_book_hash", plan)
	assert.NotContains(t, plan, "SCAN kosync_links", plan)

	plan = explain(`DELETE FROM kosync_links WHERE book_hash IN (SELECT hash FROM library_books WHERE work_id = ?)`, "wk_"+strings.Repeat("a", 32))
	assert.Contains(t, plan, "kosync_links_book_hash", plan)
	assert.NotContains(t, plan, "SCAN kosync_links", plan)

	var deadIdxCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'books_status_live'`).Scan(&deadIdxCount))
	assert.Equal(t, 0, deadIdxCount, "dead index books_status_live must be dropped in 00006")
}

func TestMigration00004To00007UpgradeAndNormBackfill(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "migrate.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	migFS := os.DirFS("migrations")
	prov, err := goose.NewProvider(goose.DialectSQLite3, rawDB, migFS)
	require.NoError(t, err)
	// Migrate up to 00003 (pre-00004 / pre-00006 legacy schema).
	_, err = prov.UpTo(ctx, 3)
	require.NoError(t, err)

	now := time.Now().UnixMilli()
	_, err = rawDB.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, updated_at) VALUES ('u1', 'u1', 'x', ?, ?)`, now, now)
	require.NoError(t, err)

	insertLegacyLib := func(hash, title, authors, coverFile string) {
		_, err := rawDB.ExecContext(ctx, `INSERT INTO library_books (
			hash, format, size, file_name, original_filename, filename_md5,
			title, authors, tags, work_type, cover_file, cover_hash, locked_fields, created_at, updated_at
		) VALUES (?, 'EPUB', 10, ? || '.epub', ? || '.epub', ?, ?, ?, '[]', 'unknown', ?, '', '[]', ?, ?)`,
			hash, hash, hash, hash, title, authors, coverFile, now, now)
		require.NoError(t, err)
	}

	hUntouched := strings.Repeat("1", 32)
	hShelved := strings.Repeat("2", 32)
	hStatused := strings.Repeat("3", 32)
	hProgressed := strings.Repeat("4", 32)
	hConfigured := strings.Repeat("5", 32)
	hNoted := strings.Repeat("6", 32)
	hStatted := strings.Repeat("7", 32)
	hTombstoned := strings.Repeat("8", 32)

	insertLegacyLib(hUntouched, "未命名", `["佚名"]`, "")
	insertLegacyLib(hShelved, "Ｄｕｎｅ（上）", `["[美] 弗兰克·赫伯特"]`, hShelved+"-cov1.png")
	insertLegacyLib(hStatused, "庆余年", `["【猫腻】"]`, "")
	insertLegacyLib(hProgressed, "凡人修仙传", `["[忘语]"]`, "")
	insertLegacyLib(hConfigured, "三体", `["刘慈欣"]`, "")
	insertLegacyLib(hNoted, "Noted Book", `["Author"]`, "")
	insertLegacyLib(hStatted, "Statted Book", `["Author"]`, "")
	insertLegacyLib(hTombstoned, "Tombstoned Book", `["Author"]`, "")

	_, err = rawDB.ExecContext(ctx, `INSERT INTO scrape_jobs (hash, status, attempts, next_run_at, last_error, updated_at) VALUES (?, 'pending', 1, ?, '', ?)`,
		hShelved, now, now)
	require.NoError(t, err)

	insertLegacyBook := func(hash string, groupName, status, progress *string, updatedAt, deletedAt *int64) {
		_, err := rawDB.ExecContext(ctx, `INSERT INTO books (
			user_id, book_hash, format, title, author, group_name, group_updated_at,
			reading_status, reading_status_updated_at, progress, updated_at, deleted_at, synced_at
		) VALUES ('u1', ?, 'EPUB', ?, 'A', ?, ?, ?, ?, ?, ?, ?, ?)`,
			hash, hash, groupName, updatedAt, status, updatedAt, progress, updatedAt, deletedAt, now)
		require.NoError(t, err)
	}
	t1000 := int64(1000)
	t2500 := int64(2500)
	insertLegacyBook(hUntouched, nil, nil, nil, nil, nil)
	insertLegacyBook(hShelved, new(" 小说 / 科幻 "), nil, nil, &t1000, nil)
	insertLegacyBook(hStatused, nil, new("reading"), nil, &t1000, nil)
	insertLegacyBook(hProgressed, nil, nil, new("[10,100]"), &t1000, nil)
	insertLegacyBook(hConfigured, new("/"), nil, nil, &t1000, nil)
	_, err = rawDB.ExecContext(ctx, `INSERT INTO book_configs (user_id, book_hash, progress, updated_at) VALUES ('u1', ?, '[25,100]', ?)`, hConfigured, t2500)
	require.NoError(t, err)
	insertLegacyBook(hNoted, nil, nil, nil, nil, nil)
	_, err = rawDB.ExecContext(ctx, `INSERT INTO book_notes (user_id, book_hash, id, updated_at) VALUES ('u1', ?, 'n1', ?)`, hNoted, now)
	require.NoError(t, err)
	insertLegacyBook(hStatted, nil, nil, nil, nil, nil)
	_, err = rawDB.ExecContext(ctx, `INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at) VALUES ('u1', ?, 'T', 'A', ?)`, hStatted, now)
	require.NoError(t, err)
	insertLegacyBook(hTombstoned, new("旧书单"), nil, nil, &t1000, &t2500)
	insertLegacyBook("private-only", nil, nil, nil, nil, nil)

	require.NoError(t, rawDB.Close())

	// Open with store.Open to run 00004..00007 (SQL + Go NFKC backfill).
	st, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	defer st.Close()

	// 1. 00004 pruned only untouched library projection.
	rows, err := st.Q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: "u1", Since: 0, Lim: 100})
	require.NoError(t, err)
	var hashes []string
	for _, r := range rows {
		hashes = append(hashes, r.BookHash)
	}
	assert.NotContains(t, hashes, hUntouched)
	assert.ElementsMatch(t, []string{hShelved, hStatused, hProgressed, hConfigured, hNoted, hStatted, hTombstoned, "private-only"}, hashes)

	// 2. 00006 + 00007 created works with 'wk_'||hash and backfilled NFKC norm_title & norm_author.
	wUntouched, err := st.Q.GetWork(ctx, "wk_"+hUntouched)
	require.NoError(t, err)
	assert.Equal(t, "", wUntouched.NormTitle, "placeholder title must normalize to empty")
	assert.Equal(t, "", wUntouched.NormAuthor, "blacklisted author must normalize to empty")

	wShelved, err := st.Q.GetWork(ctx, "wk_"+hShelved)
	require.NoError(t, err)
	assert.Equal(t, hShelved, wShelved.PrimaryHash)
	assert.Equal(t, "dune上", wShelved.NormTitle, "NFKC + preserve volume suffix")
	assert.Equal(t, "弗兰克赫伯特", wShelved.NormAuthor, "strip nationality prefix when body follows")
	assert.Equal(t, hShelved+"-cov1.png", wShelved.CoverFile)

	wStatused, err := st.Q.GetWork(ctx, "wk_"+hStatused)
	require.NoError(t, err)
	assert.Equal(t, "庆余年", wStatused.NormTitle)
	assert.Equal(t, "猫腻", wStatused.NormAuthor, "must NOT strip sole bracketed author 【猫腻】")

	wProgressed, err := st.Q.GetWork(ctx, "wk_"+hProgressed)
	require.NoError(t, err)
	assert.Equal(t, "忘语", wProgressed.NormAuthor, "must NOT strip sole bracketed author [忘语]")

	// 3. scrape_jobs migrated to work_id.
	sj, err := st.Q.GetScrapeJob(ctx, "wk_"+hShelved)
	require.NoError(t, err)
	assert.Equal(t, "pending", sj.Status)

	// 4. user_work_states exists iff live library books row exists, with normalized shelf & config reading clock.
	_, err = st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: "u1", WorkID: "wk_" + hUntouched})
	assert.True(t, store.IsNotFound(err))
	_, err = st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: "u1", WorkID: "wk_" + hTombstoned})
	assert.True(t, store.IsNotFound(err))

	uwsShelved, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: "u1", WorkID: "wk_" + hShelved})
	require.NoError(t, err)
	assert.Equal(t, "小说/科幻", uwsShelved.GroupName, "00007 normalizes legacy shelf path")

	uwsCfg, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: "u1", WorkID: "wk_" + hConfigured})
	require.NoError(t, err)
	assert.Equal(t, "", uwsCfg.GroupName, "'/' normalized to empty")
	require.NotNil(t, uwsCfg.Progress)
	assert.Equal(t, "[25,100]", *uwsCfg.Progress)
	require.NotNil(t, uwsCfg.ProgressBookHash)
	assert.Equal(t, hConfigured, *uwsCfg.ProgressBookHash)
	require.NotNil(t, uwsCfg.LastReadAt)
	assert.Equal(t, t2500, *uwsCfg.LastReadAt, "book_configs.updated_at takes precedence for reading clock")
}

func TestNormWorkHelpers(t *testing.T) {
	assert.Equal(t, "猫腻", store.NormWorkAuthor("【猫腻】"))
	assert.Equal(t, "猫腻", store.NormWorkAuthor("【猫腻】 著"))
	assert.Equal(t, "忘语", store.NormWorkAuthor("[忘语]"))
	assert.Equal(t, "鲁迅", store.NormWorkAuthor("（鲁迅）"))
	assert.Equal(t, "刘慈欣", store.NormWorkAuthor("[中] 刘慈欣"))
	assert.Equal(t, "艾萨克阿西莫夫", store.NormWorkAuthor("（美）艾萨克·阿西莫夫"))
	assert.Equal(t, "", store.NormWorkAuthor("佚名"))
	assert.Equal(t, "", store.NormWorkAuthor("Unknown Author"))
	assert.Equal(t, "threebody1", store.NormWorkTitle("Ｔｈｒｅｅ－Ｂｏｄｙ ①"))
	assert.Equal(t, "平凡的世界上", store.NormWorkTitle("平凡的世界（上）"))
	assert.Equal(t, "平凡的世界下", store.NormWorkTitle("平凡的世界（下）"))
	assert.Equal(t, "", store.NormWorkTitle("新建文本文档"))
	assert.Equal(t, "小说/科幻", store.NormalizeShelf(" /小说 // 科幻 / "))
}

func TestMigration00006StrictProgressAndDownRollbackSafety(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rollback.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer rawDB.Close()

	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)

	// Migrate up to 00005 (just before 00006_works).
	_, err = prov.UpTo(ctx, 5)
	require.NoError(t, err)

	now := time.Now().UnixMilli()
	_, err = rawDB.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, updated_at) VALUES ('u1', 'u1', 'x', ?, ?)`, now, now)
	require.NoError(t, err)

	hDirtyB := strings.Repeat("a", 32)
	hNewerC := strings.Repeat("b", 32)
	for _, h := range []string{hDirtyB, hNewerC} {
		_, err = rawDB.ExecContext(ctx, `INSERT INTO library_books (
			hash, format, size, file_name, original_filename, filename_md5,
			title, authors, tags, work_type, cover_file, cover_hash, locked_fields, created_at, updated_at
		) VALUES (?, 'EPUB', 10, ? || '.epub', ? || '.epub', ?, 'Dune', '["Herbert"]', '[]', 'published', '', '', '[]', ?, ?)`,
			h, h, h, h, now, now)
		require.NoError(t, err)
	}
	_, err = rawDB.ExecContext(ctx, `INSERT INTO scrape_jobs (hash, status, attempts, next_run_at, last_error, updated_at) VALUES (?, 'pending', 2, ?, '', ?)`, hDirtyB, now, now)
	require.NoError(t, err)

	// Case 1: b.progress is malformed `["abc","10x"]` (SQLite CAST('10x' AS REAL) would be 10.0!), c.progress is valid `[30,100]`.
	_, err = rawDB.ExecContext(ctx, `INSERT INTO books (user_id, book_hash, format, title, author, progress, updated_at, synced_at) VALUES ('u1', ?, 'EPUB', 'Dune', 'Herbert', '["abc","10x"]', 5000, ?)`, hDirtyB, now)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `INSERT INTO book_configs (user_id, book_hash, progress, updated_at) VALUES ('u1', ?, '[30,100]', 2000)`, hDirtyB)
	require.NoError(t, err)

	// Case 2: b.progress is older `[10,100]@1000`, c.progress is newer `[80,100]@2500`.
	_, err = rawDB.ExecContext(ctx, `INSERT INTO books (user_id, book_hash, format, title, author, progress, updated_at, synced_at) VALUES ('u1', ?, 'EPUB', 'Dune', 'Herbert', '[10,100]', 1000, ?)`, hNewerC, now)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `INSERT INTO book_configs (user_id, book_hash, progress, updated_at) VALUES ('u1', ?, '[80,100]', 2500)`, hNewerC)
	require.NoError(t, err)

	// Upgrade to v7.
	_, err = prov.UpTo(ctx, 7)
	require.NoError(t, err)

	var prog1, prog2 string
	var readAt1, readAt2 int64
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT progress, last_read_at FROM user_work_states WHERE user_id = 'u1' AND work_id = ?`, "wk_"+hDirtyB).Scan(&prog1, &readAt1))
	assert.Equal(t, "[30,100]", prog1, "malformed b.progress must not swallow valid c.progress")
	assert.Equal(t, int64(2000), readAt1)

	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT progress, last_read_at FROM user_work_states WHERE user_id = 'u1' AND work_id = ?`, "wk_"+hNewerC).Scan(&prog2, &readAt2))
	assert.Equal(t, "[80,100]", prog2, "newer c.progress must beat older b.progress")
	assert.Equal(t, int64(2500), readAt2)

	// 1:1 unmerged DownTo(5) must cleanly restore pre-00006 schema (including scrape_jobs) and allow re-upgrading to v7!
	_, err = prov.DownTo(ctx, 5)
	require.NoError(t, err)
	ver, err := prov.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(5), ver)

	var legacyTitle, sjStatus string
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT title FROM library_books WHERE hash = ?`, hDirtyB).Scan(&legacyTitle))
	assert.Equal(t, "Dune", legacyTitle)
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT status FROM scrape_jobs WHERE hash = ?`, hDirtyB).Scan(&sjStatus))
	assert.Equal(t, "pending", sjStatus)

	// Re-upgrade back to v7!
	_, err = prov.UpTo(ctx, 7)
	require.NoError(t, err)
	ver, err = prov.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(7), ver)

	// Now merge hNewerC into wk_<hDirtyB> so a multi-file work exists: DownTo(5) must step down v7->v6 and ABORT v6->v5
	// cleanly inside Tx without corrupting goose_db_version or dropping works!
	_, err = rawDB.ExecContext(ctx, `UPDATE library_books SET work_id = ? WHERE hash = ?`, "wk_"+hDirtyB, hNewerC)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `DELETE FROM works WHERE id = ?`, "wk_"+hNewerC)
	require.NoError(t, err)

	_, err = prov.DownTo(ctx, 5)
	require.Error(t, err, "downgrading 00006 with multi-file works must abort")
	ver, err = prov.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(6), ver, "goose_db_version must stay at 6 when 00006 Down aborts")
	var workCount int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE id = ?`, "wk_"+hDirtyB).Scan(&workCount))
	assert.Equal(t, 1, workCount, "aborted 00006 Down must leave works table intact")
}

func TestMigration00008ProviderConfigsUpDownAndQueries(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prov.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)

	_, err = prov.UpTo(ctx, 7)
	require.NoError(t, err)

	now := time.Now().UnixMilli()
	_, err = rawDB.ExecContext(ctx, `INSERT INTO provider_state (provider, paused_until, updated_at) VALUES ('openlibrary', ?, ?)`, now+60_000, now)
	require.NoError(t, err)

	// Upgrade to latest schema (00008..00017).
	_, err = prov.Up(ctx)
	require.NoError(t, err)
	ver, err := prov.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(27), ver)
	require.NoError(t, rawDB.Close())

	st, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	var jsl int64
	require.NoError(t, st.W.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&jsl))
	assert.Equal(t, int64(16777216), jsl)

	ps, err := st.Q.GetProviderState(ctx, "openlibrary")
	require.NoError(t, err)
	assert.Nil(t, ps.Enabled)
	assert.Nil(t, ps.Priority)
	assert.Nil(t, ps.RateLimit)
	assert.Equal(t, "{}", ps.SettingsJson)
	assert.Equal(t, "", ps.LastError)
	assert.Equal(t, now+60_000, ps.PausedUntil)

	en := int64(1)
	prio := int64(25)
	rl := 3.5
	require.NoError(t, st.WQ.UpsertProviderConfig(ctx, db.UpsertProviderConfigParams{
		Provider:     "openlibrary",
		Enabled:      &en,
		Priority:     &prio,
		RateLimit:    &rl,
		SettingsJson: `{"contact":"ops@example.com"}`,
		UpdatedAt:    now + 100,
	}))
	// SetProviderPausedUntil must NOT overwrite config columns.
	require.NoError(t, st.WQ.SetProviderPausedUntil(ctx, db.SetProviderPausedUntilParams{
		Provider:    "openlibrary",
		PausedUntil: now + 120_000,
		UpdatedAt:   now + 200,
	}))
	require.NoError(t, st.WQ.SetProviderLastError(ctx, db.SetProviderLastErrorParams{
		Provider:  "openlibrary",
		LastError: "HTTP 429",
		UpdatedAt: now + 300,
	}))
	ps, err = st.Q.GetProviderState(ctx, "openlibrary")
	require.NoError(t, err)
	require.NotNil(t, ps.Enabled)
	assert.Equal(t, int64(1), *ps.Enabled)
	require.NotNil(t, ps.Priority)
	assert.Equal(t, int64(25), *ps.Priority)
	require.NotNil(t, ps.RateLimit)
	assert.InDelta(t, 3.5, *ps.RateLimit, 1e-9)
	assert.Equal(t, `{"contact":"ops@example.com"}`, ps.SettingsJson)
	assert.Equal(t, "HTTP 429", ps.LastError)
	assert.Equal(t, now+120_000, ps.PausedUntil)

	// UpdateProviderPriority inserts or updates only priority.
	p2 := int64(10)
	require.NoError(t, st.WQ.UpdateProviderPriority(ctx, db.UpdateProviderPriorityParams{
		Provider:  "googlebooks",
		Priority:  &p2,
		UpdatedAt: now + 400,
	}))
	all, err := st.Q.ListProviderStates(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "googlebooks", all[0].Provider)
	assert.Equal(t, "openlibrary", all[1].Provider)

	// ClearProviderPause clears paused_until and last_error while keeping config.
	require.NoError(t, st.WQ.ClearProviderPause(ctx, db.ClearProviderPauseParams{
		UpdatedAt: now + 500,
		Provider:  "openlibrary",
	}))
	ps, err = st.Q.GetProviderState(ctx, "openlibrary")
	require.NoError(t, err)
	assert.Equal(t, int64(0), ps.PausedUntil)
	assert.Equal(t, "", ps.LastError)
	require.NotNil(t, ps.Enabled)
	assert.Equal(t, int64(1), *ps.Enabled)
	require.NoError(t, st.Close())

	// DownTo(7) cleanly drops new columns while preserving legacy rows, and Up restores v8.
	rawDB2, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer rawDB2.Close()
	prov2, err := store.NewMigrationProvider(rawDB2)
	require.NoError(t, err)
	_, err = prov2.DownTo(ctx, 7)
	require.NoError(t, err)
	ver, err = prov2.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(7), ver)

	var paused int64
	require.NoError(t, rawDB2.QueryRowContext(ctx, `SELECT paused_until FROM provider_state WHERE provider = 'googlebooks'`).Scan(&paused))
	assert.Equal(t, int64(0), paused)

	_, err = prov2.Up(ctx)
	require.NoError(t, err)
	ver, err = prov2.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(27), ver)

	// DownTo(18) cleanly restores idx_legado_sources_order and drops 00019 column/indexes, then Up restores 19.
	_, err = prov2.DownTo(ctx, 18)
	require.NoError(t, err)
	ver, err = prov2.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(18), ver)

	var oldOrderIdx int
	require.NoError(t, rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = 'idx_legado_sources_order'`).Scan(&oldOrderIdx))
	assert.Equal(t, 1, oldOrderIdx)

	_, err = prov2.Up(ctx)
	require.NoError(t, err)
	ver, err = prov2.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(27), ver)
}

func TestStoreQueryReadCacheAndClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "qread.db"))
	require.NoError(t, err)

	// Verify both repeated hits and >256 unique SQL shapes succeed under concurrency.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 80 {
				q := `SELECT ` + strconv.Itoa((id*80+i)%300) + ` + ?`
				rows, err := st.QueryRead(ctx, q, 7)
				if err != nil {
					t.Errorf("QueryRead(%q): %v", q, err)
					return
				}
				var got int
				if rows.Next() {
					_ = rows.Scan(&got)
				}
				_ = rows.Close()
				if got != (id*80+i)%300+7 {
					t.Errorf("QueryRead(%q) = %d", q, got)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	require.NoError(t, st.Close())
	_, err = st.QueryRead(ctx, `SELECT 1`)
	require.Error(t, err, "QueryRead after Close must return error")
}

func TestStoreDataVersionAdvancesOnCommit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "dv.db"))
	require.NoError(t, err)
	defer st.Close()

	v1, err := st.DataVersion(ctx)
	require.NoError(t, err)
	if _, err := st.W.ExecContext(ctx, `INSERT INTO provider_state (provider, paused_until, updated_at) VALUES ('x', 0, 1)`); err != nil {
		t.Fatal(err)
	}
	v2, err := st.DataVersion(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, v1, v2, "commit through write pool must advance the version handle's data_version")

	v3, err := st.DataVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, v2, v3, "read-only version queries must not advance data_version")
}

func TestQueryReadConcurrentCloseNoRace(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "race-close.db"))
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 40 {
				rows, err := st.QueryRead(ctx, `SELECT `+strconv.Itoa(id*40+i)+` + ?`, 1)
				if err == nil {
					if rows.Next() {
						var v int
						_ = rows.Scan(&v)
					}
					_ = rows.Close()
				}
			}
		}(g)
	}
	time.Sleep(2 * time.Millisecond)
	require.NoError(t, st.Close())
	wg.Wait()
	_, err = st.QueryRead(ctx, `SELECT 1`)
	require.Error(t, err)
}
