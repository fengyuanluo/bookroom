package rule_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/rule"
)

// GetURL must never fabricate a page URL for JSONPath rules or JSON input, and must keep
// Legado's HTML-relative fallback for HTML sources.
func TestGetURLJSONPathDoesNotFallBackToPageURL(t *testing.T) {
	ctx := context.Background()
	htmlInput := `<html><body><a href="/book/1">书</a></body></html>`

	t.Run("jsonpath_missing_field_is_empty", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{BaseURL: "https://api.example.com/search?q=x", RedirectURL: "https://api.example.com/search?q=x"})
		got, err := a.GetURL(ctx, "$.coverUrl", map[string]any{"name": "书"})
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("json_input_with_non_jsonpath_rule_is_empty", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{BaseURL: "https://api.example.com/search?q=x"})
		got, err := a.GetURL(ctx, "@href", map[string]any{"href": ""})
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("empty_rule_is_empty", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{BaseURL: "https://www.example.com/page"})
		got, err := a.GetURL(ctx, "", htmlInput)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("html_relative_rule_keeps_page_fallback", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{BaseURL: "https://www.example.com/page"})
		got, err := a.GetURL(ctx, ".missing@href", htmlInput)
		require.NoError(t, err)
		require.Equal(t, "https://www.example.com/page", got)
	})

	t.Run("html_absolute_rule_resolves", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{BaseURL: "https://www.example.com/page", RedirectURL: "https://www.example.com/page"})
		got, err := a.GetURL(ctx, "a@href", htmlInput)
		require.NoError(t, err)
		require.Equal(t, "https://www.example.com/book/1", got)
	})
}
