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
	// Page: ts=1, ts=2 (trailing); tie group at ts=2 exceeds cap.
	rows := []row{{1, "a"}, {2, "b"}}
	extra := make([]row, 0, limit+maxPullTieExtra+1)
	for i := 0; i < limit+maxPullTieExtra+1; i++ {
		extra = append(extra, row{2, fmt.Sprintf("k%d", i)})
	}
	out, err := completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) {
		t.Fatal("fetchAll must not run when earlier timestamps exist")
		return nil, nil
	})
	if err != nil || len(out) != 1 || out[0].key != "a" {
		t.Fatalf("trailing group must be withheld, got %v err=%v", out, err)
	}
	// Page solely of the tie group: full group fetched.
	rows = []row{{2, "b"}, {2, "c"}}
	all := append([]row{{2, "b"}, {2, "c"}}, extra...)
	out, err = completePullTie(rows, extra, limit, tsOf, keyOf, func() ([]row, error) { return all, nil })
	if err != nil || len(out) != len(all) {
		t.Fatalf("sole tie group must be fetched whole, got %d err=%v", len(out), err)
	}
	// Within cap: merged normally.
	rows = []row{{1, "a"}, {2, "b"}}
	out, err = completePullTie(rows, []row{{2, "b"}, {2, "c"}}, limit, tsOf, keyOf, nil)
	if err != nil || len(out) != 3 {
		t.Fatalf("within-cap tie merge broken: %v err=%v", out, err)
	}
}
