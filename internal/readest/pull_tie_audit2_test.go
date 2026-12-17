package readest

import (
	"fmt"
	"testing"
)

// Audit2 B2-07: an over-cap tie group must not let the cursor skip rows.
func TestCompletePullTieOverflow(t *testing.T) {
	type row struct {
		ts  int64
		key string
	}
	tsOf := func(r row) int64 { return r.ts }
	keyOf := func(r row) string { return r.key }
	limit := 2
	// Page: ts=1, ts=2 (trailing); tie group at ts=2 exceeds cap. Withholding
	// would leave a 1-row page (< limit), which clients treat as the last page
	// and would skip the tie group: fetch the group whole instead.
	rows := []row{{1, "a"}, {2, "b"}}
	extra := make([]row, 0, limit+maxPullTieExtra+1)
	for i := 0; i < limit+maxPullTieExtra+1; i++ {
		extra = append(extra, row{2, fmt.Sprintf("k%d", i)})
	}
	all := append([]row{{1, "a"}, {2, "b"}}, extra...)
	fetched := false
	out, err := completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) {
		fetched = true
		return all, nil
	})
	if err != nil || !fetched || len(out) != len(all) {
		t.Fatalf("short-page tie overflow must fetch the group whole, got len=%d fetched=%v err=%v", len(out), fetched, err)
	}
	// Withholding is safe when the retained earlier rows still fill a page
	// (>= limit): the client continues and the next pull completes the tie.
	rows = []row{{1, "a"}, {1, "a2"}, {2, "b"}}
	out, err = completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) {
		t.Fatal("fetchAll must not run when earlier rows still fill a page")
		return nil, nil
	})
	if err != nil || len(out) != 2 {
		t.Fatalf("trailing group must be withheld when page stays full, got %v err=%v", out, err)
	}
	// Page solely of the tie group: full group fetched.
	rows = []row{{2, "b"}, {2, "c"}}
	soleAll := append([]row{{2, "b"}, {2, "c"}}, extra...)
	out, err = completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) { return soleAll, nil })
	if err != nil || len(out) != len(soleAll) {
		t.Fatalf("sole tie group must be fetched whole, got %d err=%v", len(out), err)
	}
	// Within cap: merged normally.
	rows = []row{{1, "a"}, {2, "b"}}
	out, err = completePullTie(rows, []row{{2, "b"}, {2, "c"}}, limit, tsOf, keyOf, nil)
	if err != nil || len(out) != 3 {
		t.Fatalf("within-cap tie merge broken: %v err=%v", out, err)
	}
}
