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
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestReplicaRowHardLimits(t *testing.T) {
	now := time.Now().UnixMilli()
	hlc := fmt.Sprintf("%013x-00000000-dev1", now)
	row := model.ReplicaRow{
		UserId: "u1", Kind: "settings", ReplicaId: "r1", SchemaVersion: 1,
		UpdatedAtTs: hlc, FieldsJsonb: json.RawMessage(`{}`),
	}
	require.Equal(t, "", func() string { c, _ := validateRow(&row); return c }())

	longKind := row
	longKind.Kind = strings.Repeat("k", maxKindLen+1)
	if code, _ := validateRow(&longKind); code != "VALIDATION" {
		t.Fatalf("long kind must be rejected, got %q", code)
	}

	longID := row
	longID.ReplicaId = strings.Repeat("r", maxReplicaIDLen+1)
	if code, _ := validateRow(&longID); code != "VALIDATION" {
		t.Fatalf("long replica_id must be rejected, got %q", code)
	}

	bigManifest := row
	bigManifest.ManifestJsonb = json.RawMessage(`{"x":"` + strings.Repeat("a", maxManifestBytes) + `"}`)
	if code, _ := validateRow(&bigManifest); code != "VALIDATION" {
		t.Fatalf("oversized manifest must be rejected, got %q", code)
	}

	files := make([]map[string]any, maxManifestFiles+1)
	for i := range files {
		files[i] = map[string]any{"filename": fmt.Sprintf("f%d.mdx", i), "byteSize": 1, "partialMd5": "x"}
	}
	manifestBytes, err := json.Marshal(map[string]any{"schemaVersion": 1, "files": files})
	require.NoError(t, err)
	tooManyFiles := row
	tooManyFiles.ManifestJsonb = manifestBytes
	if code, _ := validateRow(&tooManyFiles); code != "VALIDATION" {
		t.Fatalf("manifest with too many files must be rejected, got %q", code)
	}
}

func TestStorageVerifyRejectsMismatchedSubjectPrefix(t *testing.T) {
	st, _, dir := openReadestStore(t)
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	bad, err := sg.sign("u1", "u2/Readest/Fonts/x.ttf", "get", 0, time.Minute)
	require.NoError(t, err)
	_, err = sg.verify(bad, "get")
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, ae.Status)

	good, err := sg.sign("u1", "u1/Readest/Fonts/x.ttf", "get", 0, time.Minute)
	require.NoError(t, err)
	_, err = sg.verify(good, "get")
	require.NoError(t, err)
}

func TestStorageListSyntheticPaginationAndAbsorbCap(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	ep := testutil.WriteEPUB(t, dir, "cover.epub", testutil.EPUB{Title: "Covered", Author: "A", Cover: true})
	book, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.True(t, book.HasCover)

	p1, err := sg.List(ctx, user, ListParams{BookHash: book.Hash, Page: 1, PageSize: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, p1.Total)
	assert.Equal(t, 2, p1.TotalPages)
	require.Len(t, p1.Files, 1)
	p2, err := sg.List(ctx, user, ListParams{BookHash: book.Hash, Page: 2, PageSize: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, p2.Total)
	require.Len(t, p2.Files, 1)
	assert.NotEqual(t, p1.Files[0].FileKey, p2.Files[0].FileKey)

	// Add stored files attached to the same book hash; pages must stay within PageSize.
	now := time.Now().UnixMilli()
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range 3 {
			key := fmt.Sprintf("%s/Readest/Fonts/extra-%d.ttf", user.ID, i)
			if err := q.ReserveFile(ctx, db.ReserveFileParams{UserID: user.ID, FileKey: key, BookHash: &book.Hash,
				FileSize: 10, CreatedAt: now + int64(i), UpdatedAt: now + int64(i)}); err != nil {
				return err
			}
			if err := q.MarkFileStored(ctx, db.MarkFileStoredParams{FileSize: 10, UpdatedAt: now + int64(i),
				UserID: user.ID, FileKey: key}); err != nil {
				return err
			}
		}
		return nil
	}))
	for page := 1; page <= 4; page++ {
		res, err := sg.List(ctx, user, ListParams{BookHash: book.Hash, Page: page, PageSize: 2})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(res.Files), 2, "page %d must not exceed PageSize", page)
		if page == 1 {
			assert.Equal(t, 5, res.Total)
			assert.Equal(t, 3, res.TotalPages)
		}
	}
}

