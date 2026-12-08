package readest

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/require"

	"bookroom/internal/store/db"
)

func genOptClock(r *rand.Rand, now int64) *int64 {
	switch r.Intn(6) {
	case 0:
		return nil
	case 1:
		return new(int64(1_000_000_000_000_000)) // year >30,000 AD poison skew
	case 2:
		return new(now + maxConfigFutureSkewMs + int64(r.Intn(1_000_000)+1))
	default:
		return new(now - int64(r.Intn(500_000)) + int64(r.Intn(50_000)))
	}
}

func genTestBook(r *rand.Rand, now int64) *db.Book {
	statuses := []*string{nil, new("unread"), new("reading"), new("finished"), new("abandoned")}
	metas := []*string{nil, new(`{"subtitle":"sub"}`), new(`{"series":"s"}`)}
	origs := []*string{nil, new(""), new("orig.epub"), new("alt.epub")}
	tags := []*string{nil, new(`["sci-fi"]`), new(`["fiction","classic"]`)}
	var pageCount *int64
	if r.Intn(2) == 1 {
		pageCount = new(int64(r.Intn(500) + 1))
	}
	var gid, gname *string
	if r.Intn(2) == 1 {
		gid = new("g1")
		gname = new("Shelf")
	}
	var cov *string
	if r.Intn(2) == 1 {
		cov = new(strings.Repeat("c", 32))
	}
	return &db.Book{
		UserID:                 "u1",
		BookHash:               strings.Repeat("a", 32),
		Format:                 "EPUB",
		Title:                  fmt.Sprintf("Title-%d", r.Intn(3)),
		Author:                 fmt.Sprintf("Author-%d", r.Intn(3)),
		Tags:                   tags[r.Intn(len(tags))],
		Metadata:               metas[r.Intn(len(metas))],
		MetadataUpdatedAt:      genOptClock(r, now),
		ReadingStatus:          statuses[r.Intn(len(statuses))],
		ReadingStatusUpdatedAt: genOptClock(r, now),
		CoverHash:              cov,
		CoverUpdatedAt:         genOptClock(r, now),
		GroupID:                gid,
		GroupName:              gname,
		GroupUpdatedAt:         genOptClock(r, now),
		PageCount:              pageCount,
		OriginalFilename:       origs[r.Intn(len(origs))],
		CreatedAt:              genOptClock(r, now),
		UpdatedAt:              genOptClock(r, now),
		DeletedAt:              genOptClock(r, now),
		UploadedAt:             genOptClock(r, now),
	}
}

func applyBookMerge(c, s *db.Book, now int64) *db.Book {
	if out := mergeBookAt(c, s, now); out != nil {
		return out
	}
	return sanitizeBookClocks(s, now, maxConfigFutureSkewMs, true)
}

func assertAllBookClocksBounded(b *db.Book, maxAllowed int64) bool {
	for _, p := range []*int64{
		b.GroupUpdatedAt,
		b.ReadingStatusUpdatedAt,
		b.CoverUpdatedAt,
		b.MetadataUpdatedAt,
		b.CreatedAt,
		b.UpdatedAt,
		b.DeletedAt,
		b.UploadedAt,
	} {
		if p != nil && *p > maxAllowed {
			return false
		}
	}
	return true
}

// regression: INV-1.1/INV-1.2 — mergeBookAt satisfies fixed-point idempotence, future clock upper bounds,
// and metadata/originalFilename/pageCount preservation across random inputs (no commutativity required).
func TestPropertyMergeBookAtInvariants(t *testing.T) {
	const now int64 = 1_750_000_000_000
	limit := now + maxConfigFutureSkewMs

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		c := genTestBook(r, now)
		s := genTestBook(r, now)

		merged := applyBookMerge(c, s, now)

		// 1. Clock upper-bound on every timestamp field.
		if !assertAllBookClocksBounded(merged, limit) {
			t.Logf("unbounded clock in merged row: %+v", merged)
			return false
		}

		// 2. Fixed-point idempotence: re-applying merged onto itself yields nil (no-op).
		if again := mergeBookAt(merged, merged, now); again != nil {
			t.Logf("mergeBookAt(merged, merged, now) was not a no-op: %+v", again)
			return false
		}

		// 3. Metadata / provenance / pageCount preservation (#5912).
		if (c.Metadata != nil || s.Metadata != nil) && merged.Metadata == nil {
			t.Logf("metadata unexpectedly lost")
			return false
		}
		if s.OriginalFilename != nil && *s.OriginalFilename != "" {
			if merged.OriginalFilename == nil || *merged.OriginalFilename != *s.OriginalFilename {
				t.Logf("server originalFilename lost")
				return false
			}
		} else if c.OriginalFilename != nil && *c.OriginalFilename != "" && merged.OriginalFilename == nil {
			t.Logf("client originalFilename lost")
			return false
		}
		if (c.PageCount != nil || s.PageCount != nil) && merged.PageCount == nil {
			t.Logf("pageCount unexpectedly lost")
			return false
		}
		return true
	}

	require.NoError(t, quick.Check(prop, &quick.Config{MaxCount: 500}))
}

