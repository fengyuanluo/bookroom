package douban

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

const doubanPage = `<html><body>
<h1><span property="v:itemreviewed">三体</span></h1>
<div id="mainpic">
  <a class="nbg" href="https://img3.doubanio.com/view/subject/l/public/s2768378.jpg" title="三体">
    <img src="https://img3.doubanio.com/view/subject/s/public/s2768378.jpg">
  </a>
</div>
<div id="info">
 <span><span class="pl"> 作者</span>:
   <a>刘慈欣</a></span><br>
 <span class="pl">出版社:</span> 重庆出版社<br>
 <span class="pl">出品方:</span> 科幻世界<br/>
 <span class="pl">出版时间:</span> 2008-1<br>
 <span class="pl">页数:</span> 302<br/>
 <span class="pl">丛书:</span> 中国科幻基石丛书<br>
 <span class="pl">ISBN:</span> 9787536692930<br/>
</div>
<div id="link-report"><div class="intro"><p>文化大革命如火如荼进行的同时。</p><p>第二段。</p></div></div>
<div id="db-tags-section"><a class="tag">科幻</a><a class="tag">刘慈欣</a></div>
</body></html>`

func TestParseDoubanHandlesBRVariantsPubTimeAndLargeCover(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(doubanPage))
	require.NoError(t, err)
	c := ParseDoc(doc, "2567698", "https://book.douban.com")
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, []string{"刘慈欣"}, c.Authors)
	assert.Equal(t, "重庆出版社", c.Publisher)
	assert.Equal(t, "2008-1", c.Published)
	assert.Equal(t, 302, *c.PageCount)
	assert.Equal(t, "9787536692930", c.ISBN)
	assert.Equal(t, "中国科幻基石丛书", c.Series)
	assert.Equal(t, "https://img3.doubanio.com/view/subject/l/public/s2768378.jpg", c.CoverURL)
	assert.Equal(t, "文化大革命如火如荼进行的同时。\n第二段。", c.Description)
	assert.Equal(t, []string{"科幻", "刘慈欣"}, c.Tags)
	ok, _ := New(false).Enabled()
	assert.False(t, ok, "scraping is opt-in")
}

func TestDoubanSearchMobileISBNAndTitleFallback(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/":
			q := r.URL.Query().Get("query")
			queries = append(queries, "mobile:"+q)
			if q == "9787536692930" {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, `<html><body><ul class="search_results"><li>
					<a href="/book/subject/2567698/"><img src="https://img3.doubanio.com/s1.jpg"><span class="subject-title">三体</span></a>
				</li></ul></body></html>`)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><ul class="search_results"></ul></body></html>`)
		case "/j/subject_suggest":
			q := r.URL.Query().Get("q")
			queries = append(queries, "suggest:"+q)
			if q == "活着 余华" {
				fmt.Fprint(w, `[]`)
				return
			}
			if q == "活着" {
				fmt.Fprint(w, `[{"id":"4913064","title":"活着","author_name":"余华","year":"2012","type":"b","url":"https://book.douban.com/subject/4913064/","pic":"https://img1.doubanio.com/s2.jpg"}]`)
				return
			}
			if q == "9787506365437" {
				fmt.Fprint(w, `[{"id":"4913064","title":"活着","type":"b","url":"https://book.douban.com/subject/4913064/"}]`)
				return
			}
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := New(true)
	d.Base = srv.URL
	d.c.SetHTTPClient(srv.Client())
	d.c.SetRateLimit(50)

	// 1. ISBN hits mobile search first, without forging c.ISBN before Get().
	cands, err := d.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "2567698", cands[0].ProviderID)
	assert.Equal(t, "三体", cands[0].Title)
	assert.Empty(t, cands[0].ISBN)

	// 2. ISBN with empty mobile result falls back to subject_suggest.
	cands2, err := d.Search(context.Background(), scrape.Query{ISBN: "9787506365437"})
	require.NoError(t, err)
	require.Len(t, cands2, 1)
	assert.Equal(t, "4913064", cands2[0].ProviderID)

	// 3. Title+Author returning [] automatically retries title-only.
	queries = nil
	cands3, err := d.Search(context.Background(), scrape.Query{Title: "活着", Author: "余华"})
	require.NoError(t, err)
	require.Len(t, cands3, 1)
	assert.Equal(t, "4913064", cands3[0].ProviderID)
	assert.Equal(t, []string{"suggest:活着 余华", "suggest:活着"}, queries)
}

func TestDoubanGetLimitsBodySize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><h1><span property="v:itemreviewed">BigBook</span></h1><!--`)
		chunk := strings.Repeat("a", 64*1024)
		for range 300 { // ~19.2 MiB > 16 MiB cap
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
		_, _ = fmt.Fprint(w, `--></body></html>`)
	}))
	defer srv.Close()
	d := New(true)
	d.Base = srv.URL
	d.c.SetHTTPClient(srv.Client())
	c, err := d.Get(context.Background(), "12345")
	require.NoError(t, err)
	assert.Equal(t, "BigBook", c.Title)
}

func TestDoubanCoverHeadersWhitelistAndAntiBotDetection(t *testing.T) {
	d := New(true)
	uDouban, _ := url.Parse("https://img9.doubanio.com/view/subject/l/public/s1.jpg")
	assert.Equal(t, "https://book.douban.com/", d.CoverHeaders(uDouban).Get("Referer"))

	uOther, _ := url.Parse("https://evil.example.com/cover.jpg")
	assert.Nil(t, d.CoverHeaders(uOther))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subject/12345/":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<html><body><script>location.href="https://sec.douban.com/challenge"</script></body></html>`)
		case "/subject/418/":
			w.WriteHeader(http.StatusTeapot)
			fmt.Fprint(w, `blocked`)
		case "/subject/12346/":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<html><body><p>检测到有异常请求从你的IP发出，请输入验证码</p><form action="/misc/sorry"><input name="captcha-solution"></form></body></html>`)
		case "/j/subject_suggest":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `forbidden`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d.Base = srv.URL
	d.c.SetHTTPClient(srv.Client())
	d.c.SetRateLimit(50)

	var abe *scrape.AntiBotError
	_, err := d.Get(context.Background(), "12345")
	require.ErrorAs(t, err, &abe)

	_, err = d.Get(context.Background(), "12346")
	require.ErrorAs(t, err, &abe)

	_, err = d.Get(context.Background(), "418")
	require.ErrorAs(t, err, &abe)
	assert.Equal(t, http.StatusTeapot, abe.StatusCode)

	_, err = d.Get(context.Background(), "99999")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	_, err = d.Search(context.Background(), scrape.Query{Title: "三体"})
	require.ErrorAs(t, err, &abe)
	assert.Equal(t, http.StatusForbidden, abe.StatusCode)

	for _, bad := range []string{"", ".", "..", "../1", "+1"} {
		_, err = d.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
