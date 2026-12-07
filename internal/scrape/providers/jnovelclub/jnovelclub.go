// Package jnovelclub implements the J-Novel Club Labs v2 JSON API metadata provider.
package jnovelclub

import (
	"context"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://labs.j-novel.club"

var descriptor = scrape.Descriptor{
	ID:               "jnovelclub",
	Name:             "J-Novel Club",
	Description:      "J-Novel Club official light novel and manga catalog API",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeComic},
	Languages:        []string{"en", "ja"},
	DefaultPriority:  250,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookOrbit",
	DocsURL:       "https://labs.j-novel.club/",
	SampleQuery: scrape.Query{
		Title: "Ascendance of a Bookworm",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_JNOVELCLUB_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries the J-Novel Club Labs v2 JSON API (always passing ?format=json).
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a J-Novel Club provider.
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
		return false, "disabled by BOOKROOM_JNOVELCLUB_ENABLED"
	}
	return true, ""
}

type jncCover struct {
	OriginalURL  string `json:"originalUrl"`
	CoverURL     string `json:"coverUrl"`
	ThumbnailURL string `json:"thumbnailUrl"`
}

func (c jncCover) bestURL() string {
	for _, u := range []string{c.CoverURL, c.OriginalURL, c.ThumbnailURL} {
		if u != "" {
			return u
		}
	}
	return ""
}

type jncCreator struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type jncSeries struct {
	ID               string   `json:"id"`
	Type             string   `json:"type"`
	Title            string   `json:"title"`
	Slug             string   `json:"slug"`
	Created          string   `json:"created"`
	Description      string   `json:"description"`
	ShortDescription string   `json:"shortDescription"`
	Tags             []string `json:"tags"`
	Cover            jncCover `json:"cover"`
}

type jncVolume struct {
	ID               string       `json:"id"`
	Title            string       `json:"title"`
	ShortTitle       string       `json:"shortTitle"`
	Slug             string       `json:"slug"`
	Number           int          `json:"number"`
	Publishing       string       `json:"publishing"`
	Created          string       `json:"created"`
	Description      string       `json:"description"`
	ShortDescription string       `json:"shortDescription"`
	Creators         []jncCreator `json:"creators"`
	Cover            jncCover     `json:"cover"`
}

func trimISODate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return s
}

func extractAuthors(creators []jncCreator) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, c := range creators {
		role := strings.ToUpper(c.Role)
		if role != "AUTHOR" && role != "ILLUSTRATOR" && role != "" {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

func (s *jncSeries) candidate() scrape.Candidate {
	wt := api.WorkTypePublished
	if strings.EqualFold(s.Type, "MANGA") {
		wt = api.WorkTypeComic
	}
	desc := s.Description
	if desc == "" {
		desc = s.ShortDescription
	}
	var srcURL string
	if s.Slug != "" {
		srcURL = "https://j-novel.club/series/" + s.Slug
	}
	tags := s.Tags
	if len(tags) > 15 {
		tags = tags[:15]
	}
	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: s.ID,
		CoverURL:   s.Cover.bestURL(),
		SourceURL:  srcURL,
		Metadata: library.Metadata{
			Title:       s.Title,
			Description: library.StripHTML(desc),
			Publisher:   "J-Novel Club",
			Published:   trimISODate(s.Created),
			Language:    "en",
			Tags:        tags,
			WorkType:    wt,
		},
	}
}

func (v *jncVolume) candidate() scrape.Candidate {
	desc := v.Description
	if desc == "" {
		desc = v.ShortDescription
	}
	pub := trimISODate(v.Publishing)
	if pub == "" {
		pub = trimISODate(v.Created)
	}
	var srcURL string
	if v.Slug != "" {
		srcURL = "https://j-novel.club/read/" + v.Slug
	}
	var idx *float64
	if v.Number > 0 {
		f := float64(v.Number)
		idx = &f
	}
	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: v.ID,
		CoverURL:   v.Cover.bestURL(),
		SourceURL:  srcURL,
		Metadata: library.Metadata{
			Title:       v.Title,
			Authors:     extractAuthors(v.Creators),
			SeriesIndex: idx,
			Description: library.StripHTML(desc),
			Publisher:   "J-Novel Club",
			Published:   pub,
			Language:    "en",
			WorkType:    api.WorkTypePublished,
		},
	}
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		return nil, nil
	}
	params := url.Values{
		"format": {"json"},
		"query":  {queryStr},
	}
	var res struct {
		Series []jncSeries `json:"series"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/app/v2/series?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	limit := min(len(res.Series), 10)
	out := make([]scrape.Candidate, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, res.Series[i].candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	if strings.HasPrefix(id, "VOL-") {
		var vol jncVolume
		if err := p.c.GetJSON(ctx, p.Base+"/app/v2/volumes/"+safeID+"?format=json", nil, &vol); err != nil {
			return scrape.Candidate{}, err
		}
		if vol.ID == "" {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		return vol.candidate(), nil
	}

	var s jncSeries
	if err := p.c.GetJSON(ctx, p.Base+"/app/v2/series/"+safeID+"?format=json", nil, &s); err != nil {
		return scrape.Candidate{}, err
	}
	if s.ID == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	cand := s.candidate()

	// Enrich authors and earliest volume publishing date from volumes endpoint.
	var vols struct {
		Volumes []jncVolume `json:"volumes"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/app/v2/series/"+safeID+"/volumes?format=json", nil, &vols); err == nil && len(vols.Volumes) > 0 {
		first := vols.Volumes[0]
		if authors := extractAuthors(first.Creators); len(authors) > 0 {
			cand.Authors = authors
		}
		if pub := trimISODate(first.Publishing); pub != "" {
			cand.Published = pub
		}
	}
	return cand, nil
}
