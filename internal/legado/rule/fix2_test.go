package rule_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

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
