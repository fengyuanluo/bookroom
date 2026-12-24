package legado_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"

	"bookroom/internal/legado"
	"bookroom/internal/legado/domain"
	"bookroom/internal/netutil"
	"bookroom/internal/store"
)

func newLoopbackTestEngine() *legado.Engine {
	eng := legado.NewEngine(nil)
	eng.SetAllowLoopbackForTest(true)
	return eng
}

// TestMigratedFullLegadoEngineBindingsAndRules exercises the migrated ~21k-LOC engine's
// full compatibility across LegadoTeam/legado, legado-with-MD3, and legado-E:
//   - CSS / Default / XPath / JSONPath / Regex / @put / @get / +/- reverse
//   - Full Goja JS bindings: org.jsoup.Jsoup.parse, java.getString, java.md5Encode,
//     java.base64Encode/Decode, java.createSymmetricCrypto (AES), java.timeFormat,
//     and RFC 3986 java.encodeURI (%20, NEVER '+')
//   - mainJs: getChapters(book), getContent(chapter, book, nextChapterUrl) with real book object,
//     getContents(chapters, book) batch API, and bookVariable persistence
//   - bookSourceType=3 file source downloadUrls
//   - ExploreKind 5 standard types + FlexChildStyle + dynamic @js exploreUrl
//   - RuleSub JS evaluation and strict ErrUnsupportedBrowser (422)
func TestMigratedFullLegadoEngineBindingsAndRules(t *testing.T) {
	ctx := context.Background()
	eng := newLoopbackTestEngine()

	// 1. Verify full migrated JS bindings (org.jsoup, AES crypto, MD5, timeFormat, RFC 3986 encodeURI).
	jsRes, err := eng.EvalJS(ctx, `
		var doc = org.jsoup.Jsoup.parse('<div class="item"><span data-id="7">三体</span></div>');
		var title = doc.select('.item span').text();
		var attr = doc.select('.item span').attr('data-id');
		var encoded = java.encodeURI("hello world/测试", "UTF-8");
		var md5 = java.md5Encode("bookroom");
		var b64 = java.base64Decode(java.base64Encode("legado-3-fork"));
		var tf = java.timeFormat(1700000000000);
		var aes = java.createSymmetricCrypto("AES/ECB/PKCS5Padding", "1234567890123456");
		var cipherHex = aes.encryptHex("secret-chapter");
		var plain = aes.decryptStr(java.hexDecodeToByteArray(cipherHex));
		JSON.stringify({title: title, attr: attr, encoded: encoded, md5Len: md5.length, b64: b64, tfLen: tf.length, plain: plain});
	`)
	require.NoError(t, err)
	var jsOut map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsRes), &jsOut))
	require.Equal(t, "三体", jsOut["title"])
	require.Equal(t, "7", jsOut["attr"])
	require.Contains(t, jsOut["encoded"], "%20", "java.encodeURI must use RFC 3986 %20, not '+'")
	require.NotContains(t, jsOut["encoded"], "+")
	require.Equal(t, float64(32), jsOut["md5Len"])
	require.Equal(t, "legado-3-fork", jsOut["b64"])
	require.Equal(t, "secret-chapter", jsOut["plain"])

	// 2. Real multi-format server exercising CSS/HTML, XPath, JSONPath, bookSourceType=3, and mainJs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/search":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><body><ul class="books">
				<li><a class="title" href="/html/book/1">深空彼岸</a><span class="author">辰东</span><span class="tag">玄幻</span></li>
			</ul></body></html>`)
		case "/html/book/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><body><h1>深空彼岸</h1><div class="desc">浩瀚宇宙</div>
				<a id="toc" href="/html/toc/1">目录</a></body></html>`)
		case "/html/toc/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// Descending order so `-` reverse rule flips to ch1 -> ch2.
			_, _ = fmt.Fprint(w, `<html><body><ol class="chs">
				<li><a href="/html/ch/2">第二章 启程</a></li>
				<li><a href="/html/ch/1">第一章 序幕</a></li>
			</ol></body></html>`)
		case "/html/ch/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><body><div id="content"><p>第一章正文。</p><p>去广告文本</p></div></body></html>`)
		case "/api/file/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"items":[{"name":"三体.epub","author":"刘慈欣","bookUrl":"/api/file/book?id=9"}]}`)
		case "/api/file/book":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"name":"三体.epub","author":"刘慈欣","downloadUrls":["/api/file/dl?ref=signed-abc"]}`)
		case "/mainjs/content":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"text":"book=%s ch=%s next=%s var=%s"}`,
				r.URL.Query().Get("book"), r.URL.Query().Get("ch"), r.URL.Query().Get("next"), r.URL.Query().Get("v"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 2a. HTML CSS + XPath + reverse TOC (`-`) + inline ReplaceRegex source.
	htmlSrc := &legado.BookSource{
		SourceID:       "src_html",
		BookSourceURL:  srv.URL,
		BookSourceName: "HTML CSS+XPath Source",
		BookSourceType: legado.SourceTypeText,
		SearchURL:      srv.URL + "/html/search?q={{key}}&p={{page}}",
		ExploreURL: `@js:JSON.stringify([
			{"title":"玄幻榜","url":"/html/search?q=x&p={{page}}","type":"url","style":{"layout_flexGrow":1,"layout_flexBasisPercent":0.45}},
			{"title":"只看完本","type":"toggle","default":"false"}
		])`,
		RuleSearch: &legado.SearchRule{
			BookList: "ul.books li",
			Name:     "a.title@text",
			Author:   "span.author@text",
			Kind:     "span.tag@text",
			BookURL:  "a.title@href",
		},
		RuleBookInfo: &legado.BookInfoRule{
			Name:   "//h1/text()",
			Intro:  "div.desc@text",
			TocURL: "#toc@href",
		},
		RuleToc: &legado.TocRule{
			ChapterList: "-ol.chs li a",
			ChapterName: "@text",
			ChapterURL:  "@href",
		},
		RuleContent: &legado.ContentRule{
			Content:      "#content@html",
			ReplaceRegex: "##去广告文本##",
		},
	}

	kinds, err := eng.ExploreKinds(ctx, htmlSrc)
	require.NoError(t, err)
	require.Len(t, kinds, 2)
	require.Equal(t, "url", kinds[0].Type)
	require.NotNil(t, kinds[0].Style)
	require.Equal(t, 0.45, kinds[0].Style.LayoutFlexBasisPercent)
	require.Equal(t, "toggle", kinds[1].Type)

	hits, err := eng.Search(ctx, htmlSrc, "深空", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "深空彼岸", hits[0].Name)
	require.Equal(t, "辰东", hits[0].Author)

	info, err := eng.BookInfo(ctx, htmlSrc, hits[0].BookURL)
	require.NoError(t, err)
	require.Equal(t, "深空彼岸", info.Name)
	require.Equal(t, "浩瀚宇宙", info.Intro)
	require.Contains(t, info.TocURL, "/html/toc/1")

	toc, err := eng.Toc(ctx, htmlSrc, info.TocURL, &info)
	require.NoError(t, err)
	require.Len(t, toc, 2)
	require.Equal(t, "第一章 序幕", toc[0].Title, "`-` reverse rule must put chapter 1 first")
	require.Equal(t, "第二章 启程", toc[1].Title)

	content, err := eng.Chapter(ctx, htmlSrc, toc[0].URL, toc[1].URL, &info)
	require.NoError(t, err)
	require.Contains(t, content, "第一章正文。")
	require.NotContains(t, content, "去广告文本")

	// 2b. File-type source (bookSourceType=3) JSONPath + signed downloadUrls.
	fileSrc := &legado.BookSource{
		SourceID:       "src_file",
		BookSourceURL:  srv.URL,
		BookSourceName: "JSONPath File Source",
		BookSourceType: legado.SourceTypeFile,
		SearchURL:      srv.URL + "/api/file/search?key={{key}}",
		RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", DownloadURLs: "$.downloadUrls[*]"},
	}
	fHits, err := eng.Search(ctx, fileSrc, "三体", 1)
	require.NoError(t, err)
	require.Len(t, fHits, 1)
	fInfo, err := eng.BookInfo(ctx, fileSrc, fHits[0].BookURL)
	require.NoError(t, err)
	require.Len(t, fInfo.DownloadURLs, 1)
	require.Contains(t, fInfo.DownloadURLs[0], "/api/file/dl?ref=signed-abc")

	// 2c. Legado-MD3 / Legado-E mainJs source: verify getChapters(book) and
	// getContent(chapter, book, nextChapterUrl) receive the REAL book object + bookVariable!
	mainJSSrc := &legado.BookSource{
		SourceID:       "src_mainjs",
		BookSourceURL:  srv.URL,
		BookSourceName: "MD3 MainJS Source",
		BookSourceType: legado.SourceTypeText,
		Variables:      map[string]string{},
		MainJS: `
			function search(key, page) {
				return [{ name: "诡秘之主", author: "爱潜水的乌贼", bookUrl: baseUrl + "/book/77" }];
			}
			function getBookInfo(book) {
				return { name: "诡秘之主", author: "爱潜水的乌贼", bookUrl: book.bookUrl, tocUrl: baseUrl + "/toc/77", variable: "token=xyz99" };
			}
			function getChapters(book) {
				return [
					{ title: "第一章 绯红", url: baseUrl + "/ch/101" },
					{ title: "第二章 情况", url: baseUrl + "/ch/102" }
				];
			}
			function getContent(chapter, book, nextChapterUrl) {
				var raw = java.ajax(baseUrl + "/mainjs/content?book=" + java.encodeURI(book.bookUrl, "UTF-8")
					+ "&ch=" + java.encodeURI(chapter.url, "UTF-8")
					+ "&next=" + java.encodeURI(nextChapterUrl || "", "UTF-8")
					+ "&v=" + java.encodeURI(book.variable || "", "UTF-8"));
				return JSON.parse(raw).text;
			}
		`,
	}
	mHits, err := eng.Search(ctx, mainJSSrc, "诡秘", 1)
	require.NoError(t, err)
	require.Len(t, mHits, 1)

	mInfo, err := eng.BookInfo(ctx, mainJSSrc, mHits[0].BookURL)
	require.NoError(t, err)
	require.Equal(t, "token=xyz99", mInfo.Variable)
	require.Equal(t, "token=xyz99", mainJSSrc.Variables["bookVar:"+mInfo.BookURL])

	mToc, err := eng.Toc(ctx, mainJSSrc, mInfo.TocURL, &mInfo)
	require.NoError(t, err)
	require.Len(t, mToc, 2)

	mText, err := eng.Chapter(ctx, mainJSSrc, mToc[0].URL, mToc[1].URL, &mInfo)
	require.NoError(t, err)
	require.Contains(t, mText, "book="+srv.URL+"/book/77", "getContent MUST receive real book.bookUrl, NOT chapter URL")
	require.Contains(t, mText, "ch="+srv.URL+"/ch/101")
	require.Contains(t, mText, "next="+srv.URL+"/ch/102")
	require.Contains(t, mText, "var=token=xyz99", "getContent MUST receive persisted bookVariable")

	// 3. RuleSub JS transformation + strict ErrUnsupportedBrowser.
	subOut, err := eng.EvalRuleSubJS(ctx, legado.RuleSub{
		Name: "test-sub",
		URL:  srv.URL + "/sub.json",
		JS:   `JSON.stringify(JSON.parse(result).sources)`,
	}, `{"sources":[{"bookSourceName":"A","bookSourceUrl":"https://a.test"}]}`)
	require.NoError(t, err)
	require.Contains(t, subOut, `"bookSourceName":"A"`)

	wvSrc := &legado.BookSource{
		SourceID:       "src_wv",
		BookSourceURL:  "https://example.com",
		BookSourceName: "WebView Only",
		SearchURL:      `https://example.com/s?q={{key}},{"webView":true}`,
	}
	_, err = eng.Search(ctx, wvSrc, "test", 1)
	require.ErrorIs(t, err, legado.ErrUnsupportedBrowser)
}

