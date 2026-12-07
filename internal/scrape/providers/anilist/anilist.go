// Package anilist implements the AniList GraphQL metadata provider.
package anilist

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultEndpoint = "https://graphql.anilist.co"

var descriptor = scrape.Descriptor{
	ID:               "anilist",
	Name:             "AniList",
	Description:      "AniList GraphQL manga and light novel metadata database",
	WorkType:         api.WorkTypeComic,
	WorkTypes:        []api.WorkType{api.WorkTypeComic, api.WorkTypePublished},
	Languages:        []string{"ja", "en"},
	DefaultPriority:  150,
	DefaultEnabled:   true,
	DefaultRateLimit: 1.5,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Komf / Kavita",
	DocsURL:       "https://anilist.gitbook.io/anilist-apiv2-docs/",
	SampleQuery: scrape.Query{
		Title: "Berserk",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_ANILIST_ENABLED", descriptor.DefaultEnabled)
		p := New(enabled)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Endpoint = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the AniList GraphQL API.
type Provider struct {
	On       bool
	Endpoint string
	c        *scrape.HTTPClient
}

// New constructs an AniList provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:       enabled,
		Endpoint: defaultEndpoint,
		c:        scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ""),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_ANILIST_ENABLED"
	}
	return true, ""
}

const searchQuery = `query ($q: String) {
  Page(perPage: 10) {
    media(search: $q, type: MANGA) {
      id
      format
      title { romaji english native }
      description(asHtml: false)
      startDate { year month day }
      genres
      tags { name }
      coverImage { extraLarge large }
      staff(perPage: 5) { edges { role node { name { full } } } }
      siteUrl
    }
  }
}`

const getQuery = `query ($id: Int) {
  Media(id: $id, type: MANGA) {
    id
    format
    title { romaji english native }
    description(asHtml: false)
    startDate { year month day }
    genres
    tags { name }
    coverImage { extraLarge large }
    staff(perPage: 5) { edges { role node { name { full } } } }
    siteUrl
  }
}`

type alMedia struct {
	ID     int    `json:"id"`
	Format string `json:"format"`
	Title  struct {
		Romaji  string `json:"romaji"`
		English string `json:"english"`
		Native  string `json:"native"`
	} `json:"title"`
	Description string `json:"description"`
	StartDate   struct {
		Year  int `json:"year"`
		Month int `json:"month"`
		Day   int `json:"day"`
	} `json:"startDate"`
	Genres []string `json:"genres"`
	Tags   []struct {
		Name string `json:"name"`
	} `json:"tags"`
	CoverImage struct {
		ExtraLarge string `json:"extraLarge"`
		Large      string `json:"large"`
	} `json:"coverImage"`
	Staff struct {
		Edges []struct {
			Role string `json:"role"`
			Node struct {
				Name struct {
					Full string `json:"full"`
				} `json:"name"`
			} `json:"node"`
		} `json:"edges"`
	} `json:"staff"`
	SiteURL string `json:"siteUrl"`
}

func (m *alMedia) candidate() scrape.Candidate {
	title := m.Title.English
	if title == "" {
		title = m.Title.Romaji
	}
	if title == "" {
		title = m.Title.Native
	}
	cover := m.CoverImage.ExtraLarge
	if cover == "" {
		cover = m.CoverImage.Large
	}
	var published string
	if m.StartDate.Year > 0 {
		switch {
		case m.StartDate.Month > 0 && m.StartDate.Day > 0:
			published = fmt.Sprintf("%04d-%02d-%02d", m.StartDate.Year, m.StartDate.Month, m.StartDate.Day)
		case m.StartDate.Month > 0:
			published = fmt.Sprintf("%04d-%02d", m.StartDate.Year, m.StartDate.Month)
		default:
			published = strconv.Itoa(m.StartDate.Year)
		}
	}
	var authors []string
	seenAuthors := map[string]struct{}{}
	for _, e := range m.Staff.Edges {
		if !isAuthorRole(e.Role) {
			continue
		}
		name := strings.TrimSpace(e.Node.Name.Full)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seenAuthors[key]; !ok {
			seenAuthors[key] = struct{}{}
			authors = append(authors, name)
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
	for _, g := range m.Genres {
		addTag(g)
	}
	for _, t := range m.Tags {
		addTag(t.Name)
	}
	wt := api.WorkTypeComic
	if strings.EqualFold(m.Format, "NOVEL") {
		wt = api.WorkTypePublished
	}
	srcURL := m.SiteURL
	if srcURL == "" && m.ID > 0 {
		srcURL = fmt.Sprintf("https://anilist.co/manga/%d", m.ID)
	}
	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.Itoa(m.ID),
		CoverURL:   cover,
		SourceURL:  srcURL,
		Metadata: library.Metadata{
			Title:       title,
			Authors:     authors,
			Description: library.StripHTML(m.Description),
			Published:   published,
			Tags:        tags,
			WorkType:    wt,
		},
	}
}

func isAuthorRole(role string) bool {
	r := strings.ToLower(role)
	return strings.Contains(r, "story") ||
		strings.Contains(r, "art") ||
		strings.Contains(r, "author") ||
		strings.Contains(r, "original creator") ||
		strings.Contains(r, "writer") ||
		strings.Contains(r, "illustrator")
}

func (p *Provider) query(ctx context.Context, q string, vars map[string]any, out any) error {
	var res struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := p.c.PostJSON(ctx, p.Endpoint, http.Header{}, map[string]any{
		"query":     q,
		"variables": vars,
	}, &res); err != nil {
		return err
	}
	if len(res.Errors) > 0 {
		return fmt.Errorf("anilist: %s", res.Errors[0].Message)
	}
	if len(res.Data) == 0 || string(res.Data) == "null" {
		return scrape.ErrNotFound
	}
	return json.Unmarshal(res.Data, out)
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		return nil, nil
	}
	var data struct {
		Page struct {
			Media []alMedia `json:"media"`
		} `json:"Page"`
	}
	if err := p.query(ctx, searchQuery, map[string]any{"q": queryStr}, &data); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(data.Page.Media))
	for i := range data.Page.Media {
		out = append(out, data.Page.Media[i].candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	numID, err := strconv.Atoi(strings.TrimSpace(id))
	if err != nil || numID <= 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var data struct {
		Media *alMedia `json:"Media"`
	}
	if err := p.query(ctx, getQuery, map[string]any{"id": numID}, &data); err != nil {
		return scrape.Candidate{}, err
	}
	if data.Media == nil || data.Media.ID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return data.Media.candidate(), nil
}
