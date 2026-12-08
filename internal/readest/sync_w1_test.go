package readest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/auth"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestReplicaHLCValidationAndLegacySanitization(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	rep := NewReplicas(st)
	now := time.Now().UnixMilli()
	validHLC := fmt.Sprintf("%013x-00000001-dev1", now)

	// SRV-SYNC-001: malformed field HLCs are rejected by validEnvelope and Push.
	badHLCs := []string{
		"fffffffffffff-ffffffff-zz", // wait: valid hex format, must fail skew check on Push, not format; test non-canonical below:
		"1-2-dev1",
		"000000000000A-00000000-dev1", // uppercase hex rejected
		"0000000000001-00000000-",     // empty device
		"0000000000001-00000000-dev 1",
		"not-an-hlc",
	}
	for _, bad := range badHLCs[1:] {
		raw := json.RawMessage(fmt.Sprintf(`{"v":"x","t":%q,"s":"dev1"}`, bad))
		assert.False(t, validEnvelope(raw), "expected validEnvelope to reject %q", bad)

		_, err := rep.Push(ctx, user.ID, []model.ReplicaRow{{
			UserId: user.ID, Kind: "settings", ReplicaId: "r1", SchemaVersion: 1,
			UpdatedAtTs: validHLC,
			FieldsJsonb: json.RawMessage(fmt.Sprintf(`{"k0":{"v":"x","t":%q,"s":"dev1"}}`, bad)),
		}})
		ae, ok := apperr.As(err)
		require.True(t, ok, "bad field HLC %q should return apperr", bad)
		assert.Equal(t, http.StatusUnprocessableEntity, ae.Status)
	}

	// Valid canonical format with excessive future timestamp ("ffff..." or now+5y) is rejected with 409 CLOCK_SKEW.
	for _, futureHLC := range []string{"fffffffffffff-ffffffff-zz", fmt.Sprintf("%013x-00000000-dev1", now+5*365*86400*1000)} {
		_, err := rep.Push(ctx, user.ID, []model.ReplicaRow{{
			UserId: user.ID, Kind: "settings", ReplicaId: "r1", SchemaVersion: 1,
			UpdatedAtTs: validHLC,
			FieldsJsonb: json.RawMessage(fmt.Sprintf(`{"k0":{"v":"X","t":%q,"s":"zz"}}`, futureHLC)),
		}})
		ae, ok := apperr.As(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusConflict, ae.Status)
	}

	// Legacy poisoned row stored directly in DB must be sanitized on Pull and recoverable on Push.
	require.NoError(t, st.WQ.UpsertReplica(ctx, db.UpsertReplicaParams{
		UserID: user.ID, Kind: "settings", ReplicaID: "poisoned",
		FieldsJsonb:   `{"k0":{"v":"poison","t":"fffffffffffff-ffffffff-zz","s":"zz"},"k1":{"v":"ok","t":"` + validHLC + `","s":"dev1"}}`,
		UpdatedAtTs:   "fffffffffffff-ffffffff-zz",
		SchemaVersion: 1, CreatedAt: now, ModifiedAt: now,
	}))

	pulled, err := rep.Pull(ctx, user.ID, "settings", nil)
	require.NoError(t, err)
	require.Len(t, pulled, 1)
	assert.Equal(t, validHLC, pulled[0].UpdatedAtTs, "poisoned updated_at_ts must be sanitized on Pull")
	var pulledFields map[string]envelope
	require.NoError(t, json.Unmarshal(pulled[0].FieldsJsonb, &pulledFields))
	k0t, _ := pulledFields["k0"].str("t")
	assert.Equal(t, legacySanitizedHLC, k0t)

	// Legitimate client overwrites poisoned k0 cleanly.
	pushed, err := rep.Push(ctx, user.ID, []model.ReplicaRow{{
		UserId: user.ID, Kind: "settings", ReplicaId: "poisoned", SchemaVersion: 1,
		UpdatedAtTs: validHLC,
		FieldsJsonb: json.RawMessage(fmt.Sprintf(`{"k0":{"v":"clean","t":%q,"s":"dev1"}}`, validHLC)),
	}})
	require.NoError(t, err)
	require.Len(t, pushed, 1)
	assert.Equal(t, validHLC, pushed[0].UpdatedAtTs)
	var mergedFields map[string]envelope
	require.NoError(t, json.Unmarshal(pushed[0].FieldsJsonb, &mergedFields))
	var val string
	require.NoError(t, json.Unmarshal(mergedFields["k0"]["v"], &val))
	assert.Equal(t, "clean", val)
}

