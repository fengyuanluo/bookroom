package library

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

// pattern is P(n) of the kosync-conformance golden vectors: byte i is (i*31 + i>>8) mod 256.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i>>8)
	}
	return b
}

// sparse is the 1 GiB + 1 KiB vector file: zeros except the 16-digit decimal offset at each sample offset.
type sparse struct{}

const sparseSize = 1<<30 + 1024

func (sparse) ReadAt(p []byte, off int64) (int, error) {
	clear(p)
	for i := -1; i <= 10; i++ {
		var o int64
		if i >= 0 {
			o = 1024 << (2 * i)
		}
		label := []byte(padOffset(o))
		for j := range label {
			if pos := o + int64(j) - off; pos >= 0 && pos < int64(len(p)) {
				p[pos] = label[j]
			}
		}
	}
	if off+int64(len(p)) > sparseSize {
		return int(sparseSize - off), io.EOF
	}
	return len(p), nil
}

func padOffset(o int64) string {
	s := []byte("0000000000000000")
	for i := len(s) - 1; o > 0; i-- {
		s[i] = byte('0' + o%10)
		o /= 10
	}
	return string(s)
}

func TestPartialMD5GoldenVectors(t *testing.T) {
	for _, tc := range []struct {
		size int
		want string
	}{
		{500, "21f0df72cce9bc7da8dae2512ee5feed"},
		{1024, "f4cd1641040a17288bb6104d9e66bdb5"},
		{1025, "170a888db01c00d8fc3e5d8d84de5838"},
		{2048, "d0e59a0c7b893c3b8d6a9bddbd64e631"},
		{3000, "d0e59a0c7b893c3b8d6a9bddbd64e631"},
		{200000, "1784b150454ef4cf6780ceb94af0386f"},
		{1050000, "0fca5c751677ecbc2dcfe80ea75ace32"},
	} {
		got, err := PartialMD5(bytes.NewReader(pattern(tc.size)), int64(tc.size))
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, "P(%d)", tc.size)
	}
	got, err := PartialMD5(sparse{}, sparseSize)
	require.NoError(t, err)
	assert.Equal(t, "266ff27c24919f4cec96f90f9b3231ca", got, "all twelve samples")
}

func TestNormalizeISBN(t *testing.T) {
	for in, want := range map[string]string{
		"978-7-5366-9293-0": "9787536692930",
		"7536692935":        "9787536692930",
		"0-306-40615-2":     "9780306406157",
		"080442957X":        "9780804429573",
	} {
		got, ok := NormalizeISBN(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"", "9787536692931", "123", "isbn9787536692930", "1234567890123"} {
		_, ok := NormalizeISBN(bad)
		assert.False(t, ok, bad)
	}
}

func TestFilenameMetadata(t *testing.T) {
	for _, tc := range []struct{ in, title, author string }{
		{"《三体》刘慈欣.txt", "三体", "刘慈欣"},
		{"《三体》作者：刘慈欣.txt", "三体", "刘慈欣"},
		{"《凡人修仙传》[忘语].txt", "凡人修仙传", "忘语"},
		{"《诡秘之主》 - 爱潜水的乌贼.txt", "诡秘之主", "爱潜水的乌贼"},
		{"【书名】1-129 作者：起落.txt", "【书名】1-129 作者：起落", "起落"},
		{"/inbox/plain-name.txt", "plain-name", ""},
	} {
		title, author := FilenameMetadata(tc.in)
		assert.Equal(t, tc.title, title, tc.in)
		assert.Equal(t, tc.author, author, tc.in)
	}
}

func TestParseEPUB(t *testing.T) {
	p := testutil.WriteEPUB(t, t.TempDir(), "b.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", ISBN: "978-7-5366-9293-0", Series: "地球往事", SeriesIndex: "1",
		Language: "zh", Description: "<p>Line one</p><p>Line &amp; two</p>", Subjects: []string{"科幻", "科幻"}, Cover: true,
	})
	m := Parse(context.Background(), p, EPUB, "b.epub")
	assert.Equal(t, "三体", m.Title)
	assert.Equal(t, []string{"刘慈欣"}, m.Authors)
	assert.Equal(t, "9787536692930", m.ISBN)
	assert.Equal(t, "地球往事", m.Series)
	require.NotNil(t, m.SeriesIndex)
	assert.InDelta(t, 1.0, *m.SeriesIndex, 0)
	assert.Equal(t, "Line one\nLine & two", m.Description)
	assert.Equal(t, []string{"科幻"}, m.Tags)
	assert.Equal(t, "png", m.CoverExt)
	assert.NotEmpty(t, m.Cover)
}

