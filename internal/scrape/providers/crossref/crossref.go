// Package crossref implements the Crossref metadata provider for academic works and DOIs.
package crossref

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

const defaultBase = "https://api.crossref.org"

var descriptor = scrape.Descriptor{
	ID:               "crossref",
	Name:             "Crossref",
	Description:      "Crossref academic monographs, conference proceedings, and DOI metadata",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeDocument},
	Languages:        []string{"global", "en"},
	DefaultPriority:  270,
	DefaultEnabled:   false,
	DefaultRateLimit: 3,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
	},
	SourceProject: "Crossref",
	DocsURL:       "https://api.crossref.org/swagger-ui/index.html",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "contact",
			Label:       "Contact Email",
			Type:        "string",
			Description: "Optional email for Crossref Polite Pool User-Agent (mailto:...)",
			Secret:      false,
			EnvVar:      "BOOKROOM_CROSSREF_CONTACT",
		},
	},
	SampleQuery: scrape.Query{
		Title: "Introduction to Algorithms",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_CROSSREF_ENABLED", descriptor.DefaultEnabled)
		contact := rc.Setting("contact", "BOOKROOM_CROSSREF_CONTACT", "")
		p := New(enabled, contact)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries api.crossref.org.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Crossref provider.
func New(enabled bool, contact string) *Provider {
	ua := "BookRoom/1.0 (https://github.com/bookroom; self-hosted library)"
	if contact = strings.TrimSpace(contact); contact != "" {
		ua = fmt.Sprintf("BookRoom/1.0 (mailto:%s)", contact)
	}
	return &Provider{
		On:   enabled,
		Base: defaultBase,
		c:    scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ua),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_CROSSREF_ENABLED"
	}
	return true, ""
}

type crDateParts struct {
	DateParts [][]int `json:"date-parts"`
}

type crAuthor struct {
	Given  string `json:"given"`
	Family string `json:"family"`
	Name   string `json:"name"`
}

type crWork struct {
	DOI             string      `json:"DOI"`
	URL             string      `json:"URL"`
	Title           []string    `json:"title"`
	Subtitle        []string    `json:"subtitle"`
	Author          []crAuthor  `json:"author"`
	Editor          []crAuthor  `json:"editor"`
	Publisher       string      `json:"publisher"`
	PublishedPrint  crDateParts `json:"published-print"`
	PublishedOnline crDateParts `json:"published-online"`
	Published       crDateParts `json:"published"`
	Issued          crDateParts `json:"issued"`
	ISBN            []string    `json:"ISBN"`
	Abstract        string      `json:"abstract"`
	Subject         []string    `json:"subject"`
	Language        string      `json:"language"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	params := url.Values{"rows": {"10"}}
	if q.ISBN != "" {
		params.Set("filter", "isbn:"+q.ISBN)
	} else {
		term := strings.TrimSpace(q.Title + " " + q.Author)
		if term == "" {
			return nil, nil
		}
		params.Set("query.bibliographic", term)
	}
	var res struct {
		Message struct {
			Items []crWork `json:"items"`
		} `json:"message"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/works?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Message.Items))
	for _, w := range res.Message.Items {
		c := workToCandidate(w, q.ISBN)
		if c.Title != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "https://doi.org/")
	id = strings.TrimPrefix(id, "http://doi.org/")
	safeDOI, err := scrape.SafeDOIPath(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		Message crWork `json:"message"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/works/"+safeDOI, nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	c := workToCandidate(res.Message, "")
	if c.Title == "" && c.ProviderID == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return c, nil
}

func workToCandidate(w crWork, preferredISBN string) scrape.Candidate {
	sourceURL := w.URL
	if sourceURL == "" && w.DOI != "" {
		sourceURL = "https://doi.org/" + w.DOI
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: w.DOI,
		SourceURL:  sourceURL,
	}
	if len(w.Title) > 0 {
		c.Title = strings.TrimSpace(w.Title[0])
	}
	if len(w.Subtitle) > 0 && strings.TrimSpace(w.Subtitle[0]) != "" && c.Title != "" {
		c.Title += ": " + strings.TrimSpace(w.Subtitle[0])
	}
	c.WorkType = api.WorkTypePublished
	c.Authors = extractAuthors(w.Author)
	if len(c.Authors) == 0 {
		c.Authors = extractAuthors(w.Editor)
	}
	c.Publisher = strings.TrimSpace(w.Publisher)
	c.Published = formatDateParts(w.PublishedPrint, w.Published, w.PublishedOnline, w.Issued)
	c.Language = strings.TrimSpace(w.Language)
	c.Description = library.StripHTML(w.Abstract)
	c.ISBN = scrape.PickISBN(w.ISBN, preferredISBN)
	c.Tags = scrape.DedupStrings(w.Subject)
	return c
}

func extractAuthors(list []crAuthor) []string {
	var out []string
	for _, a := range list {
		name := strings.TrimSpace(strings.TrimSpace(a.Given) + " " + strings.TrimSpace(a.Family))
		if name == "" {
			name = strings.TrimSpace(a.Name)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func formatDateParts(candidates ...crDateParts) string {
	for _, dp := range candidates {
		if len(dp.DateParts) == 0 || len(dp.DateParts[0]) == 0 {
			continue
		}
		parts := dp.DateParts[0]
		switch len(parts) {
		case 1:
			return strconv.Itoa(parts[0])
		case 2:
			return fmt.Sprintf("%04d-%02d", parts[0], parts[1])
		default:
			return fmt.Sprintf("%04d-%02d-%02d", parts[0], parts[1], parts[2])
		}
	}
	return ""
}
