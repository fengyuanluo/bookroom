package rule

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"weak"

	"github.com/PuerkitoBio/goquery"
)

// Selection tokens let the script layer hand a DOM selection to JS without
// exposing the Go pointer (F-46). JS sees only an opaque random token;
// host code resolves it through this registry. Entries hold weak references
// so a dead selection/DOM tree is never pinned by the registry, and evals
// unregister their tokens explicitly on completion. The registry is bounded
// and evicts oldest-first as a fallback.
const maxRegisteredSelections = 4096

type selectionEntry struct {
	sel weak.Pointer[goquery.Selection]
}

var selectionRegistry = struct {
	sync.Mutex
	byToken map[string]selectionEntry
	order   []string
}{byToken: map[string]selectionEntry{}}

// RegisterSelection stores sel and returns its opaque token.
func RegisterSelection(sel *goquery.Selection) string {
	if sel == nil {
		return ""
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	token := hex.EncodeToString(raw[:])
	selectionRegistry.Lock()
	defer selectionRegistry.Unlock()
	selectionRegistry.byToken[token] = selectionEntry{sel: weak.Make(sel)}
	selectionRegistry.order = append(selectionRegistry.order, token)
	for len(selectionRegistry.order) > maxRegisteredSelections {
		oldest := selectionRegistry.order[0]
		selectionRegistry.order = selectionRegistry.order[1:]
		delete(selectionRegistry.byToken, oldest)
	}
	return token
}

// UnregisterSelectionToken removes token from the registry so dead DOM trees
// become GC-eligible immediately when an eval or PageSession closes.
func UnregisterSelectionToken(token string) {
	if token == "" {
		return
	}
	selectionRegistry.Lock()
	defer selectionRegistry.Unlock()
	if _, ok := selectionRegistry.byToken[token]; !ok {
		return
	}
	delete(selectionRegistry.byToken, token)
	for i, t := range selectionRegistry.order {
		if t == token {
			selectionRegistry.order = append(selectionRegistry.order[:i], selectionRegistry.order[i+1:]...)
			break
		}
	}
}

// SelectionFromToken resolves a token previously returned by
// RegisterSelection, or nil.
func SelectionFromToken(token string) *goquery.Selection {
	if token == "" {
		return nil
	}
	selectionRegistry.Lock()
	defer selectionRegistry.Unlock()
	entry, ok := selectionRegistry.byToken[token]
	if !ok {
		return nil
	}
	sel := entry.sel.Value()
	if sel == nil {
		delete(selectionRegistry.byToken, token)
	}
	return sel
}