func TestParseFallsBackToFilename(t *testing.T) {
	p := testutil.WriteFile(t, t.TempDir(), "x.epub", []byte("not a zip"))
	m := Parse(context.Background(), p, EPUB, "《斗破苍穹》天蚕土豆.epub")
	assert.Equal(t, "斗破苍穹", m.Title)
	assert.Equal(t, []string{"天蚕土豆"}, m.Authors)
}

func TestParseCBZ(t *testing.T) {
	p := testutil.WriteCBZ(t, t.TempDir(), "c.cbz", []string{"p10.png", "p2.png", "p1.png", "__MACOSX/._p1.png"},
		`<ComicInfo><Series>Saga</Series><Number>3</Number><Writer>Brian K. Vaughan</Writer><Year>2014</Year><Month>3</Month></ComicInfo>`)
	m := Parse(context.Background(), p, CBZ, "c.cbz")
	assert.Equal(t, "Saga 3", m.Title)
	assert.Equal(t, "Saga", m.Series)
	assert.Equal(t, []string{"Brian K. Vaughan"}, m.Authors)
	assert.Equal(t, "2014-03", m.Published)
	require.NotNil(t, m.PageCount)
	assert.Equal(t, 3, *m.PageCount)
	assert.Equal(t, "png", m.CoverExt)
}

func TestNaturalOrder(t *testing.T) {
	assert.True(t, naturalLess("page2.jpg", "page10.jpg"))
	assert.True(t, naturalLess("a/001.png", "a/02.png"))
	assert.False(t, naturalLess("b.png", "a.png"))
}

func TestNormalizeShelfAndGroupID(t *testing.T) {
	assert.Equal(t, "小说/仙侠", NormalizeShelf(" 小说// 仙侠 /"))
	assert.Equal(t, md5Hex("小说/仙侠")[:7], GroupID("小说/仙侠"))
}

