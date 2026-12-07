// Package applebooks implements the Apple Books (iTunes Search API) metadata provider.
package applebooks

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://itunes.apple.com"

var descriptor = scrape.Descriptor{
	ID:               "applebooks",
	Name:             "Apple Books",
	Description:      "Apple Books (iTunes Search API) ebook metadata and covers",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"global", "en", "zh", "ja"},
	DefaultPriority:  30,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Grimmory / BookOrbit",
	DocsURL:       "https://developer.apple.com/library/archive/documentation/AudioVideo/Conceptual/iTuneSearchAPI/index.html",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "country",
			Label:        "Store Country",
			Type:         "string",
			Description:  "Apple Books storefront country code (e.g. us, cn, jp, gb)",
			Secret:       false,
			EnvVar:       "BOOKROOM_APPLEBOOKS_COUNTRY",
			DefaultValue: "us",
		},
	},
	SampleQuery: scrape.Query{
		Title:  "The Three-Body Problem",
		Author: "Liu Cixin",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_APPLEBOOKS_ENABLED", descriptor.DefaultEnabled)
		country := strings.ToLower(strings.TrimSpace(rc.Setting("country", "BOOKROOM_APPLEBOOKS_COUNTRY", "us")))
		if country == "" {
			country = "us"
		}
		if !scrape.ValidCountryCode(country) {
			return nil, fmt.Errorf("applebooks: invalid country code %q", country)
		}
		p := New(enabled, country)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the Apple Books / iTunes Search API.
type Provider struct {
	On      bool
	Base    string
	Country string
	c       *scrape.HTTPClient
}

// New constructs an Apple Books provider.
func New(enabled bool, country string) *Provider {
	country = strings.ToLower(strings.TrimSpace(country))
	if !scrape.ValidCountryCode(country) {
		country = "us"
	}
	return &Provider{
		On:      enabled,
		Base:    defaultBase,
		Country: country,
		c:       scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ""),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_APPLEBOOKS_ENABLED"
	}
	return true, ""
}

type itunesItem struct {
	TrackID           int64    `json:"trackId"`
	TrackName         string   `json:"trackName"`
	ArtistName        string   `json:"artistName"`
	Description       string   `json:"description"`
	Genres            []string `json:"genres"`
	ReleaseDate       string   `json:"releaseDate"`
	ArtworkURL100     string   `json:"artworkUrl100"`
	TrackViewURL      string   `json:"trackViewUrl"`
	AverageUserRating float64  `json:"averageUserRating"`
}

type itunesResponse struct {
	ResultCount int          `json:"resultCount"`
	Results     []itunesItem `json:"results"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := strings.TrimSpace(q.ISBN)
	if term == "" {
		term = strings.TrimSpace(strings.TrimSpace(q.Title) + " " + strings.TrimSpace(q.Author))
	}
	if term == "" {
		return nil, nil
	}
	params := url.Values{
		"media":   {"ebook"},
		"term":    {term},
		"country": {p.Country},
		"limit":   {"10"},
	}
	var res itunesResponse
	if err := p.c.GetJSON(ctx, p.Base+"/search?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Results))
	for _, item := range res.Results {
		out = append(out, toCandidate(item))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	params := url.Values{
		"id":      {id},
		"country": {p.Country},
	}
	var res itunesResponse
	if err := p.c.GetJSON(ctx, p.Base+"/lookup?"+params.Encode(), nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if len(res.Results) == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return toCandidate(res.Results[0]), nil
}

func toCandidate(item itunesItem) scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: fmt.Sprintf("%d", item.TrackID),
		SourceURL:  item.TrackViewURL,
		CoverURL:   highResArtwork(item.ArtworkURL100),
	}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(item.TrackName)
	if item.ArtistName != "" {
		c.Authors = splitAuthors(item.ArtistName)
	}
	if item.Description != "" {
		c.Description = library.StripHTML(item.Description)
	}
	if len(item.ReleaseDate) >= 10 {
		c.Published = item.ReleaseDate[:10]
	} else {
		c.Published = item.ReleaseDate
	}
	c.Tags = cleanGenres(item.Genres)
	return c
}

func highResArtwork(raw string) string {
	if raw == "" {
		return ""
	}
	for _, old := range []string{"100x100bb.jpg", "100x100bb.png", "100x100bb-75.jpg"} {
		if strings.Contains(raw, old) {
			return strings.ReplaceAll(raw, old, "600x600bb.jpg")
		}
	}
	return raw
}

func splitAuthors(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "&")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		for _, sub := range strings.Split(part, ",") {
			if t := strings.TrimSpace(sub); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

func cleanGenres(genres []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range genres {
		g = strings.TrimSpace(g)
		if g == "" || strings.EqualFold(g, "Books") {
			continue
		}
		k := strings.ToLower(g)
		if !seen[k] {
			seen[k] = true
			out = append(out, g)
		}
		if len(out) == 10 {
			break
		}
	}
	return out
}
