package legado_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// TestEngineTocPaginationGeGeDangDropdown3Pages reproduces the exact production bug
// from 📂格格党[分页] (nextTocUrl: "option@value||text.下一页@href") where the first
// <option> points to page 1 itself. Previously GetURL stopped after page 1 (50 chapters).
func TestEngineTocPaginationGeGeDangDropdown3Pages(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}

	writePage := func(w http.ResponseWriter, startCh, endCh int, selectedPath, nextPath string) {
		var b strings.Builder
		b.WriteString(`<!doctype html><html><body><ul class="chapters">`)
		for i := startCh; i <= endCh; i++ {
			fmt.Fprintf(&b, `<li><a href="/post/3744/ch_%d.html">第%d章 标题%d</a></li>`, i, i, i)
		}
		b.WriteString(`</ul><div class="listpage"><span class="middle"><select name="pageselect">`)
		options := []struct {
			path  string
			label string
		}{
			{"/post/3744.html", "1 - 50章"},
			{"/post/3744_2.html", "51 - 100章"},
			{"/post/3744_3.html", "101 - 117章"},
		}
		for _, opt := range options {
			sel := ""
			if opt.path == selectedPath {
				sel = ` selected="selected"`
			}
			fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, opt.path, sel, opt.label)
		}
		b.WriteString(`</select></span>`)
		if nextPath != "" {
			fmt.Fprintf(&b, `<span class="right"><a class="onclick" href="%s">下一页</a></span>`, nextPath)
		}
		b.WriteString(`</div></body></html>`)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, b.String())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/post/3744.html":
			writePage(w, 1, 50, "/post/3744.html", "/post/3744_2.html")
		case "/post/3744_2.html":
			writePage(w, 51, 100, "/post/3744_2.html", "/post/3744_3.html")
		case "/post/3744_3.html":
			writePage(w, 101, 117, "/post/3744_3.html", "")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:       "src_gegedang",
		BookSourceURL:  srv.URL,
		BookSourceName: "格格党[分页]",
		BookSourceType: legado.SourceTypeText,
		RuleToc: &legado.TocRule{
			ChapterList: "class.chapters@tag.li",
			ChapterName: "tag.a@text",
			ChapterURL:  "tag.a@href",
			NextTocURL:  "option@value||text.下一页@href",
		},
	}

	toc, err := eng.Toc(context.Background(), src, srv.URL+"/post/3744.html")
	require.NoError(t, err)
	require.Len(t, toc, 117)
	for i, ch := range toc {
		assert.Equal(t, i, ch.Index)
		assert.Equal(t, fmt.Sprintf("第%d章 标题%d", i+1, i+1), ch.Title)
		assert.Equal(t, fmt.Sprintf("%s/post/3744/ch_%d.html", srv.URL, i+1), ch.URL)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, map[string]int{
		"/post/3744.html":   1,
		"/post/3744_2.html": 1,
		"/post/3744_3.html": 1,
	}, hits, "each TOC page must be fetched exactly once")
}

