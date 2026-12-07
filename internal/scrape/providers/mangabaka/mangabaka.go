// Package mangabaka implements the MangaBaka REST API v1 metadata provider.
package mangabaka

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://api.mangabaka.org"

var descriptor = scrape.Descriptor{
	ID:               "mangabaka",
	Name:             "MangaBaka",
	Description:      "MangaBaka aggregated manga and light novel metadata API",
	WorkType:         api.WorkTypeComic,
	WorkTypes:        []api.WorkType{api.WorkTypeComic, api.WorkTypePublished},
	Languages:        []string{"global", "ja", "en"},
	DefaultPriority:  140,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookOrbit / Komf",
	DocsURL:       "https://api.mangabaka.org/docs",
	SampleQuery: scrape.Query{
		Title: "ONE PIECE",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_MANGABAKA_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries the MangaBaka v1 REST API.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a MangaBaka provider.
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
		return false, "disabled by BOOKROOM_MANGABAKA_ENABLED"
	}
	return true, ""
}

type mbCoverSize struct {
	X1 string `json:"x1"`
}

type mbSeries struct {
	ID               int      `json:"id"`
	CanonicalURL     string   `json:"canonical_url"`
	Title            string   `json:"title"`
	NativeTitle      string   `json:"native_title"`
	RomanizedTitle   string   `json:"romanized_title"`
	Authors          []string `json:"authors"`
	Artists          []string `json:"artists"`
	Description      string   `json:"description"`
	Year             int      `json:"year"`
	Type             string   `json:"type"`
	OriginalLanguage string   `json:"original_language"`
	Genres           []string `json:"genres"`
	Tags             []string `json:"tags"`
	Published        *struct {
		StartDate string `json:"start_date"`
	} `json:"published"`
	Cover struct {
		URLTemplate string `json:"url_template"`
		Raw         struct {
			URL string `json:"url"`
		} `json:"raw"`
		X350 mbCoverSize `json:"x350"`
		X250 mbCoverSize `json:"x250"`
		X150 mbCoverSize `json:"x150"`
	} `json:"cover"`
}

func (s *mbSeries) coverURL() string {
	for _, u := range []string{s.Cover.Raw.URL, s.Cover.X350.X1, s.Cover.X250.X1, s.Cover.X150.X1} {
		if u != "" {
			return u
		}
	}
	if s.Cover.URLTemplate != "" {
		u := strings.ReplaceAll(s.Cover.URLTemplate, "{width}", "350")
		return strings.ReplaceAll(u, "{format}", "jpg")
	}
	return ""
}

func (s *mbSeries) candidate(base string) scrape.Candidate {
	idStr := strconv.Itoa(s.ID)
	title := firstNonEmpty(s.Title, s.RomanizedTitle, s.NativeTitle)
	wt := api.WorkTypeComic
	if strings.Contains(strings.ToLower(s.Type), "novel") {
		wt = api.WorkTypePublished
	}
	srcURL := s.CanonicalURL
	if srcURL == "" && s.ID > 0 {
		srcURL = fmt.Sprintf("%s/series/%d", base, s.ID)
	}
	var published string
	if s.Published != nil && s.Published.StartDate != "" {
		published = s.Published.StartDate
	} else if s.Year > 0 {
		published = strconv.Itoa(s.Year)
	}
	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: idStr,
		CoverURL:   s.coverURL(),
		SourceURL:  srcURL,
		Metadata: library.Metadata{
			Title:       title,
			Authors:     dedupStrings(s.Authors, s.Artists),
			Description: library.StripHTML(s.Description),
			Published:   published,
			Language:    s.OriginalLanguage,
			Tags:        capStrings(dedupStrings(s.Genres, s.Tags), 15),
			WorkType:    wt,
		},
	}
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		queryStr = strings.TrimSpace(q.ISBN)
	}
	if queryStr == "" {
		return nil, nil
	}
	params := url.Values{"q": {queryStr}, "limit": {"10"}}
	var res struct {
		Data []mbSeries `json:"data"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/v1/series/search?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Data))
	for i := range res.Data {
		out = append(out, res.Data[i].candidate(p.Base))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		Data *mbSeries `json:"data"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/v1/series/"+safeID, nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if res.Data == nil || res.Data.ID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return res.Data.candidate(p.Base), nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func dedupStrings(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, g := range groups {
		for _, s := range g {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			key := strings.ToLower(s)
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func capStrings(in []string, max int) []string {
	if len(in) <= max {
		return in
	}
	return in[:max]
}