func TestBooksAllClocksClampedAndLegacyPoisonUnblocked(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	now := time.Now().UnixMilli()
	fiveYearsFuture := float64(now + 5*365*86400*1000)
	hugeFloat := 1e30

	// SRV-SYNC-002: all 8 book clock fields are clamped to now+60s on incoming push.
	in := model.ReadestBookIn{
		Hash:                   strings.Repeat("a", 32),
		Format:                 new("EPUB"),
		Title:                  new("Skewed"),
		Author:                 new("Auth"),
		UpdatedAt:              &fiveYearsFuture,
		DeletedAt:              &fiveYearsFuture,
		CreatedAt:              &hugeFloat,
		UploadedAt:             &fiveYearsFuture,
		GroupUpdatedAt:         &fiveYearsFuture,
		ReadingStatusUpdatedAt: &fiveYearsFuture,
		CoverUpdatedAt:         &fiveYearsFuture,
		MetadataUpdatedAt:      &fiveYearsFuture,
	}
	b := bookFromWire(&in, user.ID, now)
	limit := now + maxConfigFutureSkewMs
	assert.Equal(t, limit, *b.UpdatedAt)
	assert.Equal(t, limit, *b.DeletedAt)
	assert.Equal(t, limit, *b.CreatedAt)
	assert.Equal(t, limit, *b.UploadedAt)
	assert.Equal(t, limit, *b.GroupUpdatedAt)
	assert.Equal(t, limit, *b.ReadingStatusUpdatedAt)
	assert.Equal(t, limit, *b.CoverUpdatedAt)
	assert.Equal(t, limit, *b.MetadataUpdatedAt)

	// Legacy +5y book row in DB must not permanently lock or tombstone edits.
	hash := strings.Repeat("d", 32)
	poisonMs := now + 5*365*86400*1000
	require.NoError(t, st.WQ.UpsertBook(ctx, db.UpsertBookParams{
		UserID: user.ID, BookHash: hash, Format: "EPUB", Title: "Locked", Author: "Old",
		UpdatedAt: &poisonMs, DeletedAt: &poisonMs, GroupUpdatedAt: &poisonMs,
		ReadingStatusUpdatedAt: &poisonMs, CoverUpdatedAt: &poisonMs, MetadataUpdatedAt: &poisonMs,
		CreatedAt: &now, SyncedAt: now,
	}))

	newTitle := "Unlocked"
	newAt := float64(now + 2000)
	res, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{{
			Hash:              hash,
			Format:            new("EPUB"),
			Title:             &newTitle,
			Author:            new("NewAuth"),
			UpdatedAt:         &newAt,
			MetadataUpdatedAt: &newAt,
		}},
	})
	require.NoError(t, err)
	require.Len(t, res.Books, 1)
	assert.Equal(t, "Unlocked", res.Books[0].Title)
	assert.Nil(t, res.Books[0].DeletedAt)
}

