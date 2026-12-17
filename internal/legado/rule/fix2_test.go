package rule_test

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"bookroom/internal/legado/rule"
	"bookroom/internal/legado/rule/regex"
	"bookroom/internal/legado/rule/xpath"
)

// F-11/F-42: rule-layer regex replacement expansion is bounded.
func TestFix2RuleRegexReplaceBounded(t *testing.T) {
	input := strings.Repeat("x", 100<<10)
	out, err := regex.Replace(input, "x", strings.Repeat("y", 60<<10), false)
	if err == nil {
		t.Fatalf("expected expansion error, got output len %d", len(out))
	}
	if out != input {
		t.Fatal("oversized replacement must return input unchanged")
	}
	// Backref replacement still works on the regexp2 path.
	out, err = regex.Replace("a12b", `(?<=a)(\d+)`, "[$1]", false)
	if err != nil || out != "a[12]b" {
		t.Fatalf("regexp2 backref replace: %q %v", out, err)
	}
}

// F-42/F-46: oversized XPath expression rejected before evaluation.
func TestFix2XPathLengthCap(t *testing.T) {
	a, err := xpath.New("<html><body><p>hi</p></body></html>")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Strings("//" + strings.Repeat("div/", 3000) + "p"); err == nil {
		t.Fatal("expected xpath length rejection")
	}
}

// F-46: selection tokens are unregistered so dead DOM trees can be GC'd.
func TestFix2SelectionRegistryUnregister(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><p>x</p></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	token := rule.RegisterSelection(doc.Selection)
	if token == "" {
		t.Fatal("empty token")
	}
	if rule.SelectionFromToken(token) == nil {
		t.Fatal("registered selection missing")
	}
	rule.UnregisterSelectionToken(token)
	if rule.SelectionFromToken(token) != nil {
		t.Fatal("unregistered selection still present")
	}
	rule.UnregisterSelectionToken(token)
	rule.UnregisterSelectionToken("")
	runtime.KeepAlive(doc)
}

// F-11/F-42: streaming std replace preserves regexp.ReplaceAll semantics for
// empty and zero-width matches and firstOnly.
func TestFix2RuleRegexReplaceZeroWidthAndFirstOnly(t *testing.T) {
	out, err := regex.Replace("abc", "", "X", false)
	if err != nil || out != "XaXbXcX" {
		t.Fatalf("empty pattern replace = %q, %v", out, err)
	}
	out, err = regex.Replace("abc", `b*`, "X", false)
	if err != nil || out != "XaXcX" {
		t.Fatalf("b* replace = %q, %v", out, err)
	}
	out, err = regex.Replace("abc", `^`, "X", true)
	if err != nil || out != "Xabc" {
		t.Fatalf("^ firstOnly replace = %q, %v", out, err)
	}
	out, err = regex.Replace("foo bar foo", `foo`, "X", true)
	if err != nil || out != "X bar foo" {
		t.Fatalf("firstOnly replace = %q, %v", out, err)
	}
}

// F-42: element list capped.
func TestFix2AnalyzerElementCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("<html><body>")
	for i := 0; i < 21000; i++ {
		fmt.Fprintf(&b, "<div class=\"item\">%d</div>", i)
	}
	b.WriteString("</body></html>")
	an := rule.NewAnalyzer(rule.Context{BaseURL: "https://x.example/"})
	elems, err := an.GetElements(context.Background(), ".item", b.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(elems) > 20000 {
		t.Fatalf("elements %d exceeds cap", len(elems))
	}
}
