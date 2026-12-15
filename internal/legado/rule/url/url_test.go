package urlrule_test

import (
	"testing"

	urlrule "bookroom/internal/legado/rule/url"
)

// regression: preserve string literals inside loose attribute JSON
func TestNormalizeLooseAttributeJSONPreservesStrings(t *testing.T) {
	t.Parallel()

	raw := `,{"js":"var x={a:1,b:2}; var s='hello';","method":"POST"}`
	parsed := urlrule.ParseCustom("https://example.com/search" + raw)
	if parsed.URL != "https://example.com/search" {
		t.Fatalf("unexpected URL: %q", parsed.URL)
	}
	if got := parsed.Attribute["js"]; got != "var x={a:1,b:2}; var s='hello';" {
		t.Fatalf("js string corrupted: %q", got)
	}
	if got := parsed.Attribute["method"]; got != "POST" {
		t.Fatalf("method = %v, want POST", got)
	}

	loose := `,{method:'POST',body:'{a:1}',headers:{Referer:'https://a.test'}}`
	parsedLoose := urlrule.ParseCustom("https://example.com/api" + loose)
	if parsedLoose.Attribute["method"] != "POST" {
		t.Fatalf("loose method = %v, want POST", parsedLoose.Attribute["method"])
	}
	if parsedLoose.Attribute["body"] != "{a:1}" {
		t.Fatalf("loose body = %v, want {a:1}", parsedLoose.Attribute["body"])
	}
	hdrs, ok := parsedLoose.Attribute["headers"].(map[string]any)
	if !ok || hdrs["Referer"] != "https://a.test" {
		t.Fatalf("loose headers = %#v, want Referer=https://a.test", parsedLoose.Attribute["headers"])
	}
}

func TestReplacePagePlaceholdersMultiPageList(t *testing.T) {
	t.Parallel()
	template := "https://example.com/list/<1,2,3>?p={{page}}"
	cases := map[int]string{
		1: "https://example.com/list/1?p={{page}}",
		2: "https://example.com/list/2?p={{page}}",
		3: "https://example.com/list/3?p={{page}}",
		9: "https://example.com/list/3?p={{page}}",
	}
	for page, want := range cases {
		if got := urlrule.ReplacePagePlaceholders(template, page); got != want {
			t.Fatalf("page %d: got %q, want %q", page, got, want)
		}
	}
	if got := urlrule.ReplacePagePlaceholders("https://example.com/<js>", 2); got != "https://example.com/<js>" {
		t.Fatalf("non page-list token changed: %q", got)
	}
}
