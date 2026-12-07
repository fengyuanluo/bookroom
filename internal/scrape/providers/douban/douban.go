// Package douban implements the opt-in Douban Books HTML scraper metadata provider.
package douban

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase       = "https://book.douban.com"
	defaultMobileBase = "https://m.douban.com"
)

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
	On         bool
	Base       string
	MobileBase string
	c          *scrape.HTTPClient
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

func (d *Provider) effectiveMobileBase() string {
	if d.MobileBase != "" {
		return strings.TrimRight(d.MobileBase, "/")
	}
	if d.Base != "" && d.Base != defaultBase {
		return strings.TrimRight(d.Base, "/")
	}
	return defaultMobileBase
}

func detectAntiBot(body []byte) string {
	if marker := scrape.DetectAntiBotHTML(body); marker != "" {
		return marker
	}
	sample := body
	if len(sample) > 32*1024 {
		sample = sample[:32*1024]
	}
	lower := strings.ToLower(string(sample))
	for _, m := range []struct {
		needle string
		label  string
	}{
		{"检测到有异常请求", "douban anti-bot challenge"},
		{"有异常请求从你的ip发出", "douban anti-bot challenge"},
		{"请输入验证码", "douban captcha challenge"},
		{"name=\"captcha", "douban captcha challenge"},
		{"action=\"/misc/sorry", "douban sorry challenge"},
	} {
		if strings.Contains(lower, m.needle) {
			return m.label
		}
	}
	return ""
}

func (d *Provider) getHTML(ctx context.Context, rawURL string, header http.Header) (*goquery.Document, error) {
	body, err := d.c.GetBytes(ctx, rawURL, header, "text/html,application/xhtml+xml")
	if err != nil {
		return nil, err
	}
	if marker := detectAntiBot(body); marker != "" {
		return nil, &scrape.AntiBotError{Provider: descriptor.ID, StatusCode: http.StatusOK, Reason: marker}
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: decode html: %w", descriptor.ID, err)
	}
	return doc, nil
}

type doubanSuggestItem struct {
	Title      string `json:"title"`
	URL        string `json:"url"`
	Pic        string `json:"pic"`
	AuthorName string `json:"author_name"`
	Year       string `json:"year"`
	Type       string `json:"type"`
	ID         string `json:"id"`
}

func (d *Provider) subjectSuggest(ctx context.Context, term string) ([]scrape.Candidate, error) {
	body, err := d.c.GetBytes(ctx, d.Base+"/j/subject_suggest?q="+url.QueryEscape(term), http.Header{"Referer": {d.Base + "/"}}, "application/json")
	if err != nil {
		return nil, err
	}
	if marker := detectAntiBot(body); marker != "" {
		return nil, &scrape.AntiBotError{Provider: descriptor.ID, StatusCode: http.StatusOK, Reason: marker}
	}
	var res []doubanSuggestItem
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("%s: decode: %w", descriptor.ID, err)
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

var doubanSubjectIDRe = regexp.MustCompile(`/subject/(\d+)`)

func (d *Provider) searchMobileISBN(ctx context.Context, isbn string) ([]scrape.Candidate, error) {
	mBase := d.effectiveMobileBase()
	doc, err := d.getHTML(ctx, mBase+"/search/?query="+url.QueryEscape(isbn), http.Header{"Referer": {mBase + "/"}})
	if err != nil {
		return nil, err
	}
	var seen []string
	var out []scrape.Candidate
	doc.Find(`a[href*="/subject/"]`).Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		// On m.douban.com, filter to book subjects when path includes /book/ or /subject/ inside book search.
		if strings.Contains(href, "/movie/") || strings.Contains(href, "/music/") || strings.Contains(href, "/game/") {
			return
		}
		m := doubanSubjectIDRe.FindStringSubmatch(href)
		if len(m) < 2 {
			return
		}
		id := m[1]
		if slices.Contains(seen, id) {
			return
		}
		seen = append(seen, id)

		title := strings.TrimSpace(a.Find(".subject-title, .title, span").First().Text())
		if title == "" {
			title = strings.TrimSpace(a.Text())
		}
		title = strings.Join(strings.Fields(title), " ")

		var cover string
		if imgSrc, ok := a.Find("img").First().Attr("src"); ok {
			cover = strings.TrimSpace(imgSrc)
		} else if imgSrc, ok := a.Parent().Find("img").First().Attr("src"); ok {
			cover = strings.TrimSpace(imgSrc)
		}

		c := scrape.Candidate{
			Provider:   descriptor.ID,
			ProviderID: id,
			SourceURL:  d.Base + "/subject/" + id + "/",
			CoverURL:   cover,
		}
		c.Title = title
		c.WorkType = api.WorkTypePublished
		out = append(out, c)
	})
	return out, nil
}

