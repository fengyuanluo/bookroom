package rule_test

import (
	"context"
	"strings"
	"testing"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/rule"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/legado/platform/apperr"
)

type stubScript struct {
	fn func(ctx context.Context, script string, input any) (any, error)
}

func (s stubScript) Eval(ctx context.Context, script string, input any) (any, error) {
	return s.fn(ctx, script, input)
}

type nativeWrapper struct {
	v any
}

func (n nativeWrapper) Export() any { return n.v }

func TestRuleEngineUpgrades(t *testing.T) {
	ctx := context.Background()

	t.Run("NativeObject JS-object chaining and jsonpath regex filter", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{
			Script: stubScript{fn: func(_ context.Context, _ string, _ any) (any, error) {
				return nativeWrapper{v: map[string]any{
					"items": []any{
						map[string]any{"name": "KeepMe", "tag": "vip-1"},
						map[string]any{"name": "SkipMe", "tag": "free"},
					},
				}}, nil
			}},
		})
		got, err := a.GetString(ctx, `<js>ignored</js>@$.items[?(@.tag=~/vip-\d+/)].name`, "raw")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "KeepMe" {
			t.Fatalf("expected KeepMe, got %q", got)
		}
	})

	t.Run("detects webjs and webView as unsupported_browser_capability", func(t *testing.T) {
		a := rule.NewAnalyzer(rule.Context{})
		for _, r := range []string{"@webjs:alert(1)", "<webjs>document.body</webjs>"} {
			_, err := a.GetString(ctx, r, "<html></html>")
			ae, ok := apperr.As(err)
			if !ok || ae.Code != apperr.CodeUnsupportedBrowserCapability {
				t.Fatalf("expected unsupported_browser_capability for %q, got %v", r, err)
			}
		}

		for _, u := range []string{
			`https://example.com/a,{"webView":true}`,
			`https://example.com/a,{"webJs":"console.log(1)"}`,
			`<webjs>foo</webjs>`,
		} {
			_, err := urlrule.BuildRequest(ctx, u, "", domain.FetchRequest{}, nil)
			ae, ok := apperr.As(err)
			if !ok || ae.Code != apperr.CodeUnsupportedBrowserCapability {
				t.Fatalf("expected unsupported_browser_capability for %q, got %v", u, err)
			}
		}
	})

	t.Run("supports HEAD method, UrlOption.type, +/- reverse, bookUrlPattern", func(t *testing.T) {
		req, err := urlrule.BuildRequest(ctx, `https://example.com/dl,{"method":"head","type":"epub"}`, "", domain.FetchRequest{}, nil)
		if err != nil {
			t.Fatalf("BuildRequest: %v", err)
		}
		if req.Method != "HEAD" || req.FileType != "epub" || !req.EncodeBodyAsHex {
			t.Fatalf("unexpected request: %+v", req)
		}

		cleaned, rev := rule.NormalizeListRule("-class.chapter@a")
		if !rev || cleaned != "class.chapter@a" {
			t.Fatalf("unexpected NormalizeListRule(-): %q %v", cleaned, rev)
		}
		cleaned, rev = rule.NormalizeListRule("+class.chapter@a")
		if rev || cleaned != "class.chapter@a" {
			t.Fatalf("unexpected NormalizeListRule(+): %q %v", cleaned, rev)
		}

		matched, err := rule.MatchesBookURLPattern(`^https://example\.com/book/\d+$`, "https://example.com/book/123")
		if err != nil || !matched {
			t.Fatalf("expected bookUrlPattern match, got %v, %v", matched, err)
		}
	})
}

// regression: UTF-8 Turkish capital dotted I slicing in embedded JS splitter
func TestSplitEmbeddedJSRulesWithUTF8TurkishI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := rule.NewAnalyzer(rule.Context{
		Script: stubScript{fn: func(_ context.Context, script string, _ any) (any, error) {
			return script, nil
		}},
	})

	expr := "<js>" + strings.Repeat("İ", 20) + "</js>"
	out, err := a.GetString(ctx, expr, "body")
	if err != nil {
		t.Fatalf("GetString panicked/failed on Turkish İ: %v", err)
	}
	if out != strings.Repeat("İ", 20) {
		t.Fatalf("got %q, want 20x İ", out)
	}
}
