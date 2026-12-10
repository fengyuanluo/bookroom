package rule_test

import (
	"context"
	"strings"
	"testing"

	"bookroom/internal/legado/rule"
)

func TestXPathFormsAndFunctionDispatch(t *testing.T) {
	ctx := context.Background()
	a := rule.NewAnalyzer(rule.Context{})
	doc := `<html><body>
		<div class="box"><h1>My Book</h1><span>AuthorA</span></div>
		<div class="box"><h1>Second</h1><span>AuthorB</span></div>
		<ul><li>Item1</li><li>Item2</li><li>Item3</li></ul>
		<p>  spaced   text  </p>
	</body></html>`

	cases := []struct {
		rule string
		want string
	}{
		{`(//div[@class="box"])[1]/h1/text()`, "My Book"},
		{`(//div[@class="box"])[2]/span/text()`, "AuthorB"},
		{`@xpath:(//ul/li)[2]/text()`, "Item2"},
		{`string(//h1)`, "My Book"},
		{`count(//ul/li)`, "3"},
		{`normalize-space(//p)`, "spaced text"},
		{`contains(//h1, 'Book')`, "true"},
		{`starts-with(//h1, 'My')`, "true"},
		{`concat(//h1, '-', //span)`, "My Book-AuthorA"},
	}

	for _, tc := range cases {
		got, err := a.GetString(ctx, tc.rule, doc)
		if err != nil {
			t.Fatalf("rule %q failed: %v", tc.rule, err)
		}
		if got != tc.want {
			t.Fatalf("rule %q = %q, want %q", tc.rule, got, tc.want)
		}
	}

	// Chaining GetElements(XPath) -> GetString(relative XPath) on *html.Node items.
	elems, err := a.GetElements(ctx, `(//div[@class="box"])`, doc)
	if err != nil || len(elems) != 2 {
		t.Fatalf("GetElements xpath failed: len=%d err=%v", len(elems), err)
	}
	got, err := a.GetString(ctx, `./span/text()`, elems[1])
	if err != nil || got != "AuthorB" {
		t.Fatalf("relative xpath on element failed: got=%q err=%v", got, err)
	}
}

func TestJSONPathSingleQuotedKeysNegativeIndicesAndErrors(t *testing.T) {
	ctx := context.Background()
	a := rule.NewAnalyzer(rule.Context{})
	payload := `{
		"data": {
			"book-name": "Deep Space",
			"items": [
				{"title": "First", "tags": ["a", "b"]},
				{"title": "Middle", "tags": ["c", "d"]},
				{"title": "Last", "tags": ["e", "z"]}
			]
		}
	}`

	cases := []struct {
		rule string
		want string
	}{
		{`$['data']['book-name']`, "Deep Space"},
		{`$['data']['items'][0]['title']`, "First"},
		{`$.data.['book-name']`, "Deep Space"},
		{`$.data.items[-1].title`, "Last"},
		{`$.data.items[-2].title`, "Middle"},
		{`$..[-1]`, "{\"tags\":[\"e\",\"z\"],\"title\":\"Last\"}\nb\nd\nz"},
		{`$['data']['items'][-1]['tags'][-1]`, "z"},
		{`$.data.missing`, ""},
		{`$.data.missing || $.data['book-name']`, "Deep Space"},
		{`$.data.items[-99].title`, ""},
	}
	for _, tc := range cases {
		got, err := a.GetString(ctx, tc.rule, payload)
		if err != nil {
			t.Fatalf("jsonpath %q failed: %v", tc.rule, err)
		}
		if got != tc.want {
			t.Fatalf("jsonpath %q = %q, want %q", tc.rule, got, tc.want)
		}
	}

	// Genuine syntax/traversal errors must NOT be swallowed (even in || chains).
	for _, bad := range []string{
		`$['data`,
		`$.data.items.length`,
		`$.data.items.length || $.data['book-name']`,
	} {
		if _, err := a.GetString(ctx, bad, payload); err == nil {
			t.Fatalf("expected explicit error for bad jsonpath %q, got nil", bad)
		}
	}
}

