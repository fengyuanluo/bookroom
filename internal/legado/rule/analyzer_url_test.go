package rule_test

import (
	"context"
	"strings"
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

func TestGetURLListNormalizationEntitiesAnchorsAndCustomURLs(t *testing.T) {
	ctx := context.Background()

	t.Run("skips_empty_anchors_javascript_unescapes_entities_and_dedups_in_order", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{
			BaseURL:     "https://www.example.com/post/3744.html",
			RedirectURL: "https://www.example.com/post/3744.html",
			Script: stubScript{fn: func(_ context.Context, _ string, _ any) (any, error) {
				return strings.Join([]string{
					"",
					"   ",
					"#",
					"  #top ",
					"javascript:void(0)",
					"/post/3744.html",
					"/post/3744.html?id=1&amp;page=2",
					"https://www.example.com/post/3744.html?id=1&page=2",
					"/post/3744.html?id=1&#38;page=3",
				}, "\n"), nil
			}},
		})
		got, err := a.GetURLList(ctx, "@js:ignored", "")
		require.NoError(t, err)
		require.Equal(t, []string{
			"https://www.example.com/post/3744.html",
			"https://www.example.com/post/3744.html?id=1&page=2",
			"https://www.example.com/post/3744.html?id=1&page=3",
		}, got)
	})

	t.Run("dropdown_option_rules_preserve_all_urls", func(t *testing.T) {
		doc := `<html><body>
			<select name="pageselect">
				<option value="/post/3744.html" selected="selected">1 - 50章</option>
				<option value="/post/3744_2.html">51 - 100章</option>
				<option value="/post/3744_3.html">101 - 117章</option>
				<option value="#">锚点</option>
				<option value="">空项</option>
			</select>
			<a class="onclick" href="/post/3744_2.html">下一页</a>
		</body></html>`
		a := rule.NewAnalyzer(rule.Context{
			BaseURL:     "http://www.qodown.com/post/3744.html",
			RedirectURL: "http://www.qodown.com/post/3744.html",
		})

		got, err := a.GetURLList(ctx, "option@value||text.下一页@href", doc)
		require.NoError(t, err)
		require.Equal(t, []string{
			"http://www.qodown.com/post/3744.html",
			"http://www.qodown.com/post/3744_2.html",
			"http://www.qodown.com/post/3744_3.html",
		}, got)

		gotSkipFirst, err := a.GetURLList(ctx, "option!0@value", doc)
		require.NoError(t, err)
		require.Equal(t, []string{
			"http://www.qodown.com/post/3744_2.html",
			"http://www.qodown.com/post/3744_3.html",
		}, gotSkipFirst)

		gotSelect, err := a.GetURLList(ctx, "tag.select@option@value", doc)
		require.NoError(t, err)
		require.Equal(t, got, gotSelect)
	})

	t.Run("preserves_multiline_custom_url_lists_and_single_pretty_custom_url", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{
			BaseURL:     "https://api.example.com/toc",
			RedirectURL: "https://api.example.com/toc",
			Script: stubScript{fn: func(_ context.Context, code string, _ any) (any, error) {
				switch code {
				case "multi":
					return "/api/toc,{\"method\":\"POST\",\"body\":\"page=1\"}\n/api/toc,{\"method\":\"POST\",\"body\":\"page=2\"}", nil
				case "mixed":
					return "/api/toc/1\n/api/toc,{\"method\":\"POST\",\"body\":\"page=2\"}", nil
				case "pretty":
					return "/api/toc,{\n  \"method\": \"POST\",\n  \"body\": \"page=2\"\n}", nil
				case "arr":
					return []any{
						"/api/toc,{\n\"method\":\"POST\",\n\"body\":\"page=1\"\n}",
						"/api/toc,{\"method\":\"POST\",\"body\":\"page=2\"}",
					}, nil
				default:
					return "", nil
				}
			}},
		})

		multi, err := a.GetURLList(ctx, "@js:multi", "")
		require.NoError(t, err)
		require.Equal(t, []string{
			`https://api.example.com/api/toc,{"body":"page=1","method":"POST"}`,
			`https://api.example.com/api/toc,{"body":"page=2","method":"POST"}`,
		}, multi)

		mixed, err := a.GetURLList(ctx, "@js:mixed", "")
		require.NoError(t, err)
		require.Equal(t, []string{
			`https://api.example.com/api/toc/1`,
			`https://api.example.com/api/toc,{"body":"page=2","method":"POST"}`,
		}, mixed)

		pretty, err := a.GetURLList(ctx, "@js:pretty", "")
		require.NoError(t, err)
		require.Equal(t, []string{
			`https://api.example.com/api/toc,{"body":"page=2","method":"POST"}`,
		}, pretty)

		arr, err := a.GetURLList(ctx, "@js:arr", "")
		require.NoError(t, err)
		require.Equal(t, []string{
			`https://api.example.com/api/toc,{"body":"page=1","method":"POST"}`,
			`https://api.example.com/api/toc,{"body":"page=2","method":"POST"}`,
		}, arr)
	})

	t.Run("jsonpath_download_urls_compat", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{
			BaseURL:     "https://files.example.com/book/9",
			RedirectURL: "https://files.example.com/book/9",
		})
		payload := `{"downloadUrls":["/dl/1?a=1&amp;b=2","#","/dl/2.epub","/dl/2.epub"]}`
		got, err := a.GetURLList(ctx, "$.downloadUrls[*]", payload)
		require.NoError(t, err)
		require.Equal(t, []string{
			"https://files.example.com/dl/1?a=1&b=2",
			"https://files.example.com/dl/2.epub",
		}, got)
	})
}
