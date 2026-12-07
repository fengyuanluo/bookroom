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
<div id="mainpic"><img src="https://img.doubanio.com/s1.jpg"></div>
<div id="info">
 <span><span class="pl"> 作者</span>: <a>刘慈欣</a></span><br/>
 <span class="pl">出版社:</span> 重庆出版社<br/>
 <span class="pl">出版年:</span> 2008-1<br/>
 <span class="pl">页数:</span> 302<br/>
 <span class="pl">丛书:</span> 中国科幻基石丛书<br/>
 <span class="pl">ISBN:</span> 9787536692930<br/>
</div>
<div id="link-report"><div class="intro"><p>文化大革命如火如荼进行的同时。</p><p>第二段。</p></div></div>
<div id="db-tags-section"><a class="tag">科幻</a><a class="tag">刘慈欣</a></div>
</body></html>`

func TestParseDouban(t *testing.T) {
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
	assert.Equal(t, "文化大革命如火如荼进行的同时。\n第二段。", c.Description)
	assert.Equal(t, []string{"科幻", "刘慈欣"}, c.Tags)
	ok, _ := New(false).Enabled()
	assert.False(t, ok, "scraping is opt-in")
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
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `<html><body><script>location.href="https://sec.douban.com/challenge"</script></body></html>`)
	}))
	defer srv.Close()
	d.Base = srv.URL
	_, err := d.Get(context.Background(), "12345")
	var abe *scrape.AntiBotError
	require.ErrorAs(t, err, &abe)
}
