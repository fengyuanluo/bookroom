// Package mangadex implements the MangaDex REST API v5 metadata provider.
package mangadex

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase        = "https://api.mangadex.org"
	defaultUploadsBase = "https://uploads.mangadex.org"
)

var langPriority = []string{"zh", "zh-hk", "en", "ja", "ja-ro"}

var descriptor = scrape.Descriptor{
	ID:               "mangadex",
	Name:             "MangaDex",
	Description:      "MangaDex public API v5 multi-language manga metadata and covers",
	WorkType:         api.WorkTypeComic,
	WorkTypes:        []api.WorkType{api.WorkTypeComic},
	Languages:        []string{"global", "ja", "en", "zh"},
	DefaultPriority:  230,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Komf",
	DocsURL:       "https://api.mangadex.org/docs/",
	SampleQuery: scrape.Query{
		Title: "Berserk",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_MANGADEX_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries the MangaDex v5 API.
type Provider struct {
	On          bool
	Base        string
	UploadsBase string
	c           *scrape.HTTPClient
}

// New constructs a MangaDex provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:          enabled,
		Base:        defaultBase,
		UploadsBase: defaultUploadsBase,
		c:           scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ""),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_MANGADEX_ENABLED"
	}
	return true, ""
}

type mdTag struct {
	Attributes struct {
		Name map[string]string `json:"name"`
	} `json:"attributes"`
}

type mdRel struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Attributes json.RawMessage `json:"attributes"`
}

type mdManga struct {
	ID         string `json:"id"`
	Attributes struct {
		Title            map[string]string   `json:"title"`
		AltTitles        []map[string]string `json:"altTitles"`
		Description      map[string]string   `json:"description"`
		OriginalLanguage string              `json:"originalLanguage"`
		Year             int                 `json:"year"`
		Tags             []mdTag             `json:"tags"`
	} `json:"attributes"`
	Relationships []mdRel `json:"relationships"`
}

func pickLocalized(primary map[string]string, alts []map[string]string) string {
	for _, lang := range langPriority {
		if v := strings.TrimSpace(primary[lang]); v != "" {
			return v
		}
		for _, m := range alts {
			if v := strings.TrimSpace(m[lang]); v != "" {
				return v
			}
		}
	}
	for _, v := range primary {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	for _, m := range alts {
		for _, v := range m {
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func (m *mdManga) candidate(uploadsBase string) scrape.Candidate {
	title := pickLocalized(m.Attributes.Title, m.Attributes.AltTitles)
	desc := library.StripHTML(pickLocalized(m.Attributes.Description, nil))

	var authors []string
	seenAuthors := map[string]struct{}{}
	var coverURL string

	for _, rel := range m.Relationships {
		if len(rel.Attributes) == 0 || string(rel.Attributes) == "null" {
			continue
		}
		switch rel.Type {
		case "author", "artist":
			var attr struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(rel.Attributes, &attr) == nil {
				name := strings.TrimSpace(attr.Name)
				if name != "" {
					key := strings.ToLower(name)
					if _, ok := seenAuthors[key]; !ok {
						seenAuthors[key] = struct{}{}
						authors = append(authors, name)
					}
				}
			}
		case "cover_art":
			if coverURL == "" {
				var attr struct {
					FileName string `json:"fileName"`
				}
				if json.Unmarshal(rel.Attributes, &attr) == nil && attr.FileName != "" {
					coverURL = strings.TrimRight(uploadsBase, "/") + "/covers/" + m.ID + "/" + attr.FileName
				}
			}
		}
	}

	var tags []string
	seenTags := map[string]struct{}{}
	for _, t := range m.Attributes.Tags {
		name := pickLocalized(t.Attributes.Name, nil)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seenTags[key]; !ok {
			seenTags[key] = struct{}{}
			tags = append(tags, name)
			if len(tags) >= 15 {
				break
			}
		}
	}

	var published string
	if m.Attributes.Year > 0 {
		published = strconv.Itoa(m.Attributes.Year)
	}

	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: m.ID,
		CoverURL:   coverURL,
		SourceURL:  "https://mangadex.org/title/" + m.ID,
		Metadata: library.Metadata{
			Title:       title,
			Authors:     authors,
			Description: desc,
			Published:   published,
			Language:    m.Attributes.OriginalLanguage,
			Tags:        tags,
			WorkType:    api.WorkTypeComic,
		},
	}
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		return nil, nil
	}
	params := url.Values{
		"title":      {queryStr},
		"limit":      {"10"},
		"includes[]": {"author", "artist", "cover_art"},
	}
	var res struct {
		Data []mdManga `json:"data"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/manga?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Data))
	for i := range res.Data {
		out = append(out, res.Data[i].candidate(p.UploadsBase))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	params := url.Values{
		"includes[]": {"author", "artist", "cover_art"},
	}
	var res struct {
		Data *mdManga `json:"data"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/manga/"+safeID+"?"+params.Encode(), nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if res.Data == nil || res.Data.ID == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return res.Data.candidate(p.UploadsBase), nil
}
