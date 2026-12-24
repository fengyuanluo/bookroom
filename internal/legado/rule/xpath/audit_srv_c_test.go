package xpath

import (
	"strings"
	"testing"
)

func TestAuditSrvC_S6_12_SelectNodesBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString("<html><body>")
	for i := 0; i < 12000; i++ {
		b.WriteString(`<p id="p">x</p>`)
	}
	b.WriteString("</body></html>")
	ad, err := New(b.String())
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := selectNodes(ad.doc, "//*|//@*")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) > maxXPathResults {
		t.Fatalf("selectNodes returned %d > maxXPathResults=%d", len(nodes), maxXPathResults)
	}
}
