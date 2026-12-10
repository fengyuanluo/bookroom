package legado_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
	"bookroom/internal/store"
)

// TestThreeForkLegadoRealCorpusConformance verifies compatibility across representative real text
// BookSource patterns from LegadoTeam/legado, HapeLee/legado-with-MD3, and Luoyacheng/legado-E:
//   - Classic HTML chapter sources (class./tag./id., GBK charset, ##regex##, nextTocUrl, nextContentUrl)
//   - XPath HTML chapter sources (@XPath: / //)
//   - JSON API chapter & file sources (JSONPath + @put/@get + BookRoom-Search 7-source protocol)
//   - mainJs chapter + batch (getContentBatch + java.cacheContent) + file + loginUi sources
//   - Dynamic @js: exploreUrl emitting all 5 standard ExploreKind types + FlexChildStyle
//   - loginUi RowUI[] & action JS persisting cookies + variables
//   - RuleSub (type=0 BookSources, type=1 RSS safely skipped, type=3 ReplaceRules, + RuleSub.js)
//   - ReplaceRule RE2 fast-path, regexp2 lookahead fallback, and ReDoS timeout guard
//   - webView:true / java.webView() explicit 422 ErrUnsupportedBrowser
//   - SSRF untrusted loopback block vs trusted BOOKROOM_TRUSTED_SOURCE_HOSTS allowlist + UpstreamProblem
func TestThreeForkLegadoRealCorpusConformance(t *testing.T) {
	ctx := context.Background()

	gbkHTML, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(`<!doctype html><html><head><meta charset="gbk"></head><body>
		<div class="search-list">
			<div class="item"><h3 class="book-title"><a href="/gbk/book/1">凡人修仙传（精校）</a></h3><span class="author">作者：忘语</span><span class="cat">仙侠</span></div>
		</div>
	</body></html>`))
	require.NoError(t, err)

	pngHeader := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gbk/search":
			w.Header().Set("Content-Type", "text/html; charset=gbk")
			_, _ = w.Write(gbkHTML)
		case "/gbk/book/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<div id="info"><h1>凡人修仙传</h1><p class="auth">忘语</p><p class="intro">一个普通山村穷小子</p><a class="toc" href="/gbk/toc/1?p=1">目录</a></div>`)
		case "/gbk/toc/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.URL.Query().Get("p") == "1" {
				fmt.Fprint(w, `<ul class="chapters"><li><a href="/gbk/ch/1">第一章 七玄门</a></li></ul><a class="next-toc" href="/gbk/toc/1?p=2">下一页</a>`)
			} else {
				fmt.Fprint(w, `<ul class="chapters"><li><a href="/gbk/ch/2">第二章 墨大夫</a></li></ul>`)
			}
		case "/gbk/ch/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<div id="content"><p>韩立走进山谷。</p><p>广告请访问xxx.com</p></div><a class="next-page" href="/gbk/ch/1_2">下一页</a>`)
		case "/gbk/ch/1_2":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<div id="content"><p>第二页续文。</p></div>`)
		case "/xpath/search":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<section><article class="row"><a class="name" href="/xpath/b/9">诡秘之主</a><em class="writer">爱潜水的乌贼</em></article></section>`)
		case "/api/file/search":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"items":[{"id":"f99","name":"三体全集","author":"刘慈欣","kind":"科幻","bookUrl":"/api/file/book/f99","coverUrl":"/cover/raw"}]}`)
		case "/api/file/book/f99":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"三体全集","author":"刘慈欣","intro":"地球往事三部曲","downloadUrls":["/api/file/download/f99.epub"]}`)
		case "/api/mainjs/search":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"list":[{"name":"大道朝天","author":"猫腻","bookUrl":"/api/mainjs/book/1"}]}`)
		case "/api/mainjs/batch":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"c1":"第一段批量正文","c2":"第二段批量正文"}`)
		case "/api/login":
			w.Header().Add("Set-Cookie", "sid=tok_12345; Path=/")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		case "/api/problem":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":"quota_exhausted","detail":"zlib daily quota exhausted","remediation":"add another credential"}`)
		case "/cover/xor":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(pngHeader)
		case "/sub/wrapped.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"wrapped":[{"bookSourceUrl":%q,"bookSourceName":"订阅源A","bookSourceType":0,"enabled":true}]}`, "http://"+r.Host+"/sub-src-a")
		case "/sub/replace.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"name":"去广告","pattern":"广告.*","replacement":"","isEnabled":true,"isRegex":true,"scopeContent":true}]`)
		case "/sub/rss.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"sourceUrl":"https://rss.example.com","sourceName":"RSS"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	eng := legado.NewEngine([]string{u.Host})

	passed := 0
	total := 0
	runCase := func(name string, fn func(t *testing.T)) {
		total++
		ok := t.Run(name, fn)
		if ok {
			passed++
		}
	}

	// 1. Classic Legado GBK + class./tag./id. + ##regex## + multi-page TOC + multi-page Content + replaceRegex.
	runCase("1_classic_gbk_html_chapter_source", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:       "src_gbk",
			BookSourceURL:  srv.URL,
			BookSourceName: "经典GBK笔趣阁",
			BookSourceType: legado.SourceTypeText,
			IsTrusted:      true,
			SearchURL:      srv.URL + "/gbk/search?q={{key}}&p={{page}}",
			RuleSearch: &legado.SearchRule{
				BookList: "class.search-list@class.item",
				Name:     "class.book-title@tag.a@text##（精校）##",
				Author:   "class.author@text##^作者：##",
				Kind:     "class.cat@text",
				BookURL:  "class.book-title@tag.a@href",
			},
			RuleBookInfo: &legado.BookInfoRule{
				Name:   "id.info@tag.h1@text",
				Author: "id.info@class.auth@text",
				Intro:  "id.info@class.intro@text",
				TocURL: "id.info@class.toc@href",
			},
			RuleToc: &legado.TocRule{
				ChapterList: "class.chapters@tag.li",
				ChapterName: "tag.a@text",
				ChapterURL:  "tag.a@href",
				NextTocURL:  "class.next-toc@href",
			},
			RuleContent: &legado.ContentRule{
				Content:        "id.content@textNodes",
				NextContentURL: "class.next-page@href",
				ReplaceRegex:   "##广告请访问.*##",
			},
		}
		hits, err := eng.Search(ctx, src, "凡人", 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "凡人修仙传", hits[0].Name)
		assert.Equal(t, "忘语", hits[0].Author)

		info, err := eng.BookInfo(ctx, src, hits[0].BookURL)
		require.NoError(t, err)
		assert.Equal(t, "凡人修仙传", info.Name)
		assert.Contains(t, info.TocURL, "/gbk/toc/1?p=1")

		toc, err := eng.Toc(ctx, src, info.TocURL)
		require.NoError(t, err)
		require.Len(t, toc, 2, "must follow nextTocUrl across both pages")
		assert.Equal(t, "第一章 七玄门", toc[0].Title)
		assert.Equal(t, "第二章 墨大夫", toc[1].Title)

		txt, err := eng.Chapter(ctx, src, toc[0].URL, toc[1].URL)
		require.NoError(t, err)
		assert.Contains(t, txt, "韩立走进山谷")
		assert.Contains(t, txt, "第二页续文")
		assert.NotContains(t, txt, "广告请访问")
	})

	// 2. XPath HTML source.
	runCase("2_xpath_html_source", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:       "src_xpath",
			BookSourceURL:  srv.URL,
			BookSourceName: "XPath 书源",
			BookSourceType: legado.SourceTypeText,
			IsTrusted:      true,
			SearchURL:      srv.URL + "/xpath/search?k={{key}}",
			RuleSearch: &legado.SearchRule{
				BookList: "//article[@class='row']",
				Name:     "@XPath://a[@class='name']",
				Author:   "@XPath://em[@class='writer']",
				BookURL:  "@css:a.name@href",
			},
		}
		hits, err := eng.Search(ctx, src, "诡秘", 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "诡秘之主", hits[0].Name)
		assert.Equal(t, "爱潜水的乌贼", hits[0].Author)
	})

	// 3. File source (bookSourceType = 3) with JSONPath & downloadUrls.
	runCase("3_file_source_type3_jsonpath", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:       "src_file",
			BookSourceURL:  srv.URL,
			BookSourceName: "文件直链源",
			BookSourceType: legado.SourceTypeFile,
			IsTrusted:      true,
			SearchURL:      srv.URL + "/api/file/search?q={{key}}",
			RuleSearch: &legado.SearchRule{
				BookList: "$.items",
				Name:     "$.name",
				Author:   "$.author",
				Kind:     "$.kind",
				BookURL:  "$.bookUrl",
				CoverURL: "$.coverUrl",
			},
			RuleBookInfo: &legado.BookInfoRule{
				Name:         "$.name",
				Author:       "$.author",
				Intro:        "$.intro",
				DownloadURLs: "$.downloadUrls",
			},
		}
		hits, err := eng.Search(ctx, src, "三体", 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		info, err := eng.BookInfo(ctx, src, hits[0].BookURL)
		require.NoError(t, err)
		require.Len(t, info.DownloadURLs, 1)
		assert.Equal(t, srv.URL+"/api/file/download/f99.epub", info.DownloadURLs[0])
	})

	// 4. Legado mainJs chapter + getChapters + getContent(ch, book, nextUrl) + getContentBatch + java.cacheContent + loginUi().
	runCase("4_mainjs_full_contract_and_batch", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:       "src_mainjs",
			BookSourceURL:  srv.URL,
			BookSourceName: "MainJS 源",
			BookSourceType: legado.SourceTypeText,
			IsTrusted:      true,
			MainJS: fmt.Sprintf(`
function search(key, page) {
  var data = JSON.parse(java.ajax(%q + "/api/mainjs/search"));
  return data.list;
}
function getBookInfo(book) {
  return { name: "大道朝天", author: "猫腻", tocUrl: book.bookUrl };
}
function getChapters(book) {
  return [
    { title: "第一章", url: "c1" },
    { title: "第二章", url: "c2" }
  ];
}
function getContent(chapter, book, nextChapterUrl) {
  return "SINGLE:" + chapter.url + "|NEXT:" + nextChapterUrl;
}
function getContentBatch(chapters, book) {
  var map = JSON.parse(java.ajax(%q + "/api/mainjs/batch"));
  for (var i = 0; i < chapters.length; i++) {
    java.cacheContent(chapters[i].url, map[chapters[i].url]);
  }
  return {};
}
function loginUi() {
  return [{ name: "API Key", type: "password" }, { name: "登录", type: "button", action: "doLogin()" }];
}
function doLogin() {
  java.connect(%q + "/api/login");
  source.setVariable("logged_in");
  return "登录成功";
}
`, srv.URL, srv.URL, srv.URL),
			EnabledCookieJar: true,
		}
		hits, err := eng.Search(ctx, src, "大道", 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "大道朝天", hits[0].Name)

		toc, err := eng.Toc(ctx, src, hits[0].BookURL)
		require.NoError(t, err)
		require.Len(t, toc, 2)

		single, err := eng.Chapter(ctx, src, toc[0].URL, toc[1].URL)
		require.NoError(t, err)
		assert.Contains(t, single, "NEXT:")

		batch, err := eng.ChapterBatch(ctx, src, hits[0].BookURL, []legado.Chapter{
			{Index: 0, Title: "第一章", URL: "c1"},
			{Index: 1, Title: "第二章", URL: "c2"},
		})
		require.NoError(t, err)
		assert.Equal(t, "第一段批量正文", batch["c1"])
		assert.Equal(t, "第二段批量正文", batch["c2"])

		ui, err := eng.LoginUI(ctx, src)
		require.NoError(t, err)
		require.Len(t, ui.Rows, 2)
		assert.Equal(t, "password", ui.Rows[0].Type)

		actRes, err := eng.RunLoginAction(ctx, src, map[string]string{"API Key": "secret-k"}, "doLogin()")
		require.NoError(t, err)
		assert.Equal(t, "登录成功", actRes.Message)
		assert.Equal(t, "logged_in", actRes.State.Variables["_sourceVariable"])
		assert.Contains(t, actRes.State.Cookies[u.Hostname()], "sid=tok_12345")
	})

	// 5. Dynamic @js: exploreUrl emitting all 5 standard ExploreKind types + FlexChildStyle.
	runCase("5_dynamic_explore_five_types_and_flex", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:       "src_explore",
			BookSourceURL:  srv.URL,
			BookSourceName: "动态发现源",
			ExploreURL: `@js:JSON.stringify([
				{"title":"分类","type":"text","style":{"layout_flexBasisPercent":1}},
				{"title":"玄幻","url":"/cat/1?p={{page}}","type":"url","style":{"layout_flexBasisPercent":0.25}},
				{"title":"仅完本","type":"toggle","default":"false"},
				{"title":"排序","type":"select","chars":["热门","最新"]},
				{"title":"刷新","type":"button","action":"refresh()"}
			])`,
		}
		kinds, err := eng.ExploreKinds(ctx, src)
		require.NoError(t, err)
		require.Len(t, kinds, 5)
		assert.Equal(t, "text", kinds[0].Type)
		assert.Equal(t, "url", kinds[1].Type)
		assert.InDelta(t, 0.25, kinds[1].Style.LayoutFlexBasisPercent, 1e-6)
		assert.Equal(t, "toggle", kinds[2].Type)
		assert.Equal(t, "select", kinds[3].Type)
		assert.Equal(t, "button", kinds[4].Type)
	})

	// 6. coverDecodeJs execution.
	runCase("6_cover_decode_js", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:      "src_cov",
			BookSourceURL: srv.URL,
			IsTrusted:     true,
			CoverDecodeJS: `result`,
		}
		cov, err := eng.FetchCover(ctx, src, srv.URL+"/cover/xor")
		require.NoError(t, err)
		assert.Equal(t, "image/png", cov.ContentType)
		assert.Equal(t, base64.StdEncoding.EncodeToString(pngHeader), base64.StdEncoding.EncodeToString(cov.Data))
	})

	// 7. WebView / browser capability rejection -> 422 ErrUnsupportedBrowser.
	runCase("7_webview_rejected_422", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:      "src_wv",
			BookSourceURL: "https://example.com",
			SearchURL:     `https://example.com/s?q={{key}},{"webView":true}`,
		}
		_, err := eng.Search(ctx, src, "test", 1)
		require.ErrorIs(t, err, legado.ErrUnsupportedBrowser)
		assert.Equal(t, http.StatusUnprocessableEntity, legado.IsUnsupportedBrowserHTTPStatus(err))
	})

	// 8. SSRF isolation: untrusted source blocked on loopback; trusted source propagates UpstreamProblem.
	runCase("8_ssrf_and_upstream_problem", func(t *testing.T) {
		untrusted := &legado.BookSource{
			SourceID:      "src_untrusted",
			BookSourceURL: srv.URL,
			IsTrusted:     false,
			SearchURL:     srv.URL + "/api/file/search?q={{key}}",
		}
		_, err := eng.Search(ctx, untrusted, "test", 1)
		require.Error(t, err)
		assert.True(t, netutil.IsBlocked(err), "untrusted source must be blocked from loopback")

		trusted := &legado.BookSource{
			SourceID:      "src_trusted_prob",
			BookSourceURL: srv.URL,
			IsTrusted:     true,
			SearchURL:     srv.URL + "/api/problem?q={{key}}",
		}
		_, err = eng.Search(ctx, trusted, "test", 1)
		var prob *legado.UpstreamProblem
		require.ErrorAs(t, err, &prob)
		assert.Equal(t, "quota_exhausted", prob.Code)
		assert.Equal(t, http.StatusTooManyRequests, prob.Status)
	})

	// 9. ReplaceRule RE2 fast-path + regexp2 lookahead fallback + ReDoS timeout protection.
	runCase("9_replace_rules_re2_regexp2_redos", func(t *testing.T) {
		rules := []legado.ReplaceRule{
			{Name: "RE2", Pattern: `【广告.*?】`, Replacement: "", IsEnabled: true, IsRegex: true, ScopeContent: true},
			{Name: "Lookahead", Pattern: `(?<=正文)垃圾`, Replacement: "", IsEnabled: true, IsRegex: true, ScopeContent: true},
			{Name: "ReDoS", Pattern: `(a+)+$`, Replacement: "x", IsEnabled: true, IsRegex: true, ScopeContent: true, TimeoutMs: 50},
		}
		start := time.Now()
		cleaned := legado.ApplyReplaceRules("【广告测试】正文垃圾内容"+strings.Repeat("a", 30)+"!", rules, false, "example.com")
		assert.Less(t, time.Since(start), 2*time.Second, "ReDoS pattern must time out cleanly")
		assert.True(t, strings.HasPrefix(cleaned, "正文内容"))
	})

	// 10. RuleSub full lifecycle (type=0 with sub.js transform, type=3 ReplaceRule, type=1 RSS safely skipped, local enabled/state preserved).
	runCase("10_rule_sub_full_lifecycle", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "legado.db"))
		require.NoError(t, err)
		defer st.Close()
		repo := legado.NewRepo(st, []string{u.Host})

		sub0, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
			Name: "Wrapped Sources",
			URL:  srv.URL + "/sub/wrapped.json",
			Type: 0,
			JS:   `JSON.stringify(JSON.parse(result).wrapped)`,
		})
		require.NoError(t, err)
		n, err := repo.RefreshRuleSub(ctx, sub0.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, n)

		// Disable locally + store cookie; re-refresh must preserve local enabled=false & cookies!
		sources, err := repo.ListSources(ctx, false)
		require.NoError(t, err)
		require.Len(t, sources, 1)
		f := false
		_, err = repo.PatchSource(ctx, sources[0].SourceID, legado.SourcePatch{Enabled: &f})
		require.NoError(t, err)
		require.NoError(t, repo.UpdateSourceState(ctx, sources[0].SourceID, legado.SourceState{Cookies: map[string]string{"a": "b"}}))

		_, err = repo.RefreshRuleSub(ctx, sub0.ID)
		require.NoError(t, err)
		reloaded, err := repo.GetSource(ctx, sources[0].SourceID)
		require.NoError(t, err)
		assert.False(t, reloaded.Enabled, "sub refresh must preserve local enabled=false")
		assert.Equal(t, "b", reloaded.Cookies["a"], "sub refresh must preserve cookies")

		// Type 3: ReplaceRules
		sub3, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Replace", URL: srv.URL + "/sub/replace.json", Type: 3})
		require.NoError(t, err)
		n3, err := repo.RefreshRuleSub(ctx, sub3.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, n3)

		// Type 1: RSS safely ignored
		sub1, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "RSS", URL: srv.URL + "/sub/rss.json", Type: 1})
		require.NoError(t, err)
		n1, err := repo.RefreshRuleSub(ctx, sub1.ID)
		require.NoError(t, err)
		assert.Equal(t, 0, n1)
	})

	rate := float64(passed) / float64(total) * 100
	t.Logf("3-fork Legado corpus pass rate: %d/%d (%.1f%%)", passed, total, rate)
	assert.Equal(t, total, passed, "all 3-fork corpus conformance suites must pass 100%%")
}
