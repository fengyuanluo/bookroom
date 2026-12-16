package rule

import (
	"crypto/rand"
	"encoding/hex"
	"sync"

	"github.com/PuerkitoBio/goquery"
)

// Selection tokens let the script layer hand a DOM selection to JS without
// exposing the Go pointer (F-46). JS sees only an opaque random token;
// host code resolves it through this registry. The registry is bounded and
// evicts oldest-first.
const maxRegisteredSelections = 4096

var selectionRegistry = struct {
	sync.Mutex
	byToken map[string]*goquery.Selection
	order   []string
}{byToken: map[string]*goquery.Selection{}}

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
	selectionRegistry.byToken[token] = sel
	selectionRegistry.order = append(selectionRegistry.order, token)
	for len(selectionRegistry.order) > maxRegisteredSelections {
		oldest := selectionRegistry.order[0]
		selectionRegistry.order = selectionRegistry.order[1:]
		delete(selectionRegistry.byToken, oldest)
	}
	return token
}

// SelectionFromToken resolves a token previously returned by
// RegisterSelection, or nil.
func SelectionFromToken(token string) *goquery.Selection {
	if token == "" {
		return nil
	}
	selectionRegistry.Lock()
	defer selectionRegistry.Unlock()
	return selectionRegistry.byToken[token]
}
