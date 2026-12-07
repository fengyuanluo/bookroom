// Package ranobedb implements the RanobeDB light novel metadata provider.
package ranobedb

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase = "https://ranobedb.org"
	imageBase   = "https://images.ranobedb.org/"
)

var volRe = regexp.MustCompile(`(?i)\bvol\.?\s*(\d+(?:\.\d+)?)`)

var descriptor = scrape.Descriptor{
	ID:               "ranobedb",
	Name:             "RanobeDB",
	Description:      "RanobeDB open light novel database (series, volumes, ISBN-13, staff, and covers)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"ja", "en"},
	DefaultPriority:  130,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookLore / Grimmory / BookOrbit",
	DocsURL:       "https://ranobedb.org/api/v0",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "baseUrl",
			Label:        "API Base URL",
			Type:         "string",
			Description:  "RanobeDB base URL",
			Secret:       false,
			EnvVar:       "BOOKROOM_RANOBEDB_URL",
			DefaultValue: defaultBase,
		},
	},
	SampleQuery: scrape.Query{
		Title: "Spice and Wolf",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_RANOBEDB_ENABLED", descriptor.DefaultEnabled)
		base := rc.Setting("baseUrl", "BOOKROOM_RANOBEDB_URL", defaultBase)
		if rc.BaseURL != "" {
			base = rc.BaseURL
		}
		p := New(enabled, base)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		return p, nil
	})
}

// Provider queries the RanobeDB v0 JSON API.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a RanobeDB provider.
func New(enabled bool, base string) *Provider {
	if base == "" {
		base = defaultBase
	}
	return &Provider{
		On:   enabled,
		Base: strings.TrimRight(base, "/"),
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
		return false, "disabled by BOOKROOM_RANOBEDB_ENABLED"
	}
	return true, ""
}

type rdbImage struct {
	Filename string `json:"filename"`
}

type rdbBook struct {
	ID            int64     `json:"id"`
	Lang          string    `json:"lang"`
	OLang         string    `json:"olang"`
	Title         string    `json:"title"`
	TitleOrig     string    `json:"title_orig"`
	Description   string    `json:"description"`
	DescriptionJA string    `json:"description_ja"`
	CReleaseDate  int       `json:"c_release_date"`
	Image         *rdbImage `json:"image"`
	Editions      []struct {
		Staff []struct {
			RoleType string `json:"role_type"`
			Name     string `json:"name"`
		} `json:"staff"`
	} `json:"editions"`
	Releases []struct {
		Lang              string `json:"lang"`
		ISBN13            string `json:"isbn13"`
		Pages             *int   `json:"pages"`
		ReleaseDate       int    `json:"release_date"`
		ReleaseDateParsed string `json:"release_date_parsed"`
	} `json:"releases"`
	Publishers []struct {
		Name          string `json:"name"`
		PublisherType string `json:"publisher_type"`
		Lang          string `json:"lang"`
	} `json:"publishers"`
	Series *struct {
		Title     string `json:"title"`
		TitleOrig string `json:"title_orig"`
		Books     []struct {
			ID int64 `json:"id"`
		} `json:"books"`
		Tags []struct {
			Name string `json:"name"`
		} `json:"tags"`
	} `json:"series"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	kw := strings.TrimSpace(q.ISBN)
	if kw == "" {
		kw = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if kw == "" {
		return nil, nil
	}
	params := url.Values{"q": {kw}}
	var res struct {
		Books []rdbBook `json:"books"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/api/v0/books?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Books))
	for i := range res.Books {
		out = append(out, res.Books[i].candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		Book *rdbBook `json:"book"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/api/v0/book/"+id, nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if res.Book == nil || res.Book.ID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return res.Book.candidate(), nil
}

func (b *rdbBook) candidate() scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.FormatInt(b.ID, 10),
		SourceURL:  fmt.Sprintf("https://ranobedb.org/book/%d", b.ID),
	}
	c.Title = strings.TrimSpace(b.Title)
	if c.Title == "" {
		c.Title = strings.TrimSpace(b.TitleOrig)
	}
	c.Description = strings.TrimSpace(b.Description)
	if c.Description == "" {
		c.Description = strings.TrimSpace(b.DescriptionJA)
	}
	c.WorkType = api.WorkTypePublished
	c.Language = strings.TrimSpace(b.Lang)
	if c.Language == "" {
		c.Language = strings.TrimSpace(b.OLang)
	}

	// Cover URL must use image.filename, never c_image_id.
	if b.Image != nil && strings.TrimSpace(b.Image.Filename) != "" {
		c.CoverURL = imageBase + strings.TrimLeft(strings.TrimSpace(b.Image.Filename), "/")
	}

	c.Published = formatIntDate(b.CReleaseDate)

	for _, ed := range b.Editions {
		for _, st := range ed.Staff {
			if st.RoleType == "author" {
				if name := strings.TrimSpace(st.Name); name != "" && !slices.Contains(c.Authors, name) {
					c.Authors = append(c.Authors, name)
				}
			}
		}
	}

	// Pick release matching book.Lang first, then fallback to first available.
	for pass := range 2 {
		for _, rel := range b.Releases {
			if pass == 0 && b.Lang != "" && rel.Lang != b.Lang {
				continue
			}
			if c.ISBN == "" && rel.ISBN13 != "" {
				if isbn, ok := library.NormalizeISBN(rel.ISBN13); ok {
					c.ISBN = isbn
				}
			}
			if c.PageCount == nil && rel.Pages != nil && *rel.Pages > 0 {
				c.PageCount = new(*rel.Pages)
			}
			if c.Published == "" {
				if rel.ReleaseDateParsed != "" {
					c.Published = rel.ReleaseDateParsed
				} else {
					c.Published = formatIntDate(rel.ReleaseDate)
				}
			}
		}
	}

	// Publisher: prefer publisher_type == "publisher" matching book.Lang.
	for pass := range 3 {
		if c.Publisher != "" {
			break
		}
		for _, pub := range b.Publishers {
			if pass == 0 && (pub.PublisherType != "publisher" || (b.Lang != "" && pub.Lang != b.Lang)) {
				continue
			}
			if pass == 1 && pub.PublisherType != "publisher" {
				continue
			}
			if name := strings.TrimSpace(pub.Name); name != "" {
				c.Publisher = name
				break
			}
		}
	}

	if b.Series != nil {
		c.Series = strings.TrimSpace(b.Series.Title)
		if c.Series == "" {
			c.Series = strings.TrimSpace(b.Series.TitleOrig)
		}
		for idx, sb := range b.Series.Books {
			if sb.ID == b.ID {
				c.SeriesIndex = new(float64(idx + 1))
				break
			}
		}
		for _, t := range b.Series.Tags {
			if name := strings.TrimSpace(t.Name); name != "" && !slices.Contains(c.Tags, name) {
				c.Tags = append(c.Tags, name)
			}
		}
	}
	if c.SeriesIndex == nil {
		if m := volRe.FindStringSubmatch(c.Title); len(m) == 2 {
			if idx, err := strconv.ParseFloat(m[1], 64); err == nil && idx > 0 {
				c.SeriesIndex = new(idx)
			}
		}
	}

	return c
}

func formatIntDate(d int) string {
	if d <= 0 {
		return ""
	}
	s := strconv.Itoa(d)
	if len(s) == 8 {
		return s[:4] + "-" + s[4:6] + "-" + s[6:8]
	}
	if len(s) == 6 {
		return s[:4] + "-" + s[4:6]
	}
	return s
}
