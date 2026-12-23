package library

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestHiddenShelvesPrefixInheritanceAndIdempotency(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u2", Username: "bob", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))

	dir := t.TempDir()
	seedBook := func(name, title, shelf, userID string) {
		t.Helper()
		p := testutil.WriteEPUB(t, dir, name, testutil.EPUB{Title: title, Author: "Author", Salt: name})
		_, _, err := svc.IngestFile(ctx, p, IngestOptions{AddedBy: userID, Shelf: shelf})
		require.NoError(t, err)
	}
	seedBook("a.epub", "Book A", "小说/仙侠/凡人", uid)
	seedBook("b.epub", "Book B", "小说集", uid)
	seedBook("c.epub", "Book C", "科幻", uid)
	seedBook("d.epub", "Book D", "小说/仙侠", "u2")

	// Empty state returns non-nil empty hiddenPaths.
	hidden, err := svc.HiddenShelves(ctx, uid)
	require.NoError(t, err)
	require.NotNil(t, hidden)
	assert.Empty(t, hidden)

	// Validation: empty / slashes / >512 bytes (ASCII and UTF-8).
	for _, invalid := range []string{"", "   ", " / // ", strings.Repeat("a", 513), strings.Repeat("书", 171)} {
		_, _, err := svc.SetShelfVisibility(ctx, uid, invalid, true)
		ae, ok := apperr.As(err)
		require.True(t, ok, "expected apperr for %q, got %v", invalid, err)
		assert.Equal(t, http.StatusBadRequest, ae.Status)
	}

	// Exact 512 bytes succeeds and can be removed cleanly.
	exact512 := strings.Repeat("a", 512)
	norm, paths, err := svc.SetShelfVisibility(ctx, uid, exact512, true)
	require.NoError(t, err)
	assert.Equal(t, exact512, norm)
	assert.Equal(t, []string{exact512}, paths)
	_, paths, err = svc.SetShelfVisibility(ctx, uid, exact512, false)
	require.NoError(t, err)
	assert.Empty(t, paths)

	// Normalization & idempotent hide.
	norm, paths, err = svc.SetShelfVisibility(ctx, uid, " / 小说 // ", true)
	require.NoError(t, err)
	assert.Equal(t, "小说", norm)
	assert.Equal(t, []string{"小说"}, paths)

	norm, paths, err = svc.SetShelfVisibility(ctx, uid, "小说", true)
	require.NoError(t, err)
	assert.Equal(t, "小说", norm)
	assert.Equal(t, []string{"小说"}, paths)

	// Hiding an empty/non-existent shelf path still persists in hiddenPaths.
	_, paths, err = svc.SetShelfVisibility(ctx, uid, " 私密 / 收藏 ", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"小说", "私密/收藏"}, paths)

	// Verify prefix inheritance (no false match on "小说集") and multi-user isolation.
	nodes, gotHidden, err := svc.ShelvesWithHidden(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, []string{"小说", "私密/收藏"}, gotHidden)
	byPath := make(map[string]model.ShelfNode, len(nodes))
	for _, n := range nodes {
		byPath[n.Path] = n
	}
	assert.True(t, byPath["小说"].Hidden)
	assert.True(t, byPath["小说"].HiddenDirectly)
	assert.True(t, byPath["小说/仙侠"].Hidden)
	assert.False(t, byPath["小说/仙侠"].HiddenDirectly)
	assert.True(t, byPath["小说/仙侠/凡人"].Hidden)
	assert.False(t, byPath["小说/仙侠/凡人"].HiddenDirectly)
	assert.False(t, byPath["小说集"].Hidden, "must not false-match sibling prefix")
	assert.False(t, byPath["小说集"].HiddenDirectly)
	assert.False(t, byPath["科幻"].Hidden)
	assert.False(t, byPath["科幻"].HiddenDirectly)

	// User u2 is unaffected.
	u2Nodes, u2Hidden, err := svc.ShelvesWithHidden(ctx, "u2")
	require.NoError(t, err)
	assert.Empty(t, u2Hidden)
	for _, n := range u2Nodes {
		assert.False(t, n.Hidden)
		assert.False(t, n.HiddenDirectly)
	}

	// Hide child explicitly, then unhide parent: parent becomes visible while child & grandchild remain hidden.
	_, paths, err = svc.SetShelfVisibility(ctx, uid, "小说/仙侠", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"小说", "小说/仙侠", "私密/收藏"}, paths)

	_, paths, err = svc.SetShelfVisibility(ctx, uid, "小说", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"小说/仙侠", "私密/收藏"}, paths)

	nodes, err = svc.Shelves(ctx, uid)
	require.NoError(t, err)
	byPath = make(map[string]model.ShelfNode, len(nodes))
	for _, n := range nodes {
		byPath[n.Path] = n
	}
	assert.False(t, byPath["小说"].Hidden)
	assert.False(t, byPath["小说"].HiddenDirectly)
	assert.True(t, byPath["小说/仙侠"].Hidden)
	assert.True(t, byPath["小说/仙侠"].HiddenDirectly)
	assert.True(t, byPath["小说/仙侠/凡人"].Hidden)
	assert.False(t, byPath["小说/仙侠/凡人"].HiddenDirectly)

	// Idempotent unhide on already visible path.
	_, paths, err = svc.SetShelfVisibility(ctx, uid, "小说", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"小说/仙侠", "私密/收藏"}, paths)

	// Deleting user cascades user_hidden_shelves rows.
	_, err = st.W.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, uid)
	require.NoError(t, err)
	var remaining int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_hidden_shelves WHERE user_id = ?`, uid).Scan(&remaining))
	assert.Zero(t, remaining)
}

func TestRenameShelfMigratesAndClearsHiddenShelves(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: "u2", Username: "alice", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))

	dir := t.TempDir()
	p1 := testutil.WriteEPUB(t, dir, "1.epub", testutil.EPUB{Title: "One", Author: "A", Salt: "1"})
	p2 := testutil.WriteEPUB(t, dir, "2.epub", testutil.EPUB{Title: "Two", Author: "A", Salt: "2"})
	_, _, err := svc.IngestFile(ctx, p1, IngestOptions{AddedBy: uid, Shelf: "小说/仙侠"})
	require.NoError(t, err)
	_, _, err = svc.IngestFile(ctx, p2, IngestOptions{AddedBy: uid, Shelf: "科幻"})
	require.NoError(t, err)

	for _, p := range []string{"小说", "小说/仙侠", "科幻"} {
		_, _, err = svc.SetShelfVisibility(ctx, uid, p, true)
		require.NoError(t, err)
	}
	_, _, err = svc.SetShelfVisibility(ctx, "u2", "小说", true)
	require.NoError(t, err)

	// Rename "小说" -> "网文": migrates "小说" and "小说/仙侠", keeps "科幻" and u2's "小说".
	moved, err := svc.RenameShelf(ctx, uid, "小说", "网文")
	require.NoError(t, err)
	assert.Equal(t, 1, moved)

	got, err := svc.HiddenShelves(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, []string{"科幻", "网文", "网文/仙侠"}, got)

	u2Got, err := svc.HiddenShelves(ctx, "u2")
	require.NoError(t, err)
	assert.Equal(t, []string{"小说"}, u2Got)

	// Rename into an already-hidden target ("网文" -> "科幻") merges cleanly without conflict.
	_, err = svc.RenameShelf(ctx, uid, "网文", "科幻")
	require.NoError(t, err)
	got, err = svc.HiddenShelves(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, []string{"科幻", "科幻/仙侠"}, got)

	// Clear ("科幻" -> "") removes both "科幻" and "科幻/仙侠".
	_, err = svc.RenameShelf(ctx, uid, "科幻", "")
	require.NoError(t, err)
	got, err = svc.HiddenShelves(ctx, uid)
	require.NoError(t, err)
	assert.Empty(t, got)

	// Overlapping ancestor rename ("to/a" -> "to") with ["to/a/a/z", "to/a/z"] must not drop either entry.
	for _, p := range []string{"to/a/a/z", "to/a/z"} {
		_, _, err = svc.SetShelfVisibility(ctx, uid, p, true)
		require.NoError(t, err)
	}
	_, err = svc.RenameShelf(ctx, uid, "to/a", "to")
	require.NoError(t, err)
	got, err = svc.HiddenShelves(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, []string{"to/a/z", "to/z"}, got)
}

func TestExploreKindsFiltersHiddenShelvesAndInvalidatesCacheImmediately(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	p1 := testutil.WriteEPUB(t, dir, "1.epub", testutil.EPUB{Title: "S1", Author: "A", Salt: "1"})
	p2 := testutil.WriteEPUB(t, dir, "2.epub", testutil.EPUB{Title: "S2", Author: "A", Salt: "2"})
	_, _, err := svc.IngestFile(ctx, p1, IngestOptions{AddedBy: uid, Shelf: "小说/仙侠"})
	require.NoError(t, err)
	_, _, err = svc.IngestFile(ctx, p2, IngestOptions{AddedBy: uid, Shelf: "科幻"})
	require.NoError(t, err)

	kindIDs := func() []string {
		t.Helper()
		ks, err := svc.ExploreKinds(ctx, uid)
		require.NoError(t, err)
		ids := make([]string, len(ks))
		for i, k := range ks {
			ids[i] = k.Id
		}
		return ids
	}

	// Warm ExploreFacets cache first.
	ids := kindIDs()
	assert.Contains(t, ids, "section:shelves")
	assert.Contains(t, ids, "shelf:小说")
	assert.Contains(t, ids, "shelf:小说/仙侠")
	assert.Contains(t, ids, "shelf:科幻")

	// Hide parent "小说": immediately omits both "小说" and "小说/仙侠", keeping "科幻".
	_, _, err = svc.SetShelfVisibility(ctx, uid, "小说", true)
	require.NoError(t, err)
	ids = kindIDs()
	assert.Contains(t, ids, "section:shelves")
	assert.NotContains(t, ids, "shelf:小说")
	assert.NotContains(t, ids, "shelf:小说/仙侠")
	assert.Contains(t, ids, "shelf:科幻")

	// Hide last visible shelf "科幻": omits section:shelves header completely.
	_, _, err = svc.SetShelfVisibility(ctx, uid, "科幻", true)
	require.NoError(t, err)
	ids = kindIDs()
	assert.NotContains(t, ids, "section:shelves")
	assert.NotContains(t, ids, "shelf:科幻")

	// Unhide "科幻": section:shelves and shelf:科幻 reappear immediately.
	_, _, err = svc.SetShelfVisibility(ctx, uid, "科幻", false)
	require.NoError(t, err)
	ids = kindIDs()
	assert.Contains(t, ids, "section:shelves")
	assert.Contains(t, ids, "shelf:科幻")
	assert.NotContains(t, ids, "shelf:小说")
}