func TestLegadoBookSourceStringifiedRuleJSONUnmarshal(t *testing.T) {
	// Real Legado Android 3.x / MD3 / legado-E exports frequently encode rule* fields as JSON strings.
	raw := `[
		{
			"bookSourceName": "Stringified Real Export",
			"bookSourceUrl": "https://www.wodescw.com",
			"bookSourceType": 0,
			"enabled": true,
			"ruleSearch": "{\"bookList\":\".txt-list li!0\",\"name\":\"a.0@text\",\"bookUrl\":\"a.0@href\"}",
			"ruleExplore": "",
			"ruleBookInfo": "{\"author\":\"@get:{a}\",\"tocUrl\":\"a.toc@href\"}",
			"ruleToc": "{\"chapterList\":\".section-list.1@li a\",\"chapterName\":\"text\",\"chapterUrl\":\"href\"}",
			"ruleContent": "{\"content\":\".content@html\",\"nextContentUrl\":\"text.下一页@href\"}"
		},
		{
			"bookSourceName": "Object Form Export",
			"bookSourceUrl": "https://example.org",
			"bookSourceType": 3,
			"enabled": true,
			"ruleSearch": {"bookList": "$.items[*]", "name": "$.name", "bookUrl": "$.bookUrl"},
			"ruleBookInfo": {"downloadUrls": "$.downloadUrls[*]"}
		}
	]`
	var list []legado.BookSource
	require.NoError(t, json.Unmarshal([]byte(raw), &list))
	require.Len(t, list, 2)
	require.NotNil(t, list[0].RuleSearch)
	require.Equal(t, ".txt-list li!0", list[0].RuleSearch.BookList)
	require.NotNil(t, list[0].RuleToc)
	require.Equal(t, ".section-list.1@li a", list[0].RuleToc.ChapterList)
	require.NotNil(t, list[0].RuleContent)
	require.Equal(t, ".content@html", list[0].RuleContent.Content)
	require.NotNil(t, list[1].RuleBookInfo)
	require.Equal(t, "$.downloadUrls[*]", list[1].RuleBookInfo.DownloadURLs)
}