func TestEngineTocPaginationPatterns(t *testing.T) {
	ctx := context.Background()

	t.Run("option_single_page_no_loop", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><body>
				<ul class="chs"><li><a href="/c/1">Ch 1</a></li><li><a href="/c/2">Ch 2</a></li></ul>
				<select><option value="/toc/single.html" selected>1-2章</option></select>
			</body></html>`)
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_single",
			BookSourceURL:  srv.URL,
			BookSourceName: "SinglePage",
			BookSourceType: legado.SourceTypeText,
			RuleToc: &legado.TocRule{
				ChapterList: "ul.chs li",
				ChapterName: "a@text",
				ChapterURL:  "a@href",
				NextTocURL:  "option@value",
			},
		}
		toc, err := eng.Toc(ctx, src, srv.URL+"/toc/single.html")
		require.NoError(t, err)
		require.Len(t, toc, 2)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, hits)
	})

	t.Run("option_skip_first_and_select_option_multi_page", func(t *testing.T) {
		for _, ruleExpr := range []string{"option!0@value", "tag.select@option@value"} {
			t.Run(ruleExpr, func(t *testing.T) {
				var mu sync.Mutex
				hits := map[string]int{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					hits[r.URL.Path]++
					mu.Unlock()
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					selectHTML := `<select>
						<option value="/toc/1">P1</option>
						<option value="/toc/2">P2</option>
						<option value="/toc/3">P3</option>
					</select>`
					switch r.URL.Path {
					case "/toc/1":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/1">C1</a></li></ul>`+selectHTML)
					case "/toc/2":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">C2</a></li></ul>`+selectHTML)
					case "/toc/3":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/3">C3</a></li></ul>`+selectHTML)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				eng := newLoopbackTestEngine()
				src := &legado.BookSource{
					SourceID:       "src_opt",
					BookSourceURL:  srv.URL,
					BookSourceName: "OptMulti",
					BookSourceType: legado.SourceTypeText,
					RuleToc: &legado.TocRule{
						ChapterList: "ul.chs li",
						ChapterName: "a@text",
						ChapterURL:  "a@href",
						NextTocURL:  ruleExpr,
					},
				}
				toc, err := eng.Toc(ctx, src, srv.URL+"/toc/1")
				require.NoError(t, err)
				require.Len(t, toc, 3)
				assert.Equal(t, []string{"C1", "C2", "C3"}, []string{toc[0].Title, toc[1].Title, toc[2].Title})
				mu.Lock()
				assert.Equal(t, map[string]int{"/toc/1": 1, "/toc/2": 1, "/toc/3": 1}, hits)
				mu.Unlock()
			})
		}
	})

	t.Run("chained_next_page_href_and_fallback_to_option", func(t *testing.T) {
		for _, ruleExpr := range []string{"text.下一页@href", "text.下一页@href||option@value"} {
			t.Run(ruleExpr, func(t *testing.T) {
				var mu sync.Mutex
				hits := map[string]int{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					hits[r.URL.Path]++
					mu.Unlock()
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					selectHTML := `<select><option value="/p/1">1</option><option value="/p/2">2</option><option value="/p/3">3</option></select>`
					switch r.URL.Path {
					case "/p/1":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/1">C1</a></li></ul><a href="/p/2">下一页</a>`+selectHTML)
					case "/p/2":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">C2</a></li></ul><a href="/p/3">下一页</a>`+selectHTML)
					case "/p/3":
						_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/3">C3</a></li></ul>`+selectHTML)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				eng := newLoopbackTestEngine()
				src := &legado.BookSource{
					SourceID:       "src_chain",
					BookSourceURL:  srv.URL,
					BookSourceName: "Chain",
					BookSourceType: legado.SourceTypeText,
					RuleToc: &legado.TocRule{
						ChapterList: "ul.chs li",
						ChapterName: "a@text",
						ChapterURL:  "a@href",
						NextTocURL:  ruleExpr,
					},
				}
				toc, err := eng.Toc(ctx, src, srv.URL+"/p/1")
				require.NoError(t, err)
				require.Len(t, toc, 3)
				assert.Equal(t, []string{"C1", "C2", "C3"}, []string{toc[0].Title, toc[1].Title, toc[2].Title})
				mu.Lock()
				assert.Equal(t, map[string]int{"/p/1": 1, "/p/2": 1, "/p/3": 1}, hits)
				mu.Unlock()
			})
		}
	})

	t.Run("redirect_dedup_prevents_refetching_page1_and_redirect_loop", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
			switch r.URL.Path {
			case "/legacy/3744":
				http.Redirect(w, r, "/post/3744.html", http.StatusFound)
			case "/post/3744_dup.html":
				http.Redirect(w, r, "/post/3744.html", http.StatusFound)
			case "/post/3744.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/1">Ch1</a></li></ul>
					<select>
						<option value="/post/3744.html">P1</option>
						<option value="/post/3744_2.html">P2</option>
						<option value="/post/3744_dup.html">DupToP1</option>
					</select>`)
			case "/post/3744_2.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">Ch2</a></li></ul>`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_redir",
			BookSourceURL:  srv.URL,
			BookSourceName: "RedirectDedup",
			BookSourceType: legado.SourceTypeText,
			RuleToc: &legado.TocRule{
				ChapterList: "ul.chs li",
				ChapterName: "a@text",
				ChapterURL:  "a@href",
				NextTocURL:  "option@value",
			},
		}
		toc, err := eng.Toc(ctx, src, srv.URL+"/legacy/3744")
		require.NoError(t, err)
		require.Len(t, toc, 2, "redirect back to already-visited page 1 must not duplicate chapters")
		assert.Equal(t, "Ch1", toc[0].Title)
		assert.Equal(t, "Ch2", toc[1].Title)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, hits["/legacy/3744"])
		assert.Equal(t, 2, hits["/post/3744.html"], "only initial redirect and dup redirect hit /post/3744.html; option /post/3744.html itself was never enqueued")
		assert.Equal(t, 1, hits["/post/3744_2.html"])
		assert.Equal(t, 1, hits["/post/3744_dup.html"])
	})

	t.Run("anchors_and_html_entities_in_next_toc", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.URL.RequestURI()
			mu.Lock()
			hits[key]++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch key {
			case "/toc?id=7&page=1":
				// Include double-encoded &amp;amp; so after HTML parsing the attribute still has &amp;,
				// plus # and #top anchors that must be ignored.
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/1">Ch1</a></li></ul>
					<select>
						<option value="#">当前</option>
						<option value="#top">顶部</option>
						<option value="">空</option>
						<option value="/toc?id=7&amp;amp;page=2">第2页</option>
					</select>`)
			case "/toc?id=7&page=2":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">Ch2</a></li></ul>
					<select><option value="#">末尾</option></select>`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_entities",
			BookSourceURL:  srv.URL,
			BookSourceName: "EntitiesAndAnchors",
			BookSourceType: legado.SourceTypeText,
			RuleToc: &legado.TocRule{
				ChapterList: "ul.chs li",
				ChapterName: "a@text",
				ChapterURL:  "a@href",
				NextTocURL:  "option@value",
			},
		}
		toc, err := eng.Toc(ctx, src, srv.URL+"/toc?id=7&page=1")
		require.NoError(t, err)
		require.Len(t, toc, 2)
		assert.Equal(t, "Ch1", toc[0].Title)
		assert.Equal(t, "Ch2", toc[1].Title)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, map[string]int{
			"/toc?id=7&page=1": 1,
			"/toc?id=7&page=2": 1,
		}, hits)
	})

	t.Run("reverse_chapter_list_across_multiple_pages", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			opts := `<select><option value="/rev/1">1</option><option value="/rev/2">2</option><option value="/rev/3">3</option></select>`
			switch r.URL.Path {
			case "/rev/1":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/6">Ch6</a></li><li><a href="/c/5">Ch5</a></li></ul>`+opts)
			case "/rev/2":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/4">Ch4</a></li><li><a href="/c/3">Ch3</a></li></ul>`+opts)
			case "/rev/3":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">Ch2</a></li><li><a href="/c/1">Ch1</a></li></ul>`+opts)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_rev_multi",
			BookSourceURL:  srv.URL,
			BookSourceName: "ReverseMulti",
			BookSourceType: legado.SourceTypeText,
			RuleToc: &legado.TocRule{
				ChapterList: "-ul.chs li",
				ChapterName: "a@text",
				ChapterURL:  "a@href",
				NextTocURL:  "option@value",
			},
		}
		toc, err := eng.Toc(ctx, src, srv.URL+"/rev/1")
		require.NoError(t, err)
		require.Len(t, toc, 6)
		for i := range 6 {
			assert.Equal(t, i, toc[i].Index)
			assert.Equal(t, fmt.Sprintf("Ch%d", i+1), toc[i].Title)
		}
	})

	t.Run("post_custom_url_multi_page_toc", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			mu.Lock()
			bodies = append(bodies, r.Method+":"+body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch body {
			case "":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/1">Ch1</a></li></ul>`)
			case "page=2":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/2">Ch2</a></li></ul>`)
			case "page=3":
				_, _ = fmt.Fprint(w, `<ul class="chs"><li><a href="/c/3">Ch3</a></li></ul>`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_post_toc",
			BookSourceURL:  srv.URL,
			BookSourceName: "PostToc",
			BookSourceType: legado.SourceTypeText,
			RuleToc: &legado.TocRule{
				ChapterList: "ul.chs li",
				ChapterName: "a@text",
				ChapterURL:  "a@href",
				NextTocURL:  `@js:"/api/toc,{\"method\":\"POST\",\"body\":\"page=2\"}\n/api/toc,{\"method\":\"POST\",\"body\":\"page=3\"}"`,
			},
		}
		toc, err := eng.Toc(ctx, src, srv.URL+"/api/toc")
		require.NoError(t, err)
		require.Len(t, toc, 3)
		assert.Equal(t, []string{"Ch1", "Ch2", "Ch3"}, []string{toc[0].Title, toc[1].Title, toc[2].Title})
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"GET:", "POST:page=2", "POST:page=3"}, bodies)
	})
}

func TestEngineChapterContentPaginationAndBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("multi_url_option_content_pagination", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			opts := `<select>
				<option value="/ch/1.html">第1页</option>
				<option value="/ch/1_2.html">第2页</option>
				<option value="/ch/1_3.html">第3页</option>
				<option value="/ch/2.html">下一章</option>
				<option value="#">锚点</option>
			</select>`
			switch r.URL.Path {
			case "/ch/1.html":
				_, _ = fmt.Fprint(w, `<div id="content">第一段</div>`+opts)
			case "/ch/1_2.html":
				_, _ = fmt.Fprint(w, `<div id="content">第二段</div>`+opts)
			case "/ch/1_3.html":
				_, _ = fmt.Fprint(w, `<div id="content">第三段</div>`+opts)
			case "/ch/2.html":
				_, _ = fmt.Fprint(w, `<div id="content">不应抓到的下一章</div>`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_content_opt",
			BookSourceURL:  srv.URL,
			BookSourceName: "ContentOption",
			BookSourceType: legado.SourceTypeText,
			RuleContent: &legado.ContentRule{
				Content:        "id.content@text",
				NextContentURL: "option@value",
			},
		}
		text, err := eng.Chapter(ctx, src, srv.URL+"/ch/1.html", srv.URL+"/ch/2.html")
		require.NoError(t, err)
		assert.Equal(t, "第一段\n\n第二段\n\n第三段", text)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, map[string]int{
			"/ch/1.html":   1,
			"/ch/1_2.html": 1,
			"/ch/1_3.html": 1,
		}, hits, "nextChapterURL must never be fetched")
	})

	t.Run("last_chapter_skips_toc_url_and_book_url", func(t *testing.T) {
		for _, targetPath := range []string{"/post/3744.html", "/book/3744.html"} {
			t.Run(targetPath, func(t *testing.T) {
				var mu sync.Mutex
				hits := map[string]int{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					hits[r.URL.Path]++
					mu.Unlock()
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					switch r.URL.Path {
					case "/post/3744/ch_67.html":
						_, _ = fmt.Fprint(w, `<div id="content">终章上页</div><a id="pb_next" href="/post/3744/ch_67_2.html">下一页</a>`)
					case "/post/3744/ch_67_2.html":
						_, _ = fmt.Fprintf(w, `<div id="content">终章下页</div><a id="pb_next" href="%s">下一章</a>`, targetPath)
					case "/post/3744.html", "/book/3744.html":
						_, _ = fmt.Fprint(w, `<div id="content">目录页垃圾正文</div>`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				eng := newLoopbackTestEngine()
				src := &legado.BookSource{
					SourceID:       "src_last_ch",
					BookSourceURL:  srv.URL,
					BookSourceName: "LastChapterBoundary",
					BookSourceType: legado.SourceTypeText,
					RuleContent: &legado.ContentRule{
						Content:        "id.content@text",
						NextContentURL: "id.pb_next@href",
					},
				}
				book := &legado.BookInfo{
					BookURL: srv.URL + "/book/3744.html",
					TocURL:  srv.URL + "/post/3744.html",
				}
				text, err := eng.Chapter(ctx, src, srv.URL+"/post/3744/ch_67.html", "", book)
				require.NoError(t, err)
				assert.Equal(t, "终章上页\n\n终章下页", text)
				mu.Lock()
				assert.Equal(t, 0, hits["/post/3744.html"], "TOC URL must not be fetched as chapter body")
				assert.Equal(t, 0, hits["/book/3744.html"], "Book URL must not be fetched as chapter body")
				mu.Unlock()
			})
		}
	})

	t.Run("short_story_with_chapter_url_equal_to_book_url_not_killed", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<div id="content">单页短篇全文。</div>
				<select><option value="/short/1.html" selected>全文</option></select>`)
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_short",
			BookSourceURL:  srv.URL,
			BookSourceName: "ShortStory",
			BookSourceType: legado.SourceTypeText,
			RuleContent: &legado.ContentRule{
				Content:        "id.content@text",
				NextContentURL: "option@value",
			},
		}
		book := &legado.BookInfo{
			BookURL: srv.URL + "/short/1.html",
			TocURL:  srv.URL + "/short/1.html",
		}
		text, err := eng.Chapter(ctx, src, srv.URL+"/short/1.html", "", book)
		require.NoError(t, err)
		assert.Equal(t, "单页短篇全文。", text)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, hits)
	})

	t.Run("content_redirect_dedup_and_chapter_batch_last_chapter_boundary", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
			switch r.URL.Path {
			case "/c/1":
				http.Redirect(w, r, "/ch/1.html", http.StatusFound)
			case "/ch/1.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<div id="content">第一章第1页</div>
					<select>
						<option value="/ch/1.html">1</option>
						<option value="/ch/1_2.html">2</option>
					</select>`)
			case "/ch/1_2.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<div id="content">第一章第2页</div><a id="next" href="/c/2_redir">下一章</a>`)
			case "/c/2_redir":
				http.Redirect(w, r, "/ch/2.html", http.StatusFound)
			case "/ch/2.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<div id="content">第二章正文</div><a id="next" href="/toc/1.html">返回目录</a>`)
			case "/toc/1.html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<div id="content">目录页不应抓取</div>`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		eng := newLoopbackTestEngine()
		src := &legado.BookSource{
			SourceID:       "src_content_batch",
			BookSourceURL:  srv.URL,
			BookSourceName: "ContentBatch",
			BookSourceType: legado.SourceTypeText,
			RuleContent: &legado.ContentRule{
				Content:        "id.content@text",
				NextContentURL: "option@value||id.next@href",
			},
		}
		book := &legado.BookInfo{
			BookURL: srv.URL + "/book/1.html",
			TocURL:  srv.URL + "/toc/1.html",
		}
		chapters := []legado.Chapter{
			{Index: 0, Title: "第一章", URL: srv.URL + "/c/1"},
			{Index: 1, Title: "第二章", URL: srv.URL + "/ch/2.html"},
		}
		batch, err := eng.ChapterBatch(ctx, src, book.BookURL, chapters, book)
		require.NoError(t, err)
		assert.Equal(t, "第一章第1页\n\n第一章第2页", batch[srv.URL+"/c/1"])
		assert.Equal(t, "第二章正文", batch[srv.URL+"/ch/2.html"])

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, hits["/ch/1.html"], "redirected page 1 must not be re-fetched")
		assert.Equal(t, 1, hits["/ch/1_2.html"])
		assert.Equal(t, 0, hits["/toc/1.html"], "last chapter in batch must not fetch TOC URL")
	})
}
