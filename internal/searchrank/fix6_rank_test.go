package searchrank_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"bookroom/internal/searchrank"
)

// F-16: Fold fast path preserves normalization semantics.
func TestFix6FoldSemantics(t *testing.T) {
	cases := map[string]string{
		"三體·全集":             "三体 全集",
		"  Hello,  World! ": "hello world",
		"ＡＢＣ１２３":            "abc123",
		"already folded":    "already folded",
		"作者1":               "作者1",
		"tag1":              "tag1",
		"":                  "",
		"   ":               "",
		"a\tb\nc":           "a b c",
		"劉慈欣":               "刘慈欣",
		"Book 42":           "book 42",
	}
	for in, want := range cases {
		assert.Equal(t, want, searchrank.Fold(in), "Fold(%q)", in)
	}
}