func TestGetElementsListDirectionRegexPrefixVarsAndSecondaryRules(t *testing.T) {
	ctx := context.Background()
	html := `<html><body>
		<div class="card"><span class="name">Alpha</span><a href="/1">One</a></div>
		<div class="card"><span class="name">Beta</span><a href="/2">Two</a></div>
	</body></html>`

	a := rule.NewAnalyzer(rule.Context{
		Script: stubScript{fn: func(_ context.Context, code string, _ any) (any, error) {
			if code == "'Alpha'.toUpperCase()" {
				return "ALPHA", nil
			}
			return code, nil
		}},
	})

	// BRS-LEG-012: GetElements strips -/+ and reverses consistently.
	revElems, err := a.GetElements(ctx, "-div.card", html)
	if err != nil || len(revElems) != 2 {
		t.Fatalf("GetElements(-div.card) failed: len=%d err=%v", len(revElems), err)
	}
	firstTitle, err := a.GetString(ctx, ".name@text", revElems[0])
	if err != nil || firstTitle != "Beta" {
		t.Fatalf("expected reversed first item Beta, got %q err=%v", firstTitle, err)
	}

	fwdElems, err := a.GetElements(ctx, "+div.card", html)
	if err != nil || len(fwdElems) != 2 {
		t.Fatalf("GetElements(+div.card) failed: len=%d err=%v", len(fwdElems), err)
	}
	fwdTitle, _ := a.GetString(ctx, ".name@text", fwdElems[0])
	if fwdTitle != "Alpha" {
		t.Fatalf("expected forward first item Alpha, got %q", fwdTitle)
	}

	// BRS-LEG-013: :regex allInOne prefix in GetString & GetStringList.
	if got, err := a.GetString(ctx, `:href="/(\d+)"`, html); err != nil || got != "1" {
		t.Fatalf(":regex GetString failed: got=%q err=%v", got, err)
	}
	if list, err := a.GetStringList(ctx, `:(\d+)-(\d+)`, "id=10-20"); err != nil || len(list) != 2 || list[0] != "10" || list[1] != "20" {
		t.Fatalf(":regex GetStringList failed: list=%v err=%v", list, err)
	}

	// BRS-LEG-015: @put-only returns "" and {{@get:{k}}} resolves cleanly.
	putOnly, err := a.GetString(ctx, `@put:{title:".name@text"}`, html)
	if err != nil || putOnly != "" {
		t.Fatalf("@put-only expected empty string, got %q err=%v", putOnly, err)
	}
	gotVar, err := a.GetString(ctx, `{{@get:{title}}}`, html)
	if err != nil || gotVar != "Alpha\nBeta" {
		t.Fatalf("{{@get:{title}}} failed: got=%q err=%v", gotVar, err)
	}
	gotMixed, err := a.GetString(ctx, `@put:{first:"div.card.0@.name@text"}name={{@get:{first}}}`, html)
	if err != nil || gotMixed != "name=Alpha" {
		t.Fatalf("@put + {{@get}} failed: got=%q err=%v", gotMixed, err)
	}
	gotJSWrapped, err := a.GetString(ctx, `@put:{first:"div.card.0@.name@text"}{{'@get:{first}'.toUpperCase()}}`, html)
	if err != nil || gotJSWrapped != "ALPHA" {
		t.Fatalf("{{'@get:{first}'.toUpperCase()}} failed: got=%q err=%v", gotJSWrapped, err)
	}

	// BRS-LEG-016: unchainable extractors error explicitly & @@ secondary dispatch works.
	for _, bad := range []string{
		`div.card@html@text`,
		`div.card@text@text`,
		`@html@text`,
		`@text@text`,
	} {
		if _, err := a.GetString(ctx, bad, html); err == nil {
			t.Fatalf("expected explicit error for unchainable extractor %q", bad)
		}
	}

	for _, tc := range []struct {
		rule  string
		input any
		want  string
	}{
		{`@@div.card.0@.name@text`, html, "Alpha"},
		{`div.card.1@@span.name@text`, html, "Beta"},
		{`div.card.0@html@@a@href`, html, "/1"},
		{`//div[@class="card"][2]@@a@text`, html, "Two"},
		{`$.data@@$.name`, `{"data":{"name":"JsonSecondary"}}`, "JsonSecondary"},
	} {
		got, err := a.GetString(ctx, tc.rule, tc.input)
		if err != nil || !strings.Contains(got, tc.want) {
			t.Fatalf("secondary rule %q failed: got=%q want=%q err=%v", tc.rule, got, tc.want, err)
		}
	}
}