func TestStaleBookConfigNeverDowngradesBookProgress(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	_, workID, epubHash, _, _ := seedMultiFormatWork(t, st, dir)
	svc := NewSync(st)
	now := time.Now().UnixMilli()
	tNew := float64(now)
	tOld := float64(now - 3600_000)

	// SRV-SYNC-003: books row starts at [50, 100] at tNew.
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		Books: &[]model.ReadestBookIn{{
			Hash:      epubHash,
			Format:    new("EPUB"),
			Title:     new("Dune"),
			Progress:  &[]float64{50, 100},
			UpdatedAt: &tNew,
		}},
	})
	require.NoError(t, err)

	// Stale config push at tOld (< tNew) with [3, 100] must NOT overwrite books.progress.
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{{
			BookHash:  epubHash,
			Progress:  json.RawMessage(`[3,100]`),
			UpdatedAt: &tOld,
		}},
	})
	require.NoError(t, err)

	bRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	require.NotNil(t, bRow.Progress)
	assert.JSONEq(t, `[50,100]`, *bRow.Progress)

	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: user.ID, WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, uws.Progress)
	assert.JSONEq(t, `[50,100]`, *uws.Progress)

	// Newer config push at tNew+1000 advances books.progress to [75, 100].
	tNewer := tNew + 1000
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		Configs: &[]model.ReadestConfigIn{{
			BookHash:  epubHash,
			Progress:  json.RawMessage(`[75,100]`),
			UpdatedAt: &tNewer,
		}},
	})
	require.NoError(t, err)
	bRow, err = st.Q.GetBook(ctx, db.GetBookParams{UserID: user.ID, BookHash: epubHash})
	require.NoError(t, err)
	assert.JSONEq(t, `[75,100]`, *bRow.Progress)
}

func TestStatPageDeleteTombstonePersistsWithoutDurationBump(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	hash := strings.Repeat("e", 32)

	// SRV-SYNC-004: insert live stat page with duration=45.
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{
		StatPages: &[]model.ReadestStatPage{{
			BookHash: hash, Page: 3, StartTime: 1000, Duration: 45,
		}},
	})
	require.NoError(t, err)

	// Delete with the SAME duration (45) -> tombstone must persist!
	delISO := "2026-12-08T00:00:00.000Z"
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		StatPages: &[]model.ReadestStatPage{{
			BookHash: hash, Page: 3, StartTime: 1000, Duration: 45, DeletedAt: &delISO,
		}},
	})
	require.NoError(t, err)

	pulled, err := svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "stats"})
	require.NoError(t, err)
	require.Len(t, pulled.StatPages, 1)
	require.NotNil(t, pulled.StatPages[0].DeletedAt)
	require.NotNil(t, pulled.StatPages[0].DeletedAtMs)

	// A subsequent stale live event with larger duration must NOT clear deleted_at.
	_, err = svc.Push(ctx, user, model.ReadestPushRequest{
		StatPages: &[]model.ReadestStatPage{{
			BookHash: hash, Page: 3, StartTime: 1000, Duration: 120,
		}},
	})
	require.NoError(t, err)
	pulled, err = svc.Pull(ctx, user.ID, PullParams{Since: "0", Type: "stats"})
	require.NoError(t, err)
	require.Len(t, pulled.StatPages, 1)
	assert.NotNil(t, pulled.StatPages[0].DeletedAt)
}