func TestParseEPUBEncodedAndFragmentCoverHref(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, body []byte) {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(body)
		require.NoError(t, err)
	}
	add("mimetype", []byte("application/epub+zip"))
	add("META-INF/container.xml", []byte(`<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles>
</container>`))
	add("OEBPS/content.opf", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0">
  <metadata><dc:title>Encoded Cover</dc:title></metadata>
  <manifest>
    <item id="cover" href="images/%E5%B0%81%E9%9D%A2%20page.png#top" media-type="image/png" properties="cover-image"/>
  </manifest>
</package>`))
	add("OEBPS/images/封面 page.png", testutil.PNG(t))
	require.NoError(t, zw.Close())

	p := testutil.WriteFile(t, t.TempDir(), "enc.epub", buf.Bytes())
	m := Parse(context.Background(), p, EPUB, "enc.epub")
	assert.Equal(t, "Encoded Cover", m.Title)
	assert.Equal(t, "png", m.CoverExt)
	assert.NotEmpty(t, m.Cover)
}

func openTestLib(t *testing.T) (*Service, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "lib.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	svc, err := New(st, dir, 64<<20, false)
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u1", Username: "admin", PasswordHash: "x", IsAdmin: 1, CreatedAt: now, UpdatedAt: now,
	}))
	return svc, st, "u1"
}

func TestPropagatePreservesUserCoverOnNonCoverEdit(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	p := testutil.WriteEPUB(t, t.TempDir(), "nocov.epub", testutil.EPUB{Title: "Original", Author: "A"})
	b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid, Shelf: "Reading"})
	require.NoError(t, err)

	// User customizes cover on their Readest row while library still has no cover.
	row, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: b.Hash})
	require.NoError(t, err)
	customHash, customAt := "usercustomcover", int64(5000)
	row.CoverHash, row.CoverUpdatedAt = &customHash, &customAt
	require.NoError(t, st.WQ.UpsertBook(ctx, db.UpsertBookParams{
		UserID: row.UserID, BookHash: row.BookHash, Format: row.Format, Title: row.Title, Author: row.Author,
		CoverHash: row.CoverHash, CoverUpdatedAt: row.CoverUpdatedAt, SyncedAt: row.SyncedAt,
	}))

	// Non-cover metadata edit must not clear the user's cover_hash or touch cover_updated_at.
	_, err = svc.UpdateMetadata(ctx, uid, b.Hash, model.BookMetadataPatch{Title: new("Renamed")})
	require.NoError(t, err)
	after, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: b.Hash})
	require.NoError(t, err)
	assert.Equal(t, "Renamed", after.Title)
	require.NotNil(t, after.CoverHash)
	assert.Equal(t, customHash, *after.CoverHash)
	require.NotNil(t, after.CoverUpdatedAt)
	assert.Equal(t, customAt, *after.CoverUpdatedAt)

	// Adopting a library cover SHOULD propagate cover_hash and cover_updated_at.
	taken, err := svc.SetCoverIfMissing(ctx, b.Hash, testutil.PNG(t))
	require.NoError(t, err)
	assert.True(t, taken)
	withCov, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: b.Hash})
	require.NoError(t, err)
	require.NotNil(t, withCov.CoverHash)
	assert.NotEqual(t, customHash, *withCov.CoverHash)
	firstCoverAt := *withCov.CoverUpdatedAt

	// Subsequent non-cover edit must NOT advance cover_updated_at.
	time.Sleep(5 * time.Millisecond)
	_, err = svc.UpdateMetadata(ctx, uid, b.Hash, model.BookMetadataPatch{Description: new("New desc")})
	require.NoError(t, err)
	after2, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: b.Hash})
	require.NoError(t, err)
	assert.Equal(t, firstCoverAt, *after2.CoverUpdatedAt)
}

func TestApplyReadestEditSeriesIndexAndPartialMetadata(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	p := testutil.WriteEPUB(t, t.TempDir(), "s.epub", testutil.EPUB{
		Title: "Dune", Author: "Frank Herbert", Description: "Keep me", Series: "Dune", SeriesIndex: "1",
	})
	b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	_, err = svc.UpdateMetadata(ctx, uid, b.Hash, model.BookMetadataPatch{Publisher: new("Chilton")})
	require.NoError(t, err)

	// Partial metadata edit carrying only seriesIndex must update & lock seriesIndex without erasing description/publisher.
	err = st.Tx(ctx, func(q *db.Queries) error {
		return ApplyReadestEdit(ctx, q, b.Hash, uid, ReadestEdit{
			Title:    "Dune",
			Author:   "Frank Herbert",
			Metadata: json.RawMessage(`{"seriesIndex": 2.5}`),
		}, time.Now().UnixMilli())
	})
	require.NoError(t, err)

	got, err := svc.Get(ctx, uid, b.Hash)
	require.NoError(t, err)
	require.NotNil(t, got.SeriesIndex)
	assert.InDelta(t, 2.5, *got.SeriesIndex, 0)
	assert.Contains(t, got.LockedFields, string(model.MetadataFieldSeriesIndex))
	require.NotNil(t, got.Description)
	assert.Equal(t, "Keep me", *got.Description, "omitted description key must not be cleared")
	require.NotNil(t, got.Publisher)
	assert.Equal(t, "Chilton", *got.Publisher, "omitted publisher key must not be cleared")
}

func TestConcurrentUpdateMetadataAndReadestEditNoLostUpdates(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	p := testutil.WriteEPUB(t, t.TempDir(), "race.epub", testutil.EPUB{Title: "Start", Author: "A"})
	b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid})
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := svc.UpdateMetadata(ctx, uid, b.Hash, model.BookMetadataPatch{Title: new("TitleFromAPI")})
		assert.NoError(t, err)
	}()
	go func() {
		defer wg.Done()
		err := st.Tx(ctx, func(q *db.Queries) error {
			return ApplyReadestEdit(ctx, q, b.Hash, uid, ReadestEdit{
				Tags:     []string{"tag-from-readest"},
				Metadata: json.RawMessage(`{"publisher":"PubFromReadest"}`),
			}, time.Now().UnixMilli())
		})
		assert.NoError(t, err)
	}()
	wg.Wait()

	got, err := svc.Get(ctx, uid, b.Hash)
	require.NoError(t, err)
	assert.Equal(t, "TitleFromAPI", got.Title)
	assert.Equal(t, []string{"tag-from-readest"}, got.Tags)
	require.NotNil(t, got.Publisher)
	assert.Equal(t, "PubFromReadest", *got.Publisher)
	assert.Contains(t, got.LockedFields, string(model.MetadataFieldTitle))
	assert.Contains(t, got.LockedFields, string(model.MetadataFieldTags))
	assert.Contains(t, got.LockedFields, string(model.MetadataFieldPublisher))
}

func TestShelvesIgnoreBlankAndRenameUnnormalized(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()
	var hashes []string
	for i, salt := range []string{"a", "b", "c", "d"} {
		p := testutil.WriteEPUB(t, dir, fmt.Sprintf("%d.epub", i), testutil.EPUB{Title: "T" + salt, Author: "A", Salt: salt})
		b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid, Shelf: "Init"})
		require.NoError(t, err)
		hashes = append(hashes, b.Hash)
	}
	now := time.Now().UnixMilli()
	// Simulate unnormalized group_names written via Readest sync (which runs SyncWorkStateTx).
	rawGroups := []string{"/", "   ", " 小说 / 玄幻 ", "小说//仙侠"}
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i, raw := range rawGroups {
			_, err := q.SetBookGroup(ctx, db.SetBookGroupParams{
				GroupID: new(GroupID(raw)), GroupName: new(raw), Clock: &now, SyncedAt: now, UserID: uid, BookHash: hashes[i],
			})
			require.NoError(t, err)
			lb, err := q.GetLibraryBook(ctx, hashes[i])
			require.NoError(t, err)
			require.NoError(t, SyncWorkStateTx(ctx, q, uid, lb.WorkID, now))
		}
		return nil
	}))

	shelves, err := svc.Shelves(ctx, uid)
	require.NoError(t, err)
	for _, s := range shelves {
		assert.NotEmpty(t, s.Path, "must never emit empty ghost shelf")
	}
	assert.Equal(t, 3, len(shelves)) // 小说, 小说/仙侠, 小说/玄幻

	moved, err := svc.RenameShelf(ctx, uid, "小说", "网文")
	require.NoError(t, err)
	assert.Equal(t, 2, moved, "both unnormalized sub-shelves must be moved")

	b2, err := svc.Get(ctx, uid, hashes[2])
	require.NoError(t, err)
	require.NotNil(t, b2.State.Shelf)
	assert.Equal(t, "网文/玄幻", *b2.State.Shelf)
	b3, err := svc.Get(ctx, uid, hashes[3])
	require.NoError(t, err)
	require.NotNil(t, b3.State.Shelf)
	assert.Equal(t, "网文/仙侠", *b3.State.Shelf)
}

func TestShelfScopedIngestAndSetStateRevive(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u2", Username: "bob", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))

	dir := t.TempDir()
	p1 := testutil.WriteEPUB(t, dir, "unshelved.epub", testutil.EPUB{Title: "Big Catalog Book", Author: "Author 1", Cover: true, Salt: "1"})
	b1, created, err := svc.IngestFile(ctx, p1, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, created)

	// Under ADR 0014, ingesting without a shelf must NOT project into any user's books table.
	u1Rows, err := st.Q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: uid, Since: 0, Lim: 100})
	require.NoError(t, err)
	assert.Empty(t, u1Rows)
	u2Rows, err := st.Q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: "u2", Since: 0, Lim: 100})
	require.NoError(t, err)
	assert.Empty(t, u2Rows)

	// Clearing shelf/status on an unshelved book must not materialize a blank books row.
	empty := ""
	_, err = svc.SetState(ctx, uid, b1.Hash, &empty, true, nil, false)
	require.NoError(t, err)
	u1Rows, err = st.Q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: uid, Since: 0, Lim: 100})
	require.NoError(t, err)
	assert.Empty(t, u1Rows)

	// Ingesting with an explicit shelf creates a row only for AddedBy, not other users.
	p2 := testutil.WriteEPUB(t, dir, "shelved.epub", testutil.EPUB{Title: "Shelved Book", Author: "Author 2", Salt: "2"})
	b2, _, err := svc.IngestFile(ctx, p2, IngestOptions{AddedBy: uid, Shelf: "小说/科幻"})
	require.NoError(t, err)
	require.NotNil(t, b2.State.Shelf)
	assert.Equal(t, "小说/科幻", *b2.State.Shelf)
	u2Rows, err = st.Q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: "u2", Since: 0, Lim: 100})
	require.NoError(t, err)
	assert.Empty(t, u2Rows)

	// Setting shelf & status materializes b1 for bob with library cover & metadata.
	shelf := "必读"
	status := "abandoned"
	got, err := svc.SetState(ctx, "u2", b1.Hash, &shelf, true, &status, true)
	require.NoError(t, err)
	require.NotNil(t, got.State.Shelf)
	assert.Equal(t, "必读", *got.State.Shelf)
	require.NotNil(t, got.State.ReadingStatus)
	assert.Equal(t, model.ReadingStatus("abandoned"), *got.State.ReadingStatus)

	// Tombstone bob's books row (as Readest delete does, followed by SyncWorkStateTx): b1 must stay searchable in List with empty state.
	delAt := time.Now().UnixMilli() + 50
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		existing, err := q.GetBook(ctx, db.GetBookParams{UserID: "u2", BookHash: b1.Hash})
		require.NoError(t, err)
		existing.DeletedAt = &delAt
		existing.UpdatedAt = &delAt
		existing.SyncedAt = delAt
		require.NoError(t, q.UpsertBook(ctx, ToUpsertBookParams(&existing)))
		return SyncWorkStateTx(ctx, q, "u2", *b1.WorkId, delAt)
	}))

	page, err := svc.List(ctx, "u2", ListQuery{Q: "Big Catalog"})
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Nil(t, page.Items[0].State.Shelf)
	assert.Nil(t, page.Items[0].State.ReadingStatus)

	// Clearing state on a tombstoned row stays tombstoned.
	_, err = svc.SetState(ctx, "u2", b1.Hash, nil, true, nil, false)
	require.NoError(t, err)
	stillDead, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: "u2", BookHash: b1.Hash})
	require.NoError(t, err)
	assert.NotNil(t, stillDead.DeletedAt)

	// Updating shared metadata while tombstoned, then reviving via SetState refreshes metadata and clears stale status.
	_, err = svc.UpdateMetadata(ctx, uid, b1.Hash, model.BookMetadataPatch{Title: new("Big Catalog Book v2")})
	require.NoError(t, err)
	newShelf := "重读"
	revived, err := svc.SetState(ctx, "u2", b1.Hash, &newShelf, true, nil, false)
	require.NoError(t, err)
	assert.Equal(t, "Big Catalog Book v2", revived.Title)
	require.NotNil(t, revived.State.Shelf)
	assert.Equal(t, "重读", *revived.State.Shelf)
	assert.Nil(t, revived.State.ReadingStatus, "stale pre-delete readingStatus must be cleared on revive")

	rowAfter, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: "u2", BookHash: b1.Hash})
	require.NoError(t, err)
	assert.Nil(t, rowAfter.DeletedAt)
	require.NotNil(t, rowAfter.UpdatedAt)
	assert.Greater(t, *rowAfter.UpdatedAt, delAt, "revive must outrank tombstone clock on peers")
	assert.Equal(t, "Big Catalog Book v2", rowAfter.Title)
	assert.NotNil(t, rowAfter.CoverHash)
}

func TestSaveMetadataPreservesOldCoverOnTxFailure(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	p := testutil.WriteEPUB(t, t.TempDir(), "cov.epub", testutil.EPUB{Title: "C", Author: "A", Cover: true})
	b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid})
	require.NoError(t, err)

	origFile, _, err := svc.CoverFile(ctx, b.Hash)
	require.NoError(t, err)
	origBytes, err := os.ReadFile(origFile.Path)
	require.NoError(t, err)

	// Cancelled context makes Tx fail; old cover must stay intact and no .part file left behind.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.ApplyMetadata(cctx, b.Hash, &Metadata{Cover: []byte{0xFF, 0xD8, 0xFF, 0xE0}, CoverExt: "jpg"}, []model.MetadataField{model.MetadataFieldCover}, true, "test")
	require.Error(t, err)

	afterBytes, err := os.ReadFile(origFile.Path)
	require.NoError(t, err)
	assert.Equal(t, origBytes, afterBytes)
	workHex := strings.TrimPrefix(*b.WorkId, "wk_")
	_, statErr := os.Stat(filepath.Join(svc.coverDir, workHex[:2], workHex+".jpg.part"))
	assert.True(t, os.IsNotExist(statErr))
}

func TestValidateBookFileAndEnsureUserBook(t *testing.T) {
	dir := t.TempDir()
	// HTML disguised as EPUB or PDF must fail validation.
	htmlFile := testutil.WriteFile(t, dir, "fake.epub", []byte("  <!DOCTYPE HTML><html></html>"))
	require.Error(t, ValidateBookFile(htmlFile, EPUB))
	require.Error(t, ValidateBookFile(htmlFile, PDF))

	// Valid PDF header passes.
	goodPDF := testutil.WriteFile(t, dir, "good.pdf", []byte("%PDF-1.7\n%"))
	require.NoError(t, ValidateBookFile(goodPDF, PDF))

	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	p := testutil.WriteEPUB(t, dir, "ensure.epub", testutil.EPUB{Title: "Ensure", Author: "A"})
	b, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: uid})
	require.NoError(t, err)

	// Materialize with empty shelf, then set shelf/status, then ensure with empty shelf preserves existing state.
	b1, err := svc.EnsureUserBook(ctx, uid, b.Hash, "", "", true)
	require.NoError(t, err)
	assert.Nil(t, b1.State.Shelf)

	b2, err := svc.EnsureUserBook(ctx, uid, b.Hash, "Fiction", "reading", true)
	require.NoError(t, err)
	require.NotNil(t, b2.State.Shelf)
	assert.Equal(t, "Fiction", *b2.State.Shelf)
	require.NotNil(t, b2.State.ReadingStatus)
	assert.Equal(t, model.ReadingStatus("reading"), *b2.State.ReadingStatus)

	b3, err := svc.EnsureUserBook(ctx, uid, b.Hash, "", "", true)
	require.NoError(t, err)
	require.NotNil(t, b3.State.Shelf)
	assert.Equal(t, "Fiction", *b3.State.Shelf, "live row must preserve shelf when empty shelf passed")
	require.NotNil(t, b3.State.ReadingStatus)
	assert.Equal(t, model.ReadingStatus("reading"), *b3.State.ReadingStatus, "live row must preserve status")

	// Future tombstone clock is strictly beaten by EnsureUserBook revival.
	futureDel := time.Now().Add(time.Hour).UnixMilli()
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.TombstoneLibraryBook(ctx, db.TombstoneLibraryBookParams{Now: &futureDel, BookHash: b.Hash}); err != nil {
			return err
		}
		return SyncWorkStateTx(ctx, q, uid, *b.WorkId, futureDel)
	}))
	_, err = svc.EnsureUserBook(ctx, uid, b.Hash, "", "", true)
	require.NoError(t, err)
	row, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: b.Hash})
	require.NoError(t, err)
	assert.Nil(t, row.DeletedAt)
	require.NotNil(t, row.UpdatedAt)
	assert.Greater(t, *row.UpdatedAt, futureDel)

	// Concurrent Delete + EnsureUserBook under -race must serialize cleanly via s.lock(hash).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = svc.Delete(ctx, b.Hash)
	}()
	go func() {
		defer wg.Done()
		_, _ = svc.EnsureUserBook(ctx, uid, b.Hash, "X", "", true)
	}()
	wg.Wait()
}

func TestDeferScrapeWakeAndTXTValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db.sqlite"))
	require.NoError(t, err)
	defer st.Close()

	svc, err := New(st, t.TempDir(), 10<<20, true)
	require.NoError(t, err)

	wakes := 0
	svc.OnScrapeQueued = func() { wakes++ }

	dir := t.TempDir()
	_, created, err := svc.IngestReader(ctx, bytes.NewReader([]byte("第一章 开始")), "deferred.txt", IngestOptions{
		DeferScrapeWake: true,
	})
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, 0, wakes, "DeferScrapeWake must hold wake until WakeScrape()")

	svc.WakeScrape()
	assert.Equal(t, 1, wakes)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"empty.txt", nil},
		{"spaces.txt", []byte(" \n\t \u3000 ")},
		{"html.txt", []byte("\xef\xbb\xbf<!DOCTYPE html><html><body>err</body></html>")},
		{"cf.txt", []byte("<head><title>Just a moment...</title></head><body>cf_chl_opt</body>")},
	} {
		p := testutil.WriteFile(t, dir, tc.name, tc.body)
		err := ValidateBookFile(p, TXT)
		ae, ok := apperr.As(err)
		require.True(t, ok, tc.name)
		assert.Equal(t, 415, ae.Status, tc.name)
	}
}

func TestBuildExploreKindsLayoutAndDecode(t *testing.T) {
	var shelves []model.ShelfNode
	var tags []model.TagCount
	for i := range 15 {
		shelves = append(shelves, model.ShelfNode{Path: fmt.Sprintf("Shelf/%02d", i), TotalCount: 20 - i})
		tags = append(tags, model.TagCount{Name: fmt.Sprintf("Tag%02d", i), Count: 20 - i})
	}
	kinds := BuildExploreKinds(ExploreFacets{Shelves: shelves, Tags: tags})
	// Browse (1 section + 6 items) + Shelves (1 section + 12 top) + Tags (1 section + 12 top) = 33 items.
	require.Len(t, kinds, 33)

	rowSum := 0
	for _, k := range kinds {
		require.NotNil(t, k.Style)
		require.NotNil(t, k.Style.Span)
		span := *k.Style.Span
		assert.GreaterOrEqual(t, span, 1)
		assert.LessOrEqual(t, span, 6)
		if k.Type == model.ExploreKindTypeText {
			assert.Equal(t, 0, rowSum, "section header must start on a fresh row")
			assert.Equal(t, 6, span)
			continue
		}
		rowSum += span
		assert.LessOrEqual(t, rowSum, 6)
		if rowSum == 6 {
			rowSum = 0
		}
	}
	assert.Equal(t, 0, rowSum, "final flex row must pack evenly to 6 columns")

	var lq ListQuery
	require.NoError(t, DecodeExploreKindID("shelf:Shelf/00", &lq, false))
	require.NotNil(t, lq.Shelf)
	assert.Equal(t, "Shelf/00", *lq.Shelf)
	assert.True(t, lq.Recursive)

	require.NoError(t, DecodeExploreKindID("format:epub", &lq, false))
	assert.Equal(t, "EPUB", lq.Format)
	require.NoError(t, DecodeExploreKindID("workType:webnovel", &lq, false))
	assert.Equal(t, "webnovel", lq.WorkType)

	for _, bad := range []string{"nope", "sort:bogus", "status:bogus", "tag:", "format:docx", "workType:bogus"} {
		assert.Error(t, DecodeExploreKindID(bad, &ListQuery{}, false), bad)
	}
}
