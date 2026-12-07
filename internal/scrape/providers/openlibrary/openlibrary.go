// Package openlibrary implements the Open Library metadata provider.
package openlibrary

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase   = "https://openlibrary.org"
	defaultCovers = "https://covers.openlibrary.org"
)

var descriptor = scrape.Descriptor{
	ID:               "openlibrary",
	Name:             "Open Library",
	Description:      "Internet Archive Open Library works, editions, and covers",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"en", "zh", "fr", "de", "es", "ja"},
	DefaultPriority:  20,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Open Library",
	DocsURL:       "https://openlibrary.org/developers/api",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "contact",
			Label:       "Contact Email",
			Type:        "string",
			Description: "Optional contact email included in User-Agent to raise rate limit from 1 to 3 req/s",
			Secret:      false,
			EnvVar:      "BOOKROOM_OPENLIBRARY_CONTACT",
		},
	},
	SampleQuery: scrape.Query{
		ISBN:   "9780765382030",
		Title:  "The Three-Body Problem",
		Author: "Liu Cixin",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_OPENLIBRARY_ENABLED", descriptor.DefaultEnabled)
		contact := rc.Setting("contact", "BOOKROOM_OPENLIBRARY_CONTACT", "")
		p := New(enabled, contact)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries openlibrary.org (1 req/s, 3 req/s with a contact address in the User-Agent).
type Provider struct {
	On     bool
	Base   string
	Covers string
	c      *scrape.HTTPClient
}

// New constructs an Open Library provider.
func New(enabled bool, contact string) *Provider {
	ua, perSecond := "", 1.0
	if contact != "" {
		ua, perSecond = "BookRoom ("+contact+")", 3
	}
	return &Provider{
		On:     enabled,
		Base:   defaultBase,
		Covers: defaultCovers,
		c:      scrape.NewHTTPClient(descriptor.ID, perSecond, ua),
	}
}

func (o *Provider) ID() string                    { return descriptor.ID }
func (o *Provider) Name() string                  { return descriptor.Name }
func (o *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (o *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (o *Provider) ResetPause()                   { o.c.ResetPause() }

func (o *Provider) Enabled() (bool, string) {
	if !o.On {
		return false, "disabled by BOOKROOM_OPENLIBRARY_ENABLED"
	}
	return true, ""
}

type olDoc struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	AuthorName  []string `json:"author_name"`
	ISBN        []string `json:"isbn"`
	CoverI      int      `json:"cover_i"`
	FirstPub    int      `json:"first_publish_year"`
	Publisher   []string `json:"publisher"`
	Language    []string `json:"language"`
	Subject     []string `json:"subject"`
	PagesMedian int      `json:"number_of_pages_median"`
}

const olFields = "key,title,author_name,isbn,cover_i,first_publish_year,publisher,language,subject,number_of_pages_median"

func (o *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	params := url.Values{"fields": {olFields}, "limit": {"5"}}
	if q.ISBN != "" {
		params.Set("isbn", q.ISBN)
	} else {
		params.Set("title", q.Title)
		if q.Author != "" {
			params.Set("author", q.Author)
		}
	}
	var res struct {
		Docs []olDoc `json:"docs"`
	}
	if err := o.c.GetJSON(ctx, o.Base+"/search.json?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Docs))
	for _, d := range res.Docs {
		c := scrape.Candidate{Provider: descriptor.ID, ProviderID: strings.TrimPrefix(d.Key, "/works/"), SourceURL: o.Base + d.Key}
		c.Title, c.Authors, c.WorkType = d.Title, d.AuthorName, api.WorkTypePublished
		if q.ISBN != "" {
			// Search returns works carrying dozens of ISBNs; pin the edition that was asked for.
			for _, i := range d.ISBN {
				if n, ok := library.NormalizeISBN(i); ok && n == q.ISBN {
					c.ISBN, c.ProviderID = n, "isbn:"+n
				}
			}
		}
		if len(d.Publisher) > 0 {
			c.Publisher = d.Publisher[0]
		}
		if d.FirstPub > 0 {
			c.Published = strconv.Itoa(d.FirstPub)
		}
		if len(d.Language) > 0 {
			c.Language = d.Language[0]
		}
		c.Tags = first(d.Subject, 10)
		if d.PagesMedian > 0 {
			c.PageCount = new(d.PagesMedian)
		}
		if d.CoverI > 0 {
			c.CoverURL = fmt.Sprintf("%s/b/id/%d-L.jpg", o.Covers, d.CoverI)
		}
		out = append(out, c)
	}
	return out, nil
}

type olText struct{ Value string }

func (t *olText) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		t.Value = s
		return nil
	}
	var o struct {
		Value string `json:"value"`
	}
	err := json.Unmarshal(b, &o)
	t.Value = o.Value
	return err
}

type olWork struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Description olText   `json:"description"`
	Subjects    []string `json:"subjects"`
	Covers      []int    `json:"covers"`
	Authors     []struct {
		Author struct {
			Key string `json:"key"`
		} `json:"author"`
	} `json:"authors"`
}

// Get accepts a work id (OL123W) or "isbn:<isbn13>" for a specific edition.
func (o *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: id}
	c.WorkType = api.WorkTypePublished
	workID := id
	if isbn, ok := strings.CutPrefix(id, "isbn:"); ok {
		var ed struct {
			Title       string   `json:"title"`
			Publishers  []string `json:"publishers"`
			PublishDate string   `json:"publish_date"`
			Pages       int      `json:"number_of_pages"`
			Covers      []int    `json:"covers"`
			Works       []struct {
				Key string `json:"key"`
			} `json:"works"`
		}
		if err := o.c.GetJSON(ctx, o.Base+"/isbn/"+url.PathEscape(isbn)+".json", nil, &ed); err != nil {
			return c, err
		}
		c.Title, c.ISBN, c.Published = ed.Title, isbn, ed.PublishDate
		if len(ed.Publishers) > 0 {
			c.Publisher = ed.Publishers[0]
		}
		if ed.Pages > 0 {
			c.PageCount = new(ed.Pages)
		}
		if len(ed.Covers) > 0 && ed.Covers[0] > 0 {
			c.CoverURL = fmt.Sprintf("%s/b/id/%d-L.jpg", o.Covers, ed.Covers[0])
		}
		if len(ed.Works) == 0 {
			return c, nil
		}
		workID = strings.TrimPrefix(ed.Works[0].Key, "/works/")
	}
	var w olWork
	if err := o.c.GetJSON(ctx, o.Base+"/works/"+url.PathEscape(workID)+".json", nil, &w); err != nil {
		return c, err
	}
	c.SourceURL = o.Base + "/works/" + workID
	if c.Title == "" {
		c.Title = w.Title
	}
	c.Description, c.Tags = library.StripHTML(w.Description.Value), first(w.Subjects, 10)
	if c.CoverURL == "" && len(w.Covers) > 0 && w.Covers[0] > 0 {
		c.CoverURL = fmt.Sprintf("%s/b/id/%d-L.jpg", o.Covers, w.Covers[0])
	}
	for i, a := range w.Authors {
		if i == 3 {
			break
		}
		var author struct {
			Name string `json:"name"`
		}
		if err := o.c.GetJSON(ctx, o.Base+a.Author.Key+".json", nil, &author); err == nil && author.Name != "" {
			c.Authors = append(c.Authors, author.Name)
		}
	}
	return c, nil
}

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