func TestNonAdminCoverUploadIsolatedAndOriginValidated(t *testing.T) {
	st, alice, dir := openReadestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "admin1", Username: "admin", PasswordHash: "x", IsAdmin: 1, CreatedAt: now, UpdatedAt: now,
	}))
	admin := auth.User{ID: "admin1", Username: "admin", IsAdmin: true}

	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	epPath := testutil.WriteEPUB(t, dir, "nocover.epub", testutil.EPUB{Title: "No Cover", Author: "Author"})
	book, _, err := lib.IngestFile(ctx, epPath, library.IngestOptions{})
	require.NoError(t, err)
	assert.False(t, book.HasCover)

	png := testutil.PNG(t)
	coverName := "Readest/Books/" + book.Hash + "/cover.png"

	// SRV-SYNC-005: non-admin cover upload MUST NOT mutate shared work.cover_file.
	upAlice, err := sg.UploadURL(ctx, alice, model.UploadUrlRequest{FileName: coverName, FileSize: int64(len(png))}, "https://books.example.com")
	require.NoError(t, err)
	tokAlice := strings.TrimPrefix(upAlice.UploadUrl, "https://books.example.com/api/storage/objects/")
	require.NoError(t, sg.Put(ctx, tokAlice, strings.NewReader(string(png))))

	_, _, err = lib.CoverFile(ctx, book.Hash)
	assert.Error(t, err, "non-admin cover upload must not populate shared work cover")

	// Alice still sees her private cover via per-user storage.
	dls, err := sg.DownloadURLs(ctx, alice, []string{alice.ID + "/" + coverName}, "")
	require.NoError(t, err)
	require.NotNil(t, dls[alice.ID+"/"+coverName])
	assert.True(t, strings.HasPrefix(*dls[alice.ID+"/"+coverName], "/api/storage/objects/"))
	dlTok := strings.TrimPrefix(*dls[alice.ID+"/"+coverName], "/api/storage/objects/")
	f, err := sg.Object(ctx, dlTok)
	require.NoError(t, err)
	gotBytes, err := os.ReadFile(f.Path)
	require.NoError(t, err)
	assert.Equal(t, png, gotBytes)

	// Admin cover upload adopts shared cover onto the coverless work.
	upAdmin, err := sg.UploadURL(ctx, admin, model.UploadUrlRequest{FileName: coverName, FileSize: int64(len(png))}, "")
	require.NoError(t, err)
	tokAdmin := strings.TrimPrefix(upAdmin.UploadUrl, "/api/storage/objects/")
	require.NoError(t, sg.Put(ctx, tokAdmin, strings.NewReader(string(png))))
	_, _, err = lib.CoverFile(ctx, book.Hash)
	assert.NoError(t, err, "admin cover upload must populate shared work cover when missing")

	// SRV-SYNC-006: origin validation & SetPublicURL precedence.
	for _, badOrigin := range []string{
		"", "http://evil.com@good.com", "https://evil.com/path", "http://evil.com?x=1",
		"http://evil.com#frag", "javascript:alert(1)", "http://a.com,b.com", "http://evil.com\r\n",
	} {
		u, err := sg.UploadURL(ctx, alice, model.UploadUrlRequest{FileName: "Readest/Fonts/a.ttf", FileSize: 4}, badOrigin)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(u.UploadUrl, "/api/storage/objects/"), "bad origin %q must fall back to relative URL", badOrigin)
	}
	uOK, err := sg.UploadURL(ctx, alice, model.UploadUrlRequest{FileName: "Readest/Fonts/a.ttf", FileSize: 4}, "https://books.example.com:8443/")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(uOK.UploadUrl, "https://books.example.com:8443/api/storage/objects/"))

	sg.SetPublicURL("https://cdn.example.com/")
	uPinned, err := sg.UploadURL(ctx, alice, model.UploadUrlRequest{FileName: "Readest/Fonts/a.ttf", FileSize: 4}, "https://attacker.example.com")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(uPinned.UploadUrl, "https://cdn.example.com/api/storage/objects/"))
}

func TestPullSinceStrictCursorParsing(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)

	// SRV-SYNC-012: valid integer and .0 suffix cursors succeed.
	for _, good := range []string{"0", "1700000000000", "1700000000000.0", "0.00"} {
		_, err := svc.Pull(ctx, user.ID, PullParams{Since: good, Type: "books"})
		require.NoError(t, err, "since=%q should succeed", good)
	}

	// Negative, scientific-notation overflow, int64 overflow, non-zero fractional, NaN, and garbage must 400.
	for _, bad := range []string{"", "-1", "-100", "1e30", "99999999999999999999", "1.5", "1.", ".0", "NaN", "Inf", "+10", "1_000", "abc"} {
		res, err := svc.Pull(ctx, user.ID, PullParams{Since: bad, Type: "books"})
		ae, ok := apperr.As(err)
		require.True(t, ok, "since=%q must return apperr", bad)
		assert.Equal(t, http.StatusBadRequest, ae.Status, "since=%q", bad)
		assert.Empty(t, res.Books, "since=%q must never emit dummy book", bad)
	}
}
