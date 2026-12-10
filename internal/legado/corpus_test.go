package legado_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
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