func TestStorageStoreObjectRollbackOnCanceledContext(t *testing.T) {
	st, user, dir := openReadestStore(t)
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	sg, err := NewStorage(st, lib, dir, "secret")
	require.NoError(t, err)

	key := user.ID + "/Readest/Fonts/rollback.ttf"
	require.NoError(t, sg.storeObject(ctx, user.ID, key, strings.NewReader("original"), nil))
	origPath := sg.objectPath(user.ID, key)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	err = sg.storeObject(cancelCtx, user.ID, key, strings.NewReader("replacement"), nil)
	require.Error(t, err)

	data, err := os.ReadFile(origPath)
	require.NoError(t, err)
	assert.Equal(t, "original", string(data), "failed DB commit must preserve the previous object")
	_, statErr := os.Stat(origPath + ".part")
	assert.True(t, os.IsNotExist(statErr))
	_, statErr = os.Stat(origPath + ".bak")
	assert.True(t, os.IsNotExist(statErr))

	newKey := user.ID + "/Readest/Fonts/never-stored.ttf"
	err = sg.storeObject(cancelCtx, user.ID, newKey, strings.NewReader("nope"), nil)
	require.Error(t, err)
	_, statErr = os.Stat(sg.objectPath(user.ID, newKey))
	assert.True(t, os.IsNotExist(statErr))
}

func TestForgetKeysPaginatesAllReplicas(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	hlc := fmt.Sprintf("%013x-00000000-dev1", now)
	fields := func(secret bool) string {
		if !secret {
			return fmt.Sprintf(`{"plain":{"v":"plain-value","t":%q,"s":"dev1"}}`, hlc)
		}
		return fmt.Sprintf(`{"plain":{"v":"plain-value","t":%q,"s":"dev1"},"secret":{"v":{"c":"aa","i":"bb","s":"cc","alg":"AES-GCM","h":"dd"},"t":%q,"s":"dev1"}}`, hlc, hlc)
	}
	total := forgetKeysBatch + 25
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := range total {
			sec := i%2 == 0
			if err := q.UpsertReplica(ctx, db.UpsertReplicaParams{
				UserID: user.ID, Kind: "settings", ReplicaID: fmt.Sprintf("r-%03d", i),
				FieldsJsonb: fields(sec), UpdatedAtTs: hlc, SchemaVersion: 1, CreatedAt: now, ModifiedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	rep := NewReplicas(st)
	require.NoError(t, rep.ForgetKeys(ctx, user.ID))
	rows, err := st.Q.ListUserReplicas(ctx, user.ID)
	require.NoError(t, err)
	require.Len(t, rows, total)
	for _, row := range rows {
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(row.FieldsJsonb), &m))
		assert.Contains(t, m, "plain")
		assert.NotContains(t, m, "secret", "replica %s must have encrypted fields dropped", row.ReplicaID)
	}
}

func TestSyncPushArrayLimitAndTTSPackFastPath(t *testing.T) {
	st, user, _ := openReadestStore(t)
	ctx := context.Background()
	svc := NewSync(st)
	tooMany := make([]model.ReadestBookIn, maxSyncPushBooks+1)
	_, err := svc.Push(ctx, user, model.ReadestPushRequest{Books: &tooMany})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusRequestEntityTooLarge, ae.Status)

	server := `{"readest":["b.mp3"],"webdav":["a.mp3"]}`
	merged, changed := resolveTTSPacksMerge(nil, &server)
	require.NotNil(t, merged)
	assert.False(t, changed)
	assert.JSONEq(t, `{"readest":["b.mp3"],"webdav":["a.mp3"]}`, *merged)

	client := `{"readest":["c.mp3","b.mp3"]}`
	merged, changed = resolveTTSPacksMerge(&client, &server)
	require.NotNil(t, merged)
	assert.True(t, changed)
	assert.JSONEq(t, `{"readest":["b.mp3","c.mp3"],"webdav":["a.mp3"]}`, *merged)

	assert.True(t, jsonEqual(new(`{"a":1}`), new(`{ "a": 1 }`)))
	assert.False(t, jsonEqual(new(`{"a":1}`), new(`{"a":2}`)))
}