func (d *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if q.ISBN != "" {
		cands, err := d.searchMobileISBN(ctx, q.ISBN)
		if err == nil && len(cands) > 0 {
			return cands, nil
		}
		if err != nil && !errors.Is(err, scrape.ErrNotFound) {
			var abe *scrape.AntiBotError
			var pe *scrape.PauseError
			if errors.As(err, &abe) || errors.As(err, &pe) {
				return nil, err
			}
		}
		return d.subjectSuggest(ctx, q.ISBN)
	}

	title := strings.TrimSpace(q.Title)
	author := strings.TrimSpace(q.Author)
	term := strings.TrimSpace(title + " " + author)
	if term == "" {
		return nil, nil
	}
	cands, err := d.subjectSuggest(ctx, term)
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 && title != "" && author != "" {
		return d.subjectSuggest(ctx, title)
	}
	return cands, nil
}

var (
	doubanInfoLine = regexp.MustCompile(`^\s*([^:：]+)[:：]\s*(.*)$`)
	doubanBRRe     = regexp.MustCompile(`(?i)<br\s*/?>`)
)

func (d *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	n, err := strconv.Atoi(id)
	if err != nil || n <= 0 || id != strconv.Itoa(n) {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	doc, err := d.getHTML(ctx, d.Base+"/subject/"+safeID+"/", http.Header{"Referer": {d.Base + "/"}})
	if err != nil {
		return scrape.Candidate{}, err
	}
	c := ParseDoc(doc, safeID, d.Base)
	if c.Title == "" && doc.Find("form[action*='captcha'], input[name*='captcha'], img[src*='captcha']").Length() > 0 {
		return scrape.Candidate{}, &scrape.AntiBotError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusOK,
			Reason:     "douban captcha challenge",
		}
	}
	return c, nil
}

func normalizeCoverAttr(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "#" || strings.HasPrefix(strings.ToLower(raw), "javascript:") {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	return ""
}

// ParseDoc parses a Douban book detail page into a Candidate.
func ParseDoc(doc *goquery.Document, id, base string) scrape.Candidate {
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: id, SourceURL: base + "/subject/" + id + "/"}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(doc.Find(`span[property="v:itemreviewed"]`).First().Text())
	if href, ok := doc.Find("#mainpic a.nbg").First().Attr("href"); ok {
		c.CoverURL = normalizeCoverAttr(href)
	}
	if c.CoverURL == "" {
		c.CoverURL, _ = doc.Find("#mainpic img").First().Attr("src")
	}
	// #info is a flat list of "label: value" lines separated by <br> or <br/>.
	info, _ := doc.Find("#info").Html()
	for _, line := range doubanBRRe.Split(info, -1) {
		cleaned := strings.Join(strings.Fields(library.StripHTML(line)), " ")
		m := doubanInfoLine.FindStringSubmatch(cleaned)
		if m == nil {
			continue
		}
		key, val := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
		switch key {
		case "作者":
			for _, a := range strings.Split(val, "/") {
				if name := strings.TrimSpace(a); name != "" {
					c.Authors = append(c.Authors, name)
				}
			}
		case "出版社":
			c.Publisher = val
		case "出版年", "出版时间":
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
	intro.Find("p").Each(func(_ int, p *goquery.Selection) {
		if t := strings.TrimSpace(p.Text()); t != "" {
			paras = append(paras, t)
		}
	})
	c.Description = strings.Join(paras, "\n")
	doc.Find("#db-tags-section a.tag").Each(func(_ int, a *goquery.Selection) {
		if t := strings.TrimSpace(a.Text()); t != "" {
			c.Tags = append(c.Tags, t)
		}
	})
	return c
}