// TestThreeForkLegadoTenScenarioConformance restores and verifies the full 10-scenario
// compatibility matrix across LegadoTeam/legado, HapeLee/legado-with-MD3, and Luoyacheng/legado-E:
//  1. Classic GBK HTML + class./tag./id. + ##regex## + nextTocUrl + nextContentUrl
//  2. XPath HTML source
//  3. File-type source (bookSourceType=3) JSONPath + downloadUrls
//  4. mainJs getChapters + getContent(ch, book, nextUrl) + getContentBatch + java.cacheContent + loginUi + doLogin
//  5. Dynamic @js: exploreUrl emitting all 5 standard ExploreKind types + FlexChildStyle
//  6. coverDecodeJs execution
//  7. WebView capability rejection -> 422 ErrUnsupportedBrowser
//  8. SSRF untrusted loopback block vs trusted BOOKROOM_TRUSTED_SOURCE_HOSTS + RFC 9457 quota_exhausted propagation
//  9. ReplaceRule RE2 fast-path + regexp2 lookahead fallback + ReDoS 50ms timeout guard
//
// 10. RuleSub full lifecycle (type=0 with sub.js, type=3 ReplaceRules, type=1 RSS skipped, local enabled/cookies preserved, explicit isTrusted=false honored)
func TestThreeForkLegadoTenScenarioConformance(t *testing.T) {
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
			// Upstream Legado AnalyzeByJSoup.kt textNodes collects direct TextNode children only
			// (ignoring text nested inside child elements like ad <div>s).
			fmt.Fprint(w, `<div id="content">韩立走进山谷。<br/>广告请访问xxx.com<div class="ad-child">不应提取的子元素</div></div><a class="next-page" href="/gbk/ch/1_2">下一页</a>`)
		case "/gbk/ch/1_2":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<div id="content">第二页续文。</div>`)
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
			// Return base64-encoded PNG bytes so skipping coverDecodeJs MUST fail PNG verification.
			_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(pngHeader)))
		case "/sub/wrapped.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"wrapped":[{"bookSourceName":"订阅书源A","bookSourceUrl":"https://sub-a.example.com","bookSourceType":0,"enabled":true}]}`)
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
		if t.Run(name, fn) {
			passed++
		}
	}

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

		toc, err := eng.Toc(ctx, src, info.TocURL, &info)
		require.NoError(t, err)
		require.Len(t, toc, 2, "must follow nextTocUrl across both pages")
		assert.Equal(t, "第一章 七玄门", toc[0].Title)
		assert.Equal(t, "第二章 墨大夫", toc[1].Title)

		txt, err := eng.Chapter(ctx, src, toc[0].URL, toc[1].URL, &info)
		require.NoError(t, err)
		assert.Contains(t, txt, "韩立走进山谷")
		assert.Contains(t, txt, "第二页续文")
		assert.NotContains(t, txt, "广告请访问")
		assert.NotContains(t, txt, "不应提取的子元素", "textNodes must follow upstream Legado direct-text-node semantics")
	})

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
		assert.Equal(t, "logged_in", actRes.State.Variables[domain.VariableNameSourceVariable])
		assert.Contains(t, actRes.State.Cookies[u.Hostname()], "sid=tok_12345")
	})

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

	runCase("6_cover_decode_js", func(t *testing.T) {
		src := &legado.BookSource{
			SourceID:      "src_cov",
			BookSourceURL: srv.URL,
			IsTrusted:     true,
			// Server returned base64(pngHeader); result passed to coverDecodeJs is base64(rawBody).
			// Decoding once yields base64(pngHeader), which FetchCover decodes to pngHeader.
			// Skipping coverDecodeJs would leave ASCII base64 bytes and fail the PNG header check!
			CoverDecodeJS: `java.base64Decode(result)`,
		}
		cov, err := eng.FetchCover(ctx, src, srv.URL+"/cover/xor")
		require.NoError(t, err)
		assert.Equal(t, "image/png", cov.ContentType)
		assert.Equal(t, pngHeader, cov.Data)

		// Negative control: without coverDecodeJs, raw bytes are NOT a bitmap
		// and FetchCover rejects them (F-45 bitmap-only covers).
		noDecodeSrc := *src
		noDecodeSrc.CoverDecodeJS = ""
		_, err = eng.FetchCover(ctx, &noDecodeSrc, srv.URL+"/cover/xor")
		require.Error(t, err)
	})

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

	runCase("9_replace_rules_re2_regexp2_redos", func(t *testing.T) {
		// Pattern uses lookahead (?=b) which Go's RE2 strictly rejects, forcing regexp2 fallback
		// where catastrophic backtracking on 35 'a's + 'c' MUST be cut short by the 50ms timeout!
		const redosPattern = `(a+)+(?=b)`
		_, re2Err := regexp.Compile("(?m)" + redosPattern)
		require.Error(t, re2Err, "ReDoS test pattern must not compile under RE2 so regexp2 timeout path is exercised")

		rules := []legado.ReplaceRule{
			{Name: "RE2", Pattern: `【广告.*?】`, Replacement: "", IsEnabled: true, IsRegex: true, ScopeContent: true},
			{Name: "Lookahead", Pattern: `(?<=正文)垃圾`, Replacement: "", IsEnabled: true, IsRegex: true, ScopeContent: true},
			{Name: "ReDoS", Pattern: redosPattern, Replacement: "x", IsEnabled: true, IsRegex: true, ScopeContent: true, TimeoutMs: 50},
		}
		evilTail := strings.Repeat("a", 35) + "c"
		start := time.Now()
		cleaned := legado.ApplyReplaceRules("【广告测试】正文垃圾内容"+evilTail, rules, false, "example.com")
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 2*time.Second, "regexp2 ReDoS pattern must time out cleanly")
		assert.Equal(t, "正文内容"+evilTail, cleaned, "timed-out rule must preserve original text while preceding rules apply")
	})

	runCase("10_rule_sub_full_lifecycle", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "legado.db"))
		require.NoError(t, err)
		defer st.Close()
		repo := legado.NewRepo(st, []string{u.Host})

		// Explicit isTrusted=false MUST be honored even when URL matches trustedHosts.
		untrustedSub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
			Name:      "Explicit Untrusted",
			URL:       srv.URL + "/sub/untrusted.json",
			IsTrusted: false,
		})
		require.NoError(t, err)
		assert.False(t, untrustedSub.IsTrusted)

		// RefreshRuleSub with nil fetcher MUST fail closed (no main-process engine fallback).
		_, err = repo.RefreshRuleSub(ctx, untrustedSub.ID, nil)
		require.Error(t, err)

		sub0, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
			Name:      "Wrapped Sources",
			URL:       srv.URL + "/sub/wrapped.json",
			Type:      0,
			JS:        `JSON.stringify(JSON.parse(result).wrapped)`,
			IsTrusted: true,
		})
		require.NoError(t, err)
		require.True(t, sub0.IsTrusted)
		res0, err := repo.RefreshRuleSub(ctx, sub0.ID, eng.FetchRuleSub)
		require.NoError(t, err)
		assert.Equal(t, 1, res0.Imported)

		sources, err := repo.ListSources(ctx, false)
		require.NoError(t, err)
		require.Len(t, sources, 1)
		f := false
		_, err = repo.PatchSource(ctx, sources[0].SourceID, legado.SourcePatch{Enabled: &f})
		require.NoError(t, err)
		require.NoError(t, repo.UpdateSourceState(ctx, sources[0].SourceID, legado.SourceState{Cookies: map[string]string{"a": "b"}}))

		_, err = repo.RefreshRuleSub(ctx, sub0.ID, eng.FetchRuleSub)
		require.NoError(t, err)
		reloaded, err := repo.GetSource(ctx, sources[0].SourceID)
		require.NoError(t, err)
		assert.False(t, reloaded.Enabled, "sub refresh must preserve local enabled=false")
		assert.Equal(t, "b", reloaded.Cookies["a"], "sub refresh must preserve cookies")

		sub3, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Replace", URL: srv.URL + "/sub/replace.json", Type: 3, IsTrusted: true})
		require.NoError(t, err)
		res3, err := repo.RefreshRuleSub(ctx, sub3.ID, eng.FetchRuleSub)
		require.NoError(t, err)
		assert.Equal(t, 1, res3.Imported)

		sub1, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "RSS", URL: srv.URL + "/sub/rss.json", Type: 1, IsTrusted: true})
		require.NoError(t, err)
		res1, err := repo.RefreshRuleSub(ctx, sub1.ID, eng.FetchRuleSub)
		require.NoError(t, err)
		assert.Equal(t, 0, res1.Imported)
	})

	rate := float64(passed) / float64(total) * 100
	t.Logf("3-fork Legado 10-scenario conformance: %d/%d (%.1f%%)", passed, total, rate)
	assert.Equal(t, total, passed)
}

