// Package ibdb implements the IBDB (ibdb.dev) book metadata provider.
package ibdb

import (
	"context"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://ibdb.dev"

var descriptor = scrape.Descriptor{
	ID:               "ibdb",
	Name:             "IBDB",
	Description:      "Internet Book Database (ibdb.dev) published book metadata and covers",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"global", "en"},
	DefaultPriority:  40,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskCommunity,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Calibre-Web-Automated",
	DocsURL:       "https://ibdb.dev",
	SampleQuery: scrape.Query{
		Title:  "Dune",
		Author: "Frank Herbert",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_IBDB_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries ibdb.dev.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs an IBDB provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:   enabled,
		Base: defaultBase,
		c:    scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ""),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_IBDB_ENABLED"
	}
	return true, ""
}

type ibdbAuthor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ibdbEdition struct {
	ID     string `json:"id"`
	ISBN13 string `json:"isbn13"`
}

type ibdbImage struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type ibdbBook struct {
	ID              string        `json:"id"`
	Title           string        `json:"title"`
	LongTitle       string        `json:"longTitle"`
	ISBN13          string        `json:"isbn13"`
	Authors         []ibdbAuthor  `json:"authors"`
	Synopsis        string        `json:"synopsis"`
	PublicationDate string        `json:"publicationDate"`
	Publisher       string        `json:"publisher"`
	Editions        []ibdbEdition `json:"editions"`
	Image           *ibdbImage    `json:"image"`
	Language        *string       `json:"language"`
	Pages           *int          `json:"pages"`
}

type ibdbSearchResponse struct {
	Status string     `json:"status"`
	Books  []ibdbBook `json:"books"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := strings.TrimSpace(q.ISBN)
	if term == "" {
		term = strings.TrimSpace(strings.TrimSpace(q.Title) + " " + strings.TrimSpace(q.Author))
	}
	if term == "" {
		return nil, nil
	}
	var res ibdbSearchResponse
	if err := p.c.GetJSON(ctx, p.Base+"/api/search?q="+url.QueryEscape(term), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Books))
	for _, b := range res.Books {
		out = append(out, p.toCandidate(b))
	}
	return out, nil
}

// Get resolves a book by encoded ProviderID (`isbn:<isbn13>` or `id:<uuid>|<title>`) via /api/search
// since ibdb.dev embeds full details in search results and has no single-UUID lookup endpoint.
func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}

	if isbnRaw, ok := strings.CutPrefix(id, "isbn:"); ok {
		normISBN, ok := library.NormalizeISBN(isbnRaw)
		if !ok {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		return p.getByISBN(ctx, normISBN)
	}

	if rest, ok := strings.CutPrefix(id, "id:"); ok {
		uuid, title, _ := strings.Cut(rest, "|")
		uuid = strings.TrimSpace(uuid)
		title = strings.TrimSpace(title)
		if uuid == "" {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		query := title
		if query == "" {
			query = uuid
		}
		return p.getByUUID(ctx, uuid, query)
	}

	if normISBN, ok := library.NormalizeISBN(id); ok {
		return p.getByISBN(ctx, normISBN)
	}
	return p.getByUUID(ctx, id, id)
}

func (p *Provider) getByISBN(ctx context.Context, normISBN string) (scrape.Candidate, error) {
	var res ibdbSearchResponse
	if err := p.c.GetJSON(ctx, p.Base+"/api/search?q="+url.QueryEscape(normISBN), nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	for _, b := range res.Books {
		if n, ok := library.NormalizeISBN(b.ISBN13); ok && n == normISBN {
			return p.toCandidate(b), nil
		}
		for _, ed := range b.Editions {
			if n, ok := library.NormalizeISBN(ed.ISBN13); ok && n == normISBN {
				c := p.toCandidate(b)
				if c.ISBN == "" {
					c.ISBN = normISBN
					c.ProviderID = "isbn:" + normISBN
				}
				return c, nil
			}
		}
	}
	return scrape.Candidate{}, scrape.ErrNotFound
}

func (p *Provider) getByUUID(ctx context.Context, uuid, query string) (scrape.Candidate, error) {
	var res ibdbSearchResponse
	if err := p.c.GetJSON(ctx, p.Base+"/api/search?q="+url.QueryEscape(query), nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	for _, b := range res.Books {
		if b.ID == uuid {
			return p.toCandidate(b), nil
		}
	}
	return scrape.Candidate{}, scrape.ErrNotFound
}

func (p *Provider) toCandidate(b ibdbBook) scrape.Candidate {
	c := scrape.Candidate{
		Provider: descriptor.ID,
	}
	if b.ID != "" {
		c.SourceURL = p.Base + "/book/" + url.PathEscape(b.ID)
	}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(b.Title)
	if c.Title == "" {
		c.Title = strings.TrimSpace(b.LongTitle)
	}
	for _, a := range b.Authors {
		name := strings.TrimSpace(a.Name)
		if name != "" && !isISBNList(name) {
			c.Authors = append(c.Authors, name)
		}
	}
	if b.Synopsis != "" {
		c.Description = library.StripHTML(b.Synopsis)
	}
	c.Publisher = strings.TrimSpace(b.Publisher)
	if len(b.PublicationDate) >= 10 {
		c.Published = b.PublicationDate[:10]
	} else {
		c.Published = strings.TrimSpace(b.PublicationDate)
	}
	if n, ok := library.NormalizeISBN(b.ISBN13); ok {
		c.ISBN = n
		c.ProviderID = "isbn:" + n
	} else if b.ID != "" {
		c.ProviderID = "id:" + b.ID + "|" + c.Title
	}
	if b.Language != nil {
		c.Language = strings.TrimSpace(*b.Language)
	}
	if b.Pages != nil && *b.Pages > 0 {
		c.PageCount = new(*b.Pages)
	}
	if b.Image != nil {
		c.CoverURL = strings.TrimSpace(b.Image.URL)
	}
	return c
}

// isISBNList filters out dirty author entries from ibdb.dev that contain only ISBN digits/separators.
func isISBNList(s string) bool {
	hasDigit := false
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == ',' || r == ' ' || r == '-' || r == ';':
		default:
			return false
		}
	}
	return hasDigit
}
