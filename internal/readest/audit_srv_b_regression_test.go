package readest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

func TestAudit_S4_01_CompletePullTiePreservesEarlierRowsAndExplicitHardCapError(t *testing.T) {
	type row struct {
		ts  int64
		key string
	}
	tsOf := func(r row) int64 { return r.ts }
	keyOf := func(r row) string { return r.key }

	// Case 1: Earlier rows (ts=1000) + trailing tie group (ts=2000) exceeding maxPullTieExtra.
	// Earlier rows < limit, so fetchAll runs and MUST preserve rows[:cut] alongside all tie rows.
	rows := []row{{1000, "e1"}, {1000, "e2"}, {2000, "t1"}, {2000, "t2"}}
	extra := make([]row, 0, 5+maxPullTieExtra+1)
	for i := 0; i < 5+maxPullTieExtra+1; i++ {
		extra = append(extra, row{2000, fmt.Sprintf("t%d", i+1)})
	}
	out, err := completePullTie(rows, extra, 5, tsOf, keyOf, func() ([]row, error) {
		return extra, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2+len(extra), len(out))
	assert.Equal(t, "e1", out[0].key)
	assert.Equal(t, "e2", out[1].key)

	// Case 2: Tie group exceeding maxPullTieHardCap returns an explicit error instead of silently truncating.
	_, err = completePullTie(rows, extra, 5, tsOf, keyOf, func() ([]row, error) {
		huge := make([]row, maxPullTieHardCap+1)
		for i := range huge {
			huge[i] = row{2000, fmt.Sprintf("h%d", i)}
		}
		return huge, nil
	})
	assert.Error(t, err, "exceeding maxPullTieHardCap must return explicit error, not silently drop rows")
}

func TestAudit_S4_03_S3_10_CompositeNoteAndStatPageCursors(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	ts := int64(1700000000000)

	noteType := "highlight"
	cfiA := "/6/2"
	cfiB := "/6/4"
	for _, id := range []string{"n1", "n2", "n3"} {
		require.NoError(t, st.WQ.UpsertNote(ctx, db.UpsertNoteParams{
			UserID: user.ID, BookHash: "bookA", ID: id, Type: &noteType, Cfi: &cfiA,
			CreatedAt: &ts, UpdatedAt: &ts,
		}))
	}
	require.NoError(t, st.WQ.UpsertNote(ctx, db.UpsertNoteParams{
		UserID: user.ID, BookHash: "bookB", ID: "n4", Type: &noteType, Cfi: &cfiB,
		CreatedAt: &ts, UpdatedAt: &ts,
	}))

	// Full composite cursor ts|bookHash|id advances strictly past n1 without skipping n2/n3.
	p1, err := svc.Pull(ctx, user.ID, PullParams{Since: fmt.Sprintf("%d|bookA|n1", ts), Type: "notes"})
	require.NoError(t, err)
	gotNoteIDs := make([]string, 0, len(p1.Notes))
	for _, n := range p1.Notes {
		gotNoteIDs = append(gotNoteIDs, n.Id)
	}
	assert.Equal(t, []string{"n2", "n3", "n4"}, gotNoteIDs)

	// Legacy hash-only cursor ts|bookA remains compatible and does not drop bookA's notes.
	pLegacy, err := svc.Pull(ctx, user.ID, PullParams{Since: fmt.Sprintf("%d|bookA", ts), Type: "notes"})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(pLegacy.Notes), 3)

	// Same-ms stat_pages composite cursor ts|bookHash|page|start_time.
	for _, sp := range []struct {
		page  int64
		start int64
	}{{1, 100}, {1, 200}, {2, 100}} {
		require.NoError(t, st.WQ.UpsertStatPage(ctx, db.UpsertStatPageParams{
			UserID: user.ID, BookHash: "bookA", Page: sp.page, StartTime: sp.start,
			Duration: 10, UpdatedAt: ts,
		}))
	}
	pStats, err := svc.Pull(ctx, user.ID, PullParams{Since: fmt.Sprintf("%d|bookA|1|100", ts), Type: "stats"})
	require.NoError(t, err)
	require.Len(t, pStats.StatPages, 2)
	assert.Equal(t, float64(1), pStats.StatPages[0].Page)
	assert.Equal(t, float64(200), pStats.StatPages[0].StartTime)
	assert.Equal(t, float64(2), pStats.StatPages[1].Page)
}

