package kosync

import (
	"math"
	"strings"
	"testing"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// FuzzKosyncPureParsers fuzzes pure KOSync document, page-tuple, and author helpers (zero SQLite Tx).
func FuzzKosyncPureParsers(f *testing.F) {
	f.Add("0123456789abcdef0123456789abcdef", "[3,10]", "Lewis Carroll and John Tenniel", `["Alice","Bob"]`, "dev-1")
	f.Add("bad/doc:id with spaces", "[0,0]", "A、B", "not-json", "")
	f.Add(strings.Repeat("a", 129), "[1,100]", "Author & Co", `[]`, "KOReader")
	f.Add("filename.epub", `[-1, 100]`, "", "", "dev-2")

	f.Fuzz(func(t *testing.T, doc, pagesRaw, authors, authorsJSON, devID string) {
		if validDocument(doc) {
			if doc == "" || len(doc) > 128 || strings.ContainsAny(doc, ":/ \t\r\n") {
				t.Fatalf("validDocument accepted forbidden string %q", doc)
			}
		}

		if p := parsePages(&pagesRaw); p != nil {
			if len(p) != 2 || p[1] <= 0 || math.IsNaN(p[1]) {
				t.Fatalf("parsePages returned invalid slice %v for %q", p, pagesRaw)
			}
		}

		_ = firstAuthor(authors)
		_ = firstLibraryAuthor(authorsJSON)

		same := sameDevice(db.KosyncProgress{DeviceID: devID, Device: "KR"}, model.KosyncProgressIn{
			Device: "KR", DeviceId: &devID,
		})
		if !same {
			t.Fatalf("sameDevice rejected identical (deviceId=%q, device=KR)", devID)
		}
		if sameDevice(db.KosyncProgress{DeviceID: devID, Device: "KR"}, model.KosyncProgressIn{
			Device: "PB", DeviceId: nil,
		}) {
			t.Fatalf("sameDevice matched nil deviceId against mismatched device name for devID=%q", devID)
		}
	})
}
