// Package douban implements the opt-in Douban Books HTML scraper metadata provider.
package douban

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://book.douban.com"

var descriptor = scrape.Descriptor{
	ID:               "douban",
	Name:             "豆瓣读书 (scraping, opt-in)",
	Description:      "Douban Books HTML scraper (opt-in only; subject to anti-bot protection)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"zh"},
	DefaultPriority:  900,
	DefaultEnabled:   false,
	DefaultRateLimit: 1.0 / 3.0,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskScraping,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Douban Books",
	DocsURL:       "https://book.douban.com",
	SampleQuery: scrape.Query{
		ISBN:   "9787536692930",
		Title:  "三体",
		Author: "刘慈欣",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_DOUBAN_ENABLED", descriptor.DefaultEnabled)
		p := New(enabled)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider scrapes book.douban.com. It has no API anymore and its terms forbid scraping, so it is off unless
// the operator enables it (docs/adr/0006-embedded-metadata-first.md).
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Douban provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:   enabled,
		Base: defaultBase,
		c: scrape.NewHTTPClient(
			descriptor.ID,
			1.0/3,
			"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36",
		),
	}
}

func (d *Provider) ID() string                    { return descriptor.ID }
func (d *Provider) Name() string                  { return descriptor.Name }
func (d *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (d *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (d *Provider) ResetPause()                   { d.c.ResetPause() }

func (d *Provider) Enabled() (bool, string) {
	if !d.On {
		return false, "scraping; enable with BOOKROOM_DOUBAN_ENABLED at your own risk"
	}
	return true, ""
}

// CoverHeaders adds the required Referer header only for whitelisted Douban CDN hosts.
func (d *Provider) CoverHeaders(u *url.URL) http.Header {
	if u == nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "doubanio.com" || strings.HasSuffix(host, ".doubanio.com") {
		return http.Header{"Referer": {"https://book.douban.com/"}}
	}
	return nil
}

func (d *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := q.ISBN
	if term == "" {
		term = strings.TrimSpace(q.Title + " " + q.Author)
	}
	var res []struct {
		Title      string `json:"title"`
		URL        string `json:"url"`
		Pic        string `json:"pic"`
		AuthorName string `json:"author_name"`
		Year       string `json:"year"`
		Type       string `json:"type"`
		ID         string `json:"id"`
	}
	if err := d.c.GetJSON(ctx, d.Base+"/j/subject_suggest?q="+url.QueryEscape(term), http.Header{"Referer": {d.Base + "/"}}, &res); err != nil {
		return nil, err
	}
	var out []scrape.Candidate
	for _, r := range res {
		if r.Type != "" && r.Type != "b" {
			continue
		}
		c := scrape.Candidate{Provider: descriptor.ID, ProviderID: r.ID, SourceURL: r.URL, CoverURL: r.Pic}
		c.Title, c.Published, c.WorkType = r.Title, r.Year, api.WorkTypePublished
		if r.AuthorName != "" {
			c.Authors = []string{r.AuthorName}
		}
		out = append(out, c)
	}
	return out, nil
}

var doubanInfoLine = regexp.MustCompile(`^\s*([^:：]+)[:：]\s*(.*)$`)

func (d *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	if _, err := strconv.Atoi(id); err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	doc, err := d.c.GetHTML(ctx, d.Base+"/subject/"+id+"/", http.Header{"Referer": {d.Base + "/"}})
	if err != nil {
		return scrape.Candidate{}, err
	}
	return ParseDoc(doc, id, d.Base), nil
}

// ParseDoc parses a Douban book detail page into a Candidate.
func ParseDoc(doc *goquery.Document, id, base string) scrape.Candidate {
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: id, SourceURL: base + "/subject/" + id + "/"}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(doc.Find(`span[property="v:itemreviewed"]`).First().Text())
	c.CoverURL, _ = doc.Find("#mainpic img").First().Attr("src")
	// #info is a flat list of "label: value" lines separated by <br>.
	info, _ := doc.Find("#info").Html()
	for _, line := range strings.Split(info, "<br/>") {
		m := doubanInfoLine.FindStringSubmatch(strings.TrimSpace(library.StripHTML(line)))
		if m == nil {
			continue
		}
		key, val := strings.TrimSpace(m[1]), strings.Join(strings.Fields(m[2]), " ")
		switch key {
		case "作者":
			for _, a := range strings.Split(val, "/") {
				c.Authors = append(c.Authors, strings.TrimSpace(a))
			}
		case "出版社":
			c.Publisher = val
		case "出版年":
			c.Published = val
		case "页数":
			if n, err := strconv.Atoi(strings.TrimFunc(val, func(r rune) bool { return r < '0' || r > '9' })); err == nil {
				c.PageCount = new(n)
			}
		case "ISBN":
			if isbn, ok := library.NormalizeISBN(val); ok {
				c.ISBN = isbn
			}
		case "丛书":
			c.Series = val
		}
	}
	intro := doc.Find("#link-report .intro").Last()
	var paras []string
	intro.Find("p").Each(func(_ int, p *goquery.Selection) { paras = append(paras, strings.TrimSpace(p.Text())) })
	c.Description = strings.Join(paras, "\n")
	doc.Find("#db-tags-section a.tag").Each(func(_ int, a *goquery.Selection) { c.Tags = append(c.Tags, strings.TrimSpace(a.Text())) })
	return c
}