func TestAudit_S4_04_ParseTTSPacksLinearAndCapped(t *testing.T) {
	names := make([]string, 0, 30000)
	for i := range 30000 {
		names = append(names, fmt.Sprintf("pack-%05d", i%15000))
	}
	rawBytes, err := json.Marshal(map[string][]string{"dest1": names})
	require.NoError(t, err)
	rawStr := string(rawBytes)

	start := time.Now()
	parsed := parseTTSPacks(&rawStr)
	elapsed := time.Since(start)
	require.Contains(t, parsed, "dest1")
	assert.LessOrEqual(t, len(parsed["dest1"]), maxTTSPackNamesPerDest)
	assert.Less(t, elapsed, 2*time.Second, "parseTTSPacks must run in O(N) time, took %v", elapsed)
}

func TestAudit_S4_05_S3_11_S4_18_ReplicasBoundedPullAndValidation(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	rep := NewReplicas(st)

	// S4-18: malformed since HLC rejected.
	badSince := "not-an-hlc"
	_, err := rep.Pull(ctx, user.ID, "bookshelf", &badSince)
	assert.Error(t, err)

	// S4-18: empty replica_id and negative/non-integer byteSize rejected.
	hlc := fmt.Sprintf("%013x-00000000-dev1", time.Now().UnixMilli())
	fields := json.RawMessage(fmt.Sprintf(`{"title":{"v":"x","ts":%q}}`, hlc))
	_, err = rep.Push(ctx, user.ID, []model.ReplicaRow{{
		Kind: "bookshelf", ReplicaId: "", SchemaVersion: 1, FieldsJsonb: fields, UpdatedAtTs: hlc,
	}})
	assert.Error(t, err)

	badManifest := json.RawMessage(`{"schemaVersion":1,"files":[{"filename":"a.epub","byteSize":-1,"partialMd5":"0123456789abcdef0123456789abcdef"}]}`)
	_, err = rep.Push(ctx, user.ID, []model.ReplicaRow{{
		Kind: "bookshelf", ReplicaId: "r-neg", SchemaVersion: 1, FieldsJsonb: fields, ManifestJsonb: badManifest, UpdatedAtTs: hlc,
	}})
	assert.Error(t, err)

	// S4-05 / S3-11: large same-HLC tie group respects cumulative byte budget and resumes via composite cursor.
	bigPad := strings.Repeat("x", 32<<10)
	bigFields := fmt.Sprintf(`{"title":{"v":%q,"ts":%q}}`, bigPad, hlc)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 600; i++ {
			if err := q.UpsertReplica(ctx, db.UpsertReplicaParams{
				UserID: user.ID, Kind: "bookshelf", ReplicaID: fmt.Sprintf("rep-%04d", i),
				SchemaVersion: 1, FieldsJsonb: bigFields, UpdatedAtTs: hlc,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	page1, err := rep.Pull(ctx, user.ID, "bookshelf", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, page1)
	assert.Less(t, len(page1), 600, "cumulative byte budget must cap oversized same-HLC pull")

	// Continue via composite cursor <hlc>|<last_replica_id> until all 600 are retrieved without duplicates.
	seen := make(map[string]bool, 600)
	for _, r := range page1 {
		seen[r.ReplicaId] = true
	}
	lastID := page1[len(page1)-1].ReplicaId
	for len(seen) < 600 {
		cur := hlc + "|" + lastID
		next, perr := rep.Pull(ctx, user.ID, "bookshelf", &cur)
		require.NoError(t, perr)
		require.NotEmpty(t, next)
		for _, r := range next {
			assert.False(t, seen[r.ReplicaId], "composite cursor must not repeat replica_id %s", r.ReplicaId)
			seen[r.ReplicaId] = true
		}
		lastID = next[len(next)-1].ReplicaId
	}
	assert.Len(t, seen, 600)
}

func TestAudit_S4_07_S4_12_S4_13_StorageOverflowSingleUseSlotsPruneAndAtomicReplace(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	// Upload one valid object.
	payload := []byte("hello-storage-v1")
	up, err := sg.UploadURL(ctx, user, model.UploadUrlRequest{
		FileName: "notes.bin", FileSize: int64(len(payload)),
	}, "https://br.example")
	require.NoError(t, err)
	tok := strings.TrimPrefix(up.UploadUrl, "https://br.example/api/storage/objects/")

	// S4-12: failed PUT (wrong size) does not burn grant; valid retry succeeds, then replay fails.
	assert.Error(t, sg.Put(ctx, tok, bytes.NewReader([]byte("short"))))
	require.NoError(t, sg.Put(ctx, tok, bytes.NewReader(payload)))
	assert.Error(t, sg.Put(ctx, tok, bytes.NewReader(payload)), "successful PUT grant must be single-use")

	// Even after Delete, replaying the consumed PUT grant must still fail.
	require.NoError(t, sg.Delete(ctx, user, user.ID+"/notes.bin"))
	assert.Error(t, sg.Put(ctx, tok, bytes.NewReader(payload)), "consumed PUT grant must stay rejected after Delete")

	// Re-upload for list overflow and atomic replace checks.
	up2, err := sg.UploadURL(ctx, user, model.UploadUrlRequest{
		FileName: "notes.bin", FileSize: int64(len(payload)),
	}, "https://br.example")
	require.NoError(t, err)
	tok2 := strings.TrimPrefix(up2.UploadUrl, "https://br.example/api/storage/objects/")
	require.NoError(t, sg.Put(ctx, tok2, bytes.NewReader(payload)))

	// S4-07: int64 page*pageSize overflow returns empty page instead of wrapping to page 1.
	listResp, err := sg.List(ctx, user, ListParams{Page: math.MaxInt, PageSize: 50})
	require.NoError(t, err)
	assert.Empty(t, listResp.Files)

	// S4-12: pruneStaleReservations removes aged stored=0 reservations only.
	nowMs := time.Now().UnixMilli()
	oldTs := nowMs - (2 * time.Hour).Milliseconds()
	require.NoError(t, st.WQ.ReserveFile(ctx, db.ReserveFileParams{
		UserID: user.ID, FileKey: user.ID + "/stale.bin", FileSize: 10, CreatedAt: oldTs, UpdatedAt: oldTs,
	}))
	require.NoError(t, sg.pruneStaleReservations(ctx, nowMs))
	var staleCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE file_key = ?`, user.ID+"/stale.bin").Scan(&staleCount))
	assert.Equal(t, 0, staleCount)

	// S4-12: per-user concurrency slot limit rejects excess concurrent uploads.
	var releases []func()
	for range maxUserConcurrentUploads {
		rel, aerr := sg.acquireUploadSlot(user.ID)
		require.NoError(t, aerr)
		releases = append(releases, rel)
	}
	_, aerr := sg.acquireUploadSlot(user.ID)
	assert.Error(t, aerr)
	for _, rel := range releases {
		rel()
	}

	// S4-13: atomic replacement leaves object continuously readable without ENOENT gap.
	objPath := sg.objectPath(user.ID, user.ID+"/notes.bin")
	payload2 := []byte("hello-storage-v2")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var enoentCount int
	var mu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, rerr := os.ReadFile(objPath); os.IsNotExist(rerr) {
					mu.Lock()
					enoentCount++
					mu.Unlock()
				}
			}
		}
	}()
	for range 20 {
		require.NoError(t, sg.storeObject(ctx, user.ID, user.ID+"/notes.bin", bytes.NewReader(payload2), nil))
	}
	close(stop)
	wg.Wait()
	assert.Equal(t, 0, enoentCount, "atomic os.Rename must never create an ENOENT visibility window")
}

func TestAudit_S4_08_S4_15_VocabularySkewOverflowAndMonotonicPush(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	v := NewVocabulary(st)
	fixed := time.UnixMilli(1700000000000)
	v.now = func() time.Time { return fixed }

	// S4-08: non-finite / >2^53-1 timestamps are rejected cleanly.
	resBad, err := v.Push(ctx, user.ID, model.VocabularyPushRequest{
		Rows: []json.RawMessage{
			json.RawMessage(`{"id":"en:hello","lang":"en","word_key":"hello","word":"hello","state":"learning","created_at":1e30,"modified_at":1e30,"occurrences":[]}`),
		},
	})
	require.NoError(t, err)
	assert.Contains(t, resBad.Rejected, "en:hello")

	// S4-08: far-future tombstone is clamped to server clock so a subsequent normal push wins.
	resSkew, err := v.Push(ctx, user.ID, model.VocabularyPushRequest{
		Rows: []json.RawMessage{
			json.RawMessage(`{"id":"en:skew","lang":"en","word_key":"skew","word":"skew","state":"learning","created_at":1000,"modified_at":9007199254740991,"deleted_at":9007199254740991,"occurrences":[]}`),
		},
	})
	require.NoError(t, err)
	require.Len(t, resSkew.Rows, 1)
	assert.LessOrEqual(t, resSkew.Rows[0].ModifiedAt, fixed.UnixMilli()+maxConfigFutureSkewMs)

	// S4-15: pushing two different words in the exact same wall-clock ms produces strictly increasing updated_at.
	resA, err := v.Push(ctx, user.ID, model.VocabularyPushRequest{
		Rows: []json.RawMessage{
			json.RawMessage(`{"id":"en:alpha","lang":"en","word_key":"alpha","word":"alpha","state":"learning","created_at":1000,"modified_at":1700000000000,"occurrences":[]}`),
		},
	})
	require.NoError(t, err)
	resB, err := v.Push(ctx, user.ID, model.VocabularyPushRequest{
		Rows: []json.RawMessage{
			json.RawMessage(`{"id":"en:beta","lang":"en","word_key":"beta","word":"beta","state":"learning","created_at":1000,"modified_at":1700000000000,"occurrences":[]}`),
		},
	})
	require.NoError(t, err)
	require.Len(t, resA.Rows, 1)
	require.Len(t, resB.Rows, 1)
	assert.Greater(t, resB.Rows[0].UpdatedAt, resA.Rows[0].UpdatedAt, "per-user vocabulary updated_at must be strictly monotonic")
}

func TestAudit_S4_10_S4_11_S3_03_S4_15_MergeBatchSpecialHashAndMonotonicSync(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	nowMs := time.Now().UnixMilli()

	// S4-10: stale update cannot resurrect a tombstoned book, and epoch-1 delete (deleted_at=1) persists.
	t0 := int64(0)
	t1000 := int64(1000)
	t2000 := int64(2000)
	t1 := int64(1)
	storedDel := db.Book{UserID: user.ID, BookHash: "b1", UpdatedAt: &t2000, DeletedAt: &t2000, SyncedAt: t2000}
	stalePush := db.Book{UserID: user.ID, BookHash: "b1", UpdatedAt: &t1000, SyncedAt: t2000}
	merged := mergeBookAt(&stalePush, &storedDel, t2000)
	assert.Nil(t, merged, "stale updated_at must not resurrect or overwrite deleted book")

	epoch1Del := db.Book{UserID: user.ID, BookHash: "b2", UpdatedAt: &t1, DeletedAt: &t1, SyncedAt: t2000}
	mergedEpoch1 := mergeBookAt(&epoch1Del, &db.Book{UserID: user.ID, BookHash: "b2", UpdatedAt: &t0}, t2000)
	require.NotNil(t, mergedEpoch1.DeletedAt)
	assert.Equal(t, int64(1), *mergedEpoch1.DeletedAt)

	// S4-11: negative deletedAt in extra JSON is rejected.
	assert.Nil(t, deletedAtFromExtra(map[string]any{"deleted_at": float64(-500)}, nowMs))
	assert.Nil(t, deletedAtFromExtra(map[string]any{"deleted_at": int64(-1)}, nowMs))

	// S4-11 / S3-03: book_hash containing quotes or backslashes still updates via BatchSetBookProgressIfOlder.
	epubFmt := "EPUB"
	for _, specialHash := range []string{`bad"hash`, `bad\hash`} {
		title := "Special"
		nowF := float64(nowMs)
		_, err := svc.Push(ctx, user, model.ReadestPushRequest{
			Books: &[]model.ReadestBookIn{{
				Hash: specialHash, Format: &epubFmt, Title: &title, UpdatedAt: &nowF,
			}},
		})
		require.NoError(t, err)

		_, err = svc.Push(ctx, user, model.ReadestPushRequest{
			Configs: &[]model.ReadestConfigIn{{
				BookHash: specialHash, Progress: json.RawMessage(`[3,10]`), UpdatedAt: &nowF,
			}},
		})
		require.NoError(t, err)

		var storedProg *string
		require.NoError(t, st.R.QueryRowContext(ctx, `SELECT progress FROM books WHERE user_id = ? AND book_hash = ?`, user.ID, specialHash).Scan(&storedProg))
		require.NotNil(t, storedProg, "BatchSetBookProgressIfOlder must not silently drop hash %q", specialHash)
		assert.JSONEq(t, `[3,10]`, *storedProg)
	}

	// S4-15: pushing a different book when another book already holds >= wall-clock synced_at still bumps monotonically.
	title1, title2 := "Mono1", "Mono2"
	nowF := float64(nowMs)
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{{Hash: "mono-a", Format: &epubFmt, Title: &title1, UpdatedAt: &nowF}},
	})
	require.NoError(t, err)
	futureSync := time.Now().UnixMilli() + 5000
	_, err = st.W.ExecContext(ctx, `UPDATE books SET synced_at = ? WHERE user_id = ? AND book_hash = 'mono-a'`, futureSync, user.ID)
	require.NoError(t, err)
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{{Hash: "mono-b", Format: &epubFmt, Title: &title2, UpdatedAt: &nowF}},
	})
	require.NoError(t, err)

	var sA, sB int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT synced_at FROM books WHERE user_id = ? AND book_hash = 'mono-a'`, user.ID).Scan(&sA))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT synced_at FROM books WHERE user_id = ? AND book_hash = 'mono-b'`, user.ID).Scan(&sB))
	assert.Greater(t, sB, sA, "per-user books.synced_at must increase monotonically across different books")
}
