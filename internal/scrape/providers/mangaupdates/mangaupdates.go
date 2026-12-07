// Package mangaupdates implements the MangaUpdates REST API v1 metadata provider.
package mangaupdates

import (
	"context"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://api.mangaupdates.com"

var descriptor = scrape.Descriptor{
	ID:               "mangaupdates",
	Name:             "MangaUpdates",
	Description:      "MangaUpdates (Baka-Updates) REST API v1 manga and light novel metadata",
	WorkType:         api.WorkTypeComic,
	WorkTypes:        []api.WorkType{api.WorkTypeComic, api.WorkTypePublished},
	Languages:        []string{"en", "ja"},
	DefaultPriority:  240,
	DefaultEnabled:   false,
	DefaultRateLimit: 1.5,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Komf",
	DocsURL:       "https://api.mangaupdates.com/v1/docs",
	SampleQuery: scrape.Query{
		Title: "Berserk",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_MANGAUPDATES_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries the MangaUpdates v1 API.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a MangaUpdates provider.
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
		return false, "disabled by BOOKROOM_MANGAUPDATES_ENABLED"
	}
	return true, ""
}

type muSeries struct {
	SeriesID    int64  `json:"series_id"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Type        string `json:"type"`
	Year        string `json:"year"`
	Image       struct {
		URL struct {
			Original string `json:"original"`
			Thumb    string `json:"thumb"`
		} `json:"url"`
	} `json:"image"`
	Authors []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"authors"`
	Publishers []struct {
		PublisherName string `json:"publisher_name"`
		Type          string `json:"type"`
	} `json:"publishers"`
	Genres []struct {
		Genre string `json:"genre"`
	} `json:"genres"`
	Categories []struct {
		Category string `json:"category"`
	} `json:"categories"`
}

func (s *muSeries) candidate() scrape.Candidate {
	var authors []string
	seenAuthors := map[string]struct{}{}
	for _, a := range s.Authors {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seenAuthors[key]; !ok {
			seenAuthors[key] = struct{}{}
			authors = append(authors, name)
		}
	}

	var publisher string
	for _, pub := range s.Publishers {
		if strings.EqualFold(pub.Type, "English") && pub.PublisherName != "" {
			publisher = pub.PublisherName
			break
		}
		if publisher == "" && pub.PublisherName != "" {
			publisher = pub.PublisherName
		}
	}

	var tags []string
	seenTags := map[string]struct{}{}
	addTag := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || len(tags) >= 15 {
			return
		}
		key := strings.ToLower(t)
		if _, ok := seenTags[key]; !ok {
			seenTags[key] = struct{}{}
			tags = append(tags, t)
		}
	}
	for _, g := range s.Genres {
		addTag(g.Genre)
	}
	for _, c := range s.Categories {
		addTag(c.Category)
	}

	cover := s.Image.URL.Original
	if cover == "" {
		cover = s.Image.URL.Thumb
	}

	wt := api.WorkTypeComic
	if strings.Contains(strings.ToLower(s.Type), "novel") {
		wt = api.WorkTypePublished
	}

	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.FormatInt(s.SeriesID, 10),
		CoverURL:   cover,
		SourceURL:  s.URL,
		Metadata: library.Metadata{
			Title:       s.Title,
			Authors:     authors,
			Description: library.StripHTML(s.Description),
			Publisher:   publisher,
			Published:   strings.TrimSpace(s.Year),
			Tags:        tags,
			WorkType:    wt,
		},
	}
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		return nil, nil
	}
	var res struct {
		Results []struct {
			Record muSeries `json:"record"`
		} `json:"results"`
	}
	err := p.c.PostJSON(ctx, p.Base+"/v1/series/search", nil, map[string]any{
		"search":  queryStr,
		"perpage": 10,
	}, &res)
	if err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Results))
	for i := range res.Results {
		out = append(out, res.Results[i].Record.candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var s muSeries
	if err := p.c.GetJSON(ctx, p.Base+"/v1/series/"+safeID, nil, &s); err != nil {
		return scrape.Candidate{}, err
	}
	if s.SeriesID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return s.candidate(), nil
}