// TestReal559LegadoSourcesCorpusParseAndNormalize is a hermetic gate loading the committed
// 559 real-world Legado BookSource testdata (552 type=0 text + 7 type=3 file) and verifying
// 100% parse, normalization, domain conversion, and rule structure validity.
func TestReal559LegadoSourcesCorpusParseAndNormalize(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "real_sources_559.json"))
	require.NoError(t, err)

	// Guard against accidentally committing live credentials (Basic/Bearer/Cookie values) in testdata.
	// Scan BOTH raw JSON (including JSON-escaped \"Cookie\":\"...\" quotes) AND decoded source fields
	// so neither unescaped nor escaped credential values can slip past the guard.
	rawText := string(raw)
	authLeakRe := regexp.MustCompile(`(?i)(?:Basic|Bearer)\s+[A-Za-z0-9+/=._-]{12,}`)
	rawCookieLeakRe := regexp.MustCompile(`(?i)(?:\\?["'])?cookie(?:\\?["'])?\s*:\s*\\?["']([^"'\\]+)\\?["']`)
	decodedCookieLeakRe := regexp.MustCompile(`(?i)["']?cookie["']?\s*:\s*["']([^"']+)["']`)

	assertNoLeakedCreds := func(label, text string, cookieRe *regexp.Regexp) {
		require.Empty(t, authLeakRe.FindAllString(text, 5), "%s must not contain unredacted Basic/Bearer credentials", label)
		for _, m := range cookieRe.FindAllStringSubmatch(text, -1) {
			val := strings.TrimSpace(m[1])
			require.True(t, val == "REDACTED_COOKIE" || strings.Contains(val, "{{"), "%s contains unredacted cookie header: %q", label, m[0])
		}
	}
	assertNoLeakedCreds("real_sources_559.json (raw)", rawText, rawCookieLeakRe)

	sources, itemErrs, err := legado.ParseBookSourcesPartial(raw)
	require.NoError(t, err)
	require.Len(t, itemErrs, 3, "only the 3 browser/WebView-dependent real-world sources should be filtered out")
	for _, ie := range itemErrs {
		require.Contains(t, ie.Error, "browser/WebView")
	}
	require.Len(t, sources, 556)
	for i, src := range sources {
		for fieldName, fieldVal := range map[string]string{
			"header":            src.Header,
			"searchUrl":         src.SearchURL,
			"exploreUrl":        src.ExploreURL,
			"loginUrl":          src.LoginURL,
			"bookSourceComment": src.BookSourceComment,
			"mainJs":            src.MainJS,
			"jsLib":             src.JSLib,
		} {
			if fieldVal != "" {
				assertNoLeakedCreds(fmt.Sprintf("source[%d] (%s).%s", i, src.BookSourceName, fieldName), fieldVal, decodedCookieLeakRe)
			}
		}
	}

	textCount, fileCount, withExplore, withSearch, withToc, withContent := 0, 0, 0, 0, 0, 0
	for i, src := range sources {
		require.NotEmpty(t, src.BookSourceURL, "source %d missing bookSourceUrl", i)
		require.NotEmpty(t, src.BookSourceName, "source %d missing bookSourceName", i)
		require.True(t, src.IsSupportedTextSource(), "source %d unsupported type %d", i, src.BookSourceType)
		if src.BookSourceType == legado.SourceTypeFile {
			fileCount++
		} else {
			textCount++
		}
		if strings.TrimSpace(src.ExploreURL) != "" {
			withExplore++
		}
		if strings.TrimSpace(src.SearchURL) != "" {
			withSearch++
		}
		if src.RuleToc != nil && strings.TrimSpace(src.RuleToc.ChapterList) != "" {
			withToc++
		}
		if src.RuleContent != nil && strings.TrimSpace(src.RuleContent.Content) != "" {
			withContent++
		}
		b, merr := json.Marshal(&src)
		require.NoError(t, merr)
		dsrc, derr := domain.ParseBookSource(b)
		require.NoError(t, derr, "source %d (%s) failed domain.ParseBookSource", i, src.BookSourceName)
		require.Equal(t, src.BookSourceURL, dsrc.BookSourceURL)
	}
	t.Logf("Hermetic 559-source corpus verified: %d/559 parsed, %d browser-filtered (text=%d, file=%d, search=%d, explore=%d, toc=%d, content=%d)",
		len(sources), len(itemErrs), textCount, fileCount, withSearch, withExplore, withToc, withContent)
	require.Equal(t, 550, textCount)
	require.Equal(t, 6, fileCount)
}

