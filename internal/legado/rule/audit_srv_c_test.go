package rule

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAuditSrvC_S6_07_TemplateDepthBounded(t *testing.T) {
	expr := strings.Repeat("java.timeFormat(", 100) + "1700000000000" + strings.Repeat(")", 100)
	a := NewAnalyzer(Context{})
	_, err := a.renderTemplate(context.Background(), "{{"+expr+"}}", "")
	if !errors.Is(err, ErrMaxEvalDepth) {
		t.Fatalf("expected ErrMaxEvalDepth, got %v", err)
	}
}

func TestAuditSrvC_S6_08_MultiLineCustomURLPreserved(t *testing.T) {
	raw := "https://example.com/toc,{\n  \"method\": \"POST\",\n  \"body\": \"page=2\"\n}\nhttps://example.com/toc,{\n  \"method\": \"POST\",\n  \"body\": \"page=3\"\n}"
	urls := stringList(raw, true)
	if len(urls) != 2 {
		t.Fatalf("expected 2 custom URLs, got %d: %#v", len(urls), urls)
	}
	want0 := `https://example.com/toc,{"body":"page=2","method":"POST"}`
	want1 := `https://example.com/toc,{"body":"page=3","method":"POST"}`
	if urls[0] != want0 || urls[1] != want1 {
		t.Fatalf("unexpected compact custom URLs: %#v", urls)
	}
}
