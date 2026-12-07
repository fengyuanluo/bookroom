// Package googlebooks implements the Google Books API v1 metadata provider.
package googlebooks

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://www.googleapis.com/books/v1"

var descriptor = scrape.Descriptor{
	ID:               "googlebooks",
	Name:             "Google Books",
	Description:      "Google Books API v1 bibliographic metadata and cover search",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"en", "zh", "ja", "de", "fr", "es"},
	DefaultPriority:  10,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_GOOGLE_BOOKS_KEY"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Google Books API",
	DocsURL:       "https://developers.google.com/books/docs/v1/using",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "apiKey",
			Label:       "API Key",
			Type:        "string",
			Description: "Google Books API key (the keyless daily quota is 0)",
			Secret:      true,
			EnvVar:      "BOOKROOM_GOOGLE_BOOKS_KEY",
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
		key := rc.GetEnv("BOOKROOM_GOOGLE_BOOKS_KEY")
		p := New(key)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the Google Books API. A key is mandatory: the keyless daily quota is 0.
type Provider struct {
	Key  string
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Google Books provider with the given API key.
func New(key string) *Provider {
	return &Provider{
		Key:  key,
		Base: defaultBase,
		c:    scrape.NewHTTPClient("googlebooks", 1, "", key),
	}
}

func (g *Provider) ID() string                    { return descriptor.ID }
func (g *Provider) Name() string                  { return descriptor.Name }
func (g *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (g *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (g *Provider) ResetPause()                   { g.c.ResetPause() }

func (g *Provider) Enabled() (bool, string) {
	if g.Key == "" {
		return false, "set BOOKROOM_GOOGLE_BOOKS_KEY (the keyless quota is 0)"
	}
	return true, ""
}

type googleVolume struct {
	ID         string `json:"id"`
	VolumeInfo struct {
		Title               string   `json:"title"`
		Subtitle            string   `json:"subtitle"`
		Authors             []string `json:"authors"`
		Publisher           string   `json:"publisher"`
		PublishedDate       string   `json:"publishedDate"`
		Description         string   `json:"description"`
		PageCount           int      `json:"pageCount"`
		Language            string   `json:"language"`
		Categories          []string `json:"categories"`
		IndustryIdentifiers []struct {
			Type       string `json:"type"`
			Identifier string `json:"identifier"`
		} `json:"industryIdentifiers"`
		ImageLinks map[string]string `json:"imageLinks"`
		InfoLink   string            `json:"canonicalVolumeLink"`
	} `json:"volumeInfo"`
}

func (v *googleVolume) candidate() scrape.Candidate {
	vi := &v.VolumeInfo
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: v.ID, SourceURL: vi.InfoLink}
	c.Title, c.Authors, c.Publisher, c.Published = vi.Title, vi.Authors, vi.Publisher, vi.PublishedDate
	c.Description, c.Language, c.Tags, c.WorkType = library.StripHTML(vi.Description), vi.Language, vi.Categories, api.WorkTypePublished
	if vi.PageCount > 0 {
		c.PageCount = new(vi.PageCount)
	}
	for _, id := range vi.IndustryIdentifiers {
		if isbn, ok := library.NormalizeISBN(id.Identifier); ok && (c.ISBN == "" || id.Type == "ISBN_13") {
			c.ISBN = isbn
		}
	}
	for _, size := range []string{"extraLarge", "large", "medium", "small", "thumbnail", "smallThumbnail"} {
		if u := vi.ImageLinks[size]; u != "" {
			c.CoverURL = strings.Replace(u, "http://", "https://", 1)
			break
		}
	}
	return c
}

func (g *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	query := ""
	if q.ISBN != "" {
		query = "isbn:" + q.ISBN
	} else {
		query = fmt.Sprintf("intitle:%q", q.Title)
		if q.Author != "" {
			query += fmt.Sprintf(" inauthor:%q", q.Author)
		}
	}
	var res struct {
		Items []googleVolume `json:"items"`
	}
	u := fmt.Sprintf("%s/volumes?q=%s&maxResults=5&key=%s", g.Base, url.QueryEscape(query), url.QueryEscape(g.Key))
	if err := g.c.GetJSON(ctx, u, nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Items))
	for i := range res.Items {
		out = append(out, res.Items[i].candidate())
	}
	return out, nil
}

func (g *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	var v googleVolume
	u := fmt.Sprintf("%s/volumes/%s?key=%s", g.Base, url.PathEscape(id), url.QueryEscape(g.Key))
	if err := g.c.GetJSON(ctx, u, nil, &v); err != nil {
		return scrape.Candidate{}, err
	}
	return v.candidate(), nil
}