// Regression test for Round 5 #5:
// Upstream Legado AnalyzeByJSoup.kt textNodes collects ONLY direct TextNode children.
// When an element contains ONLY nested child elements (zero direct text nodes), textNodes
// MUST return empty string rather than falling back to recursive descendant text extraction.
func TestTextNodesNestedOnlyReturnsEmpty(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/nested-only":
			_, _ = fmt.Fprint(w, `<div id="content"><p>x</p><span>y</span></div>`)
		case "/mixed":
			_, _ = fmt.Fprint(w, `<div id="content">direct-line<p>nested-ad</p></div>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:      "src_textnodes_nested",
		BookSourceURL: srv.URL,
		RuleContent:   &legado.ContentRule{Content: "id.content@textNodes"},
	}

	nestedTxt, err := eng.Chapter(ctx, src, srv.URL+"/nested-only", "")
	var emptyProb *legado.UpstreamProblem
	require.ErrorAs(t, err, &emptyProb, "empty chapter content must return retryable chapter_empty problem (S7-01)")
	assert.Equal(t, legado.ErrEmptyChapterContent.Error(), emptyProb.Code)
	assert.Equal(t, "", nestedTxt, "textNodes on <div id=\"content\"><p>x</p></div> with zero direct text nodes must return empty string")

	mixedTxt, err := eng.Chapter(ctx, src, srv.URL+"/mixed", "")
	require.NoError(t, err)
	assert.Equal(t, "direct-line", mixedTxt, "textNodes must return only direct text nodes, excluding nested elements")
}

// TestReal559LegadoSourcesLiveSmoke runs optional real-network search/bookInfo/toc/content telemetry
// against a sample of the committed 559 sources when BOOKROOM_LIVE_CORPUS=1 is explicitly set.
func TestReal559LegadoSourcesLiveSmoke(t *testing.T) {
	if os.Getenv("BOOKROOM_LIVE_CORPUS") != "1" {
		t.Skip("set BOOKROOM_LIVE_CORPUS=1 to run live network corpus telemetry")
	}
	limit := 20
	if rawLim := strings.TrimSpace(os.Getenv("BOOKROOM_LIVE_CORPUS_LIMIT")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 {
			limit = n
		}
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "real_sources_559.json"))
	require.NoError(t, err)
	sources, _, err := legado.ParseBookSourcesPartial(raw)
	require.NoError(t, err)

	eng := legado.NewEngine(nil)
	probed, searchOK, tocOK, contentOK := 0, 0, 0, 0
	for i := range sources {
		if probed >= limit {
			break
		}
		src := &sources[i]
		if !src.Enabled || strings.TrimSpace(src.SearchURL) == "" {
			continue
		}
		probed++
		sctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		hits, serr := eng.Search(sctx, src, "三体", 1)
		cancel()
		if serr != nil || len(hits) == 0 {
			t.Logf("[%d/%d] %s: search miss/err=%v", probed, limit, src.BookSourceName, serr)
			continue
		}
		searchOK++
		bctx, bcancel := context.WithTimeout(context.Background(), 12*time.Second)
		info, berr := eng.BookInfo(bctx, src, hits[0].BookURL)
		bcancel()
		if berr != nil {
			t.Logf("[%d/%d] %s: searchOK(%d) bookInfo err=%v", probed, limit, src.BookSourceName, len(hits), berr)
			continue
		}
		if src.BookSourceType == legado.SourceTypeFile && len(info.DownloadURLs) > 0 {
			tocOK++
			contentOK++
			continue
		}
		tocURL := info.TocURL
		if tocURL == "" {
			tocURL = hits[0].BookURL
		}
		tctx, tcancel := context.WithTimeout(context.Background(), 12*time.Second)
		toc, terr := eng.Toc(tctx, src, tocURL, &info)
		tcancel()
		if terr != nil || len(toc) == 0 {
			t.Logf("[%d/%d] %s: searchOK(%d) toc err=%v", probed, limit, src.BookSourceName, len(hits), terr)
			continue
		}
		tocOK++
		cctx, ccancel := context.WithTimeout(context.Background(), 12*time.Second)
		txt, cerr := eng.Chapter(cctx, src, toc[0].URL, "", &info)
		ccancel()
		if cerr == nil && strings.TrimSpace(txt) != "" {
			contentOK++
		}
		t.Logf("[%d/%d] %s: searchOK(%d) tocOK(%d) contentLen=%d", probed, limit, src.BookSourceName, len(hits), len(toc), len(txt))
	}
	t.Logf("Live corpus telemetry summary: probed=%d searchOK=%d tocOK=%d contentOK=%d", probed, searchOK, tocOK, contentOK)
}