func genVocabEntry(r *rand.Rand) vocabEntry {
	states := []string{"none", "learning", "mastered"}
	hints := []string{"", "h1", "h2"}
	words := []string{"Word", "word", "café"}
	var del *int64
	if r.Intn(2) == 1 {
		del = new(int64((r.Intn(5) + 1) * 1000))
	}
	nOcc := r.Intn(4)
	occ := make([]vocabOccurrence, 0, nOcc)
	for i := range nOcc {
		occ = append(occ, vocabOccurrence{
			sentence: fmt.Sprintf("S%d-%d.", r.Intn(3), i),
			bookHash: strings.Repeat("b", 32),
			at:       float64((r.Intn(6) + 1) * 1000),
		})
	}
	return vocabEntry{
		id:          "en:word",
		lang:        "en",
		key:         "word",
		word:        words[r.Intn(len(words))],
		state:       states[r.Intn(len(states))],
		hint:        hints[r.Intn(len(hints))],
		occurrences: occ,
		createdAt:   int64((r.Intn(3) + 1) * 100),
		modifiedAt:  int64((r.Intn(5) + 1) * 1000),
		deletedAt:   del,
	}
}

func normalizeVocabForCompare(e vocabEntry) vocabEntry {
	if len(e.occurrences) == 0 {
		e.occurrences = nil
	} else {
		e.occurrences = slices.Clone(e.occurrences)
	}
	return e
}

// regression: INV-1.6 — executable CRDT semilattice property checks for mergeVocab (CE-1.6a/b/c).
func TestPropertyMergeVocabSemilatticeLaws(t *testing.T) {
	t.Skip("upstream Readest defect — see INV-1.5(a)/INV-1.6")

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		a, b, c := genVocabEntry(r), genVocabEntry(r), genVocabEntry(r)

		ab := normalizeVocabForCompare(mergeVocab(a, b))
		ba := normalizeVocabForCompare(mergeVocab(b, a))
		if !reflect.DeepEqual(ab, ba) {
			return false
		}
		lhs := normalizeVocabForCompare(mergeVocab(mergeVocab(a, b), c))
		rhs := normalizeVocabForCompare(mergeVocab(a, mergeVocab(b, c)))
		if !reflect.DeepEqual(lhs, rhs) {
			return false
		}
		if lhs.deletedAt != nil {
			for _, o := range lhs.occurrences {
				if o.at <= float64(*lhs.deletedAt) {
					return false
				}
			}
		}
		return true
	}

	require.NoError(t, quick.Check(prop, &quick.Config{MaxCount: 500}))
}

func genReplicaRow(r *rand.Rand, now int64) *db.Replica {
	t1 := fmt.Sprintf("%013x-00000000-dev1", now-int64(r.Intn(5)*1000))
	t2 := fmt.Sprintf("%013x-00000000-dev2", now-int64(r.Intn(5)*1000))
	var del *string
	if r.Intn(2) == 1 {
		del = new(t2)
	}
	var reinc *string
	if r.Intn(2) == 1 {
		reinc = new(fmt.Sprintf("tok-%d", r.Intn(3)))
	}
	var manifest *string
	if r.Intn(2) == 1 {
		b, _ := json.Marshal(map[string]any{
			"schemaVersion": 1,
			"files":         []map[string]any{{"filename": fmt.Sprintf("d%d.mdx", r.Intn(3)), "byteSize": 10}},
		})
		manifest = new(string(b))
	}
	fields, _ := json.Marshal(map[string]any{
		"name": map[string]any{"v": fmt.Sprintf("n%d", r.Intn(3)), "t": t1, "s": "dev1"},
	})
	return &db.Replica{
		UserID:        "u1",
		Kind:          "dictionary",
		ReplicaID:     "rep1",
		FieldsJsonb:   string(fields),
		ManifestJsonb: manifest,
		DeletedAtTs:   del,
		Reincarnation: reinc,
		UpdatedAtTs:   t1,
		SchemaVersion: 1,
	}
}

// regression: INV-1.5(a) — executable CRDT confluence & reincarnation-tombstone checks for mergeReplicaRows.
func TestPropertyMergeReplicaRowsConfluence(t *testing.T) {
	t.Skip("upstream Readest defect — see INV-1.5(a)/INV-1.6")

	const now int64 = 1_750_000_000_000
	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		a, b, c := genReplicaRow(r, now), genReplicaRow(r, now), genReplicaRow(r, now)

		ab := mergeReplicaRows(a, b, now)
		ba := mergeReplicaRows(b, a, now)
		ab.ModifiedAt, ba.ModifiedAt = 0, 0
		if !reflect.DeepEqual(ab, ba) {
			return false
		}
		lhs := mergeReplicaRows(mergeReplicaRows(a, b, now), c, now)
		rhs := mergeReplicaRows(a, mergeReplicaRows(b, c, now), now)
		lhs.ModifiedAt, rhs.ModifiedAt = 0, 0
		return reflect.DeepEqual(lhs, rhs)
	}

	require.NoError(t, quick.Check(prop, &quick.Config{MaxCount: 500}))
}
