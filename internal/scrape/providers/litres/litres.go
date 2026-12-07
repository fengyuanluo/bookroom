// Package litres implements the LitRes.ru metadata provider.
package litres

import (
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase    = "https://api.litres.ru"
	defaultWebBase = "https://www.litres.ru"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

var descriptor = scrape.Descriptor{
	ID:               "litres",
	Name:             "LitRes (Литрес)",
	Description:      "LitRes Russian e-book catalog (api.litres.ru)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"ru"},
	DefaultPriority:  340,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Calibre-Web-Automated",
	DocsURL:       "https://www.litres.ru/",
	SampleQuery: scrape.Query{
		Title: "Солярис",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_LITRES_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries api.litres.ru.
type Provider struct {
	On      bool
	Base    string
	WebBase string
	c       *scrape.HTTPClient
}

// New constructs a LitRes provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:      enabled,
		Base:    defaultBase,
		WebBase: defaultWebBase,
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
		return false, "disabled by BOOKROOM_LITRES_ENABLED"
	}
	return true, ""
}

type litresArt struct {
	ID              int             `json:"id"`
	Title           string          `json:"title"`
	Subtitle        string          `json:"subtitle"`
	CoverURL        string          `json:"cover_url"`
	URL             string          `json:"url"`
	LanguageCode    string          `json:"language_code"`
	ISBN            string          `json:"isbn"`
	DateWrittenAt   string          `json:"date_written_at"`
	PublicationDate string          `json:"publication_date"`
	AvailableFrom   string          `json:"available_from"`
	HTMLAnnotation  string          `json:"html_annotation"`
	Publisher       json.RawMessage `json:"publisher"`
	Persons         []struct {
		FullName string `json:"full_name"`
		Role     string `json:"role"`
	} `json:"persons"`
	Genres []struct {
		Name string `json:"name"`
	} `json:"genres"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Series []struct {
		Name   string   `json:"name"`
		Number *float64 `json:"number"`
	} `json:"series"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := q.ISBN
	if term == "" {
		term = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if term == "" {
		return nil, nil
	}
	params := url.Values{
		"q":     {term},
		"limit": {"10"},
		"types": {"text_book"},
	}
	var res struct {
		Payload struct {
			Data []struct {
				Type     string    `json:"type"`
				Instance litresArt `json:"instance"`
			} `json:"data"`
		} `json:"payload"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/foundation/api/search?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Payload.Data))
	for _, item := range res.Payload.Data {
		if item.Instance.ID <= 0 || strings.TrimSpace(item.Instance.Title) == "" {
			continue
		}
		out = append(out, p.artToCandidate(item.Instance))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if _, err := strconv.Atoi(id); err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		Payload struct {
			Data litresArt `json:"data"`
		} `json:"payload"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/foundation/api/arts/"+id, nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if res.Payload.Data.ID <= 0 && res.Payload.Data.Title == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return p.artToCandidate(res.Payload.Data), nil
}

func (p *Provider) artToCandidate(a litresArt) scrape.Candidate {
	title := strings.TrimSpace(a.Title)
	if sub := strings.TrimSpace(a.Subtitle); sub != "" && title != "" {
		title += ": " + sub
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.Itoa(a.ID),
		SourceURL:  p.resolveURL(a.URL),
		CoverURL:   p.resolveURL(a.CoverURL),
	}
	c.Title = title
	c.WorkType = api.WorkTypePublished
	c.Language = strings.TrimSpace(a.LanguageCode)
	c.Publisher = parsePublisher(a.Publisher)
	c.Description = cleanHTML(a.HTMLAnnotation)
	if n, ok := library.NormalizeISBN(a.ISBN); ok {
		c.ISBN = n
	}
	c.Published = firstDate(a.PublicationDate, a.DateWrittenAt, a.AvailableFrom)
	for _, person := range a.Persons {
		if person.Role != "" && person.Role != "author" {
			continue
		}
		if name := strings.TrimSpace(person.FullName); name != "" {
			c.Authors = append(c.Authors, name)
		}
	}
	if len(a.Series) > 0 && strings.TrimSpace(a.Series[0].Name) != "" {
		c.Series = strings.TrimSpace(a.Series[0].Name)
		c.SeriesIndex = a.Series[0].Number
	}
	seen := map[string]struct{}{}
	for _, g := range a.Genres {
		addTag(&c.Tags, seen, g.Name)
	}
	for _, t := range a.Tags {
		addTag(&c.Tags, seen, t.Name)
	}
	return c
}

func (p *Provider) resolveURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	return p.WebBase + raw
}

func parsePublisher(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		if obj.Name != "" {
			return strings.TrimSpace(obj.Name)
		}
		return strings.TrimSpace(obj.Title)
	}
	return ""
}

func firstDate(candidates ...string) string {
	for _, d := range candidates {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if len(d) >= 10 && d[4] == '-' && d[7] == '-' {
			return d[:10]
		}
		return d
	}
	return ""
}

func cleanHTML(raw string) string {
	if raw == "" {
		return ""
	}
	s := htmlTagRe.ReplaceAllString(raw, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func addTag(tags *[]string, seen map[string]struct{}, raw string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return
	}
	if _, ok := seen[s]; ok {
		return
	}
	seen[s] = struct{}{}
	*tags = append(*tags, s)
}
