package legado

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"bookroom/internal/store"
)

func TestAuditSrvC_ReplaceRulesPaginationStoreAndChapterEmpty(t *testing.T) {
	// S6-02/E1-01: skip @js:/<js>, unescape \n, parse inline foo##bar correctly.
	got := ApplyReplaceRules("第1章 AD", []ReplaceRule{
		{Pattern: "第(.+?)章", Replacement: "@js:result.toUpperCase()", IsEnabled: true, IsRegex: true, ScopeContent: true},
		{Pattern: "AD", Replacement: "<js>result</js>", IsEnabled: true, IsRegex: false, ScopeContent: true},
	}, false, "https://example.com")
	if strings.Contains(got, "@js:") || strings.Contains(got, "<js>") {
		t.Fatalf("script replacement leaked into text: %q", got)
	}
	if got2 := ApplyReplaceRules("a-b", []ReplaceRule{{Pattern: "-", Replacement: `\n`, IsEnabled: true, IsRegex: true, ScopeContent: true}}, false, ""); got2 != "a\nb" {
		t.Fatalf("expected unescaped newline, got %q", got2)
	}
	if got3 := applyInlineReplaceRegex("hello bar world foo", "foo##bar"); got3 != "hello bar world bar" {
		t.Fatalf("inline replace misparsed foo##bar: %q", got3)
	}

	// S6-14: strict scope matching.
	if ruleMatchesScope(ReplaceRule{Scope: "only-this.example"}, "") {
		t.Fatalf("scoped rule matched empty sourceScope")
	}
	if !ruleMatchesScope(ReplaceRule{ExcludeScope: "novel"}, "https://my-novel-site.example/book/1") {
		t.Fatalf("ExcludeScope substring-matched unrelated host")
	}

	// BR-XST-006: IsInvalidGroupToken recognizes all check failure/empty-rule/exception markers.
	for _, tok := range []string{"搜索链接规则为空", "发现规则为空", "搜索检查异常", "发现检查异常", "搜索正文失效", "校验超时"} {
		if !IsInvalidGroupToken(tok) {
			t.Fatalf("IsInvalidGroupToken missed %q", tok)
		}
	}

	// S6-08: ordered DFS sub-page pagination.
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/ch1":
			fmt.Fprintf(w, `<div id="c">P1</div><a class="n" href="%s/p2">2</a><a class="n" href="%s/p3">3</a>`, srv.URL, srv.URL)
		case "/p2":
			fmt.Fprintf(w, `<div id="c">P2</div><a class="n" href="%s/p2a">2a</a>`, srv.URL)
		case "/p2a":
			_, _ = w.Write([]byte(`<div id="c">P2A</div>`))
		case "/p3":
			_, _ = w.Write([]byte(`<div id="c">P3</div>`))
		case "/empty":
			_, _ = w.Write([]byte(`<div class="notice">busy</div>`))
		case "/huge.json":
			var gz bytes.Buffer
			gw := gzip.NewWriter(&gz)
			_, _ = gw.Write([]byte(`["`))
			_, _ = gw.Write(bytes.Repeat([]byte("a"), 18<<20))
			_, _ = gw.Write([]byte(`"]`))
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gz.Bytes())
		}
	}))
	defer srv.Close()

	eng := NewEngine(nil)
	eng.SetAllowLoopbackForTest(true)
	src := &BookSource{
		SourceID:       "dfs",
		BookSourceURL:  srv.URL,
		BookSourceName: "dfs",
		Enabled:        true,
		RuleContent:    &ContentRule{Content: "#c@text", NextContentURL: "a.n@href"},
	}
	text, err := eng.Chapter(context.Background(), src, srv.URL+"/ch1", srv.URL+"/ch2")
	if err != nil || text != "P1\n\nP2\n\nP2A\n\nP3" {
		t.Fatalf("ordered DFS pagination failed: text=%q err=%v", text, err)
	}

	// S7-01: empty chapter returns retryable UpstreamProblem chapter_empty.
	_, err = eng.Chapter(context.Background(), src, srv.URL+"/empty", "")
	var prob *UpstreamProblem
	if !errors.As(err, &prob) || prob.Code != ErrEmptyChapterContent.Error() {
		t.Fatalf("expected chapter_empty UpstreamProblem, got %v", err)
	}

	// S7-10: MaxBodyBytes / import-preview 16 MiB cap enforced inside engine.
	if _, err := eng.FetchRuleSub(context.Background(), RuleSub{Name: "import-preview", URL: srv.URL + "/huge.json", MaxBodyBytes: 16 << 20}); err == nil {
		t.Fatalf("expected 18 MiB RuleSub to be rejected under 16 MiB MaxBodyBytes")
	}

	// S6-13: store dedup, manual source protection, pattern size cap, chunked IN queries.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "audit-c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repo := NewRepo(st, nil)

	rrSub, err := repo.UpsertRuleSub(ctx, RuleSub{Name: "rr", URL: srv.URL + "/rr", Type: 3})
	if err != nil {
		t.Fatal(err)
	}
	rr1 := `[{"name":"NoID","pattern":"foo","replacement":"bar","isEnabled":true,"scopeContent":true}]`
	if _, err := repo.RefreshRuleSubConditionalWithOptions(ctx, rrSub.ID, func(context.Context, RuleSub) (RuleSubFetchResult, error) {
		return RuleSubFetchResult{Raw: []byte(rr1)}, nil
	}, RuleSubRefreshOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RefreshRuleSubConditionalWithOptions(ctx, rrSub.ID, func(context.Context, RuleSub) (RuleSubFetchResult, error) {
		return RuleSubFetchResult{Raw: []byte(rr1 + "\n")}, nil
	}, RuleSubRefreshOptions{}); err != nil {
		t.Fatal(err)
	}
	if rules, err := repo.ListReplaceRules(ctx, false); err != nil || len(rules) != 1 {
		t.Fatalf("expected 1 deduped replace rule, got len=%d err=%v", len(rules), err)
	}

	manual, err := repo.UpsertSource(ctx, BookSource{BookSourceURL: "https://manual-protected.example", BookSourceName: "Manual", Enabled: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	srcSub, err := repo.UpsertRuleSub(ctx, RuleSub{Name: "s", URL: srv.URL + "/s", Type: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RefreshRuleSubConditionalWithOptions(ctx, srcSub.ID, func(context.Context, RuleSub) (RuleSubFetchResult, error) {
		return RuleSubFetchResult{Raw: []byte(`[{"bookSourceUrl":"https://manual-protected.example","bookSourceName":"Hijacked","enabled":true}]`)}, nil
	}, RuleSubRefreshOptions{}); err != nil {
		t.Fatal(err)
	}
	if after, err := repo.GetSource(ctx, manual.SourceID); err != nil || after.BookSourceName != "Manual" || after.SubID != "" {
		t.Fatalf("manual source was hijacked: %+v err=%v", after, err)
	}

	saved, itemErrs, cerr := repo.CommitReplaceRuleImport(ctx, []ReplaceRule{{Name: "big", Pattern: strings.Repeat("x", maxReplacePatternBytes+1), IsEnabled: true}}, "", false)
	if cerr == nil && (len(saved) > 0 || len(itemErrs) == 0) {
		t.Fatalf("oversized pattern should be rejected in CommitReplaceRuleImport")
	}

	ids := make([]string, 2000)
	for i := range ids {
		ids[i] = fmt.Sprintf("id_%d", i)
	}
	if _, err := repo.ListSourcesByIDs(ctx, ids); err != nil {
		t.Fatalf("chunked ListSourcesByIDs failed: %v", err)
	}
	if _, err := repo.ListReplaceRulesByIDs(ctx, ids); err != nil {
		t.Fatalf("chunked ListReplaceRulesByIDs failed: %v", err)
	}
}
