// Package openalex implements the OpenAlex CC0 academic metadata provider.
package openalex

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

const defaultBase = "https://api.openalex.org"

var descriptor = scrape.Descriptor{
	ID:               "openalex",
	Name:             "OpenAlex",
	Description:      "OpenAlex CC0 open scholarly catalog (works, authors, concepts, abstracts)",
	WorkType:         model.WorkTypePublished,
	WorkTypes:        []model.WorkType{model.WorkTypePublished, model.WorkTypeDocument},
	Languages:        []string{"global", "en"},
	DefaultPriority:  280,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	AuthEnvVars:      []string{"BOOKROOM_OPENALEX_API_KEY"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
	},
	SourceProject: "OpenAlex",
	DocsURL:       "https://docs.openalex.org/",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "contact",
			Label:       "Contact Email",
			Type:        "string",
			Description: "Optional email included in User-Agent / mailto for OpenAlex polite pool",
			Secret:      false,
			EnvVar:      "BOOKROOM_OPENALEX_CONTACT",
		},
	},
	SampleQuery: scrape.Query{
		Title:  "Designing Data-Intensive Applications",
		Author: "Martin Kleppmann",
	},
}

func init() {
	scrape.RegisterConfigured(descriptor, func(rc scrape.RuntimeConfig) (*Provider, error) {
		return New(
			rc.ResolveEnabled(scrape.EnabledEnvVar(descriptor.ID), descriptor.DefaultEnabled),
			rc.GetEnv("BOOKROOM_OPENALEX_API_KEY"),
			rc.Setting("contact", "BOOKROOM_OPENALEX_CONTACT", ""),
		), nil
	})
}

// Provider queries api.openalex.org.
type Provider struct {
	scrape.BaseProvider
	APIKey  string
	Contact string
	c       *scrape.HTTPClient
}

// New constructs an OpenAlex provider.
func New(enabled bool, apiKey, contact string) *Provider {
	ua := "BookRoom/1.0 (https://github.com/bookroom; self-hosted library)"
	contact = strings.TrimSpace(contact)
	if contact != "" {
		ua = fmt.Sprintf("BookRoom/1.0 (mailto:%s)", contact)
	}
	apiKey = strings.TrimSpace(apiKey)
	p := &Provider{APIKey: apiKey, Contact: contact}
	p.BaseProvider, p.c = scrape.NewBase(descriptor, enabled, defaultBase, ua, apiKey)
	return p
}

type oaWork struct {
	ID              string `json:"id"`
	DOI             string `json:"doi"`
	Title           string `json:"title"`
	DisplayName     string `json:"display_name"`
	PublicationYear int    `json:"publication_year"`
	PublicationDate string `json:"publication_date"`
	Language        string `json:"language"`
	Authorships     []struct {
		Author struct {
			DisplayName string `json:"display_name"`
		} `json:"author"`
		RawAuthorName string `json:"raw_author_name"`
	} `json:"authorships"`
	PrimaryLocation *struct {
		RawSourceName string `json:"raw_source_name"`
		Source        *struct {
			DisplayName string `json:"display_name"`
		} `json:"source"`
	} `json:"primary_location"`
	Topics []struct {
		DisplayName string `json:"display_name"`
	} `json:"topics"`
	Concepts []struct {
		DisplayName string `json:"display_name"`
	} `json:"concepts"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	params := url.Values{"per-page": {"10"}}
	term := q.ISBN
	if term == "" {
		term = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if term == "" {
		return nil, nil
	}
	params.Set("search", term)
	p.attachParams(params)

	var res struct {
		Results []oaWork `json:"results"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/works?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Results))
	for _, w := range res.Results {
		c := workToCandidate(w)
		if c.Title != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "https://openalex.org/")
	id = strings.TrimPrefix(id, "http://openalex.org/")
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	params := url.Values{}
	p.attachParams(params)
	u := p.Base + "/works/" + safeID
	if enc := params.Encode(); enc != "" {
		u += "?" + enc
	}
	var w oaWork
	if err := p.c.GetJSON(ctx, u, nil, &w); err != nil {
		return scrape.Candidate{}, err
	}
	c := workToCandidate(w)
	if c.Title == "" && c.ProviderID == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return c, nil
}

func (p *Provider) attachParams(params url.Values) {
	if p.APIKey != "" {
		params.Set("api_key", p.APIKey)
	}
	if p.Contact != "" {
		params.Set("mailto", p.Contact)
	}
}

func workToCandidate(w oaWork) scrape.Candidate {
	pid := strings.TrimPrefix(w.ID, "https://openalex.org/")
	pid = strings.TrimPrefix(pid, "http://openalex.org/")
	title := strings.TrimSpace(w.Title)
	if title == "" {
		title = strings.TrimSpace(w.DisplayName)
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: pid,
		SourceURL:  w.ID,
	}
	c.Title = title
	c.WorkType = model.WorkTypePublished
	c.Language = strings.TrimSpace(w.Language)
	if w.PublicationDate != "" {
		c.Published = w.PublicationDate
	} else if w.PublicationYear > 0 {
		c.Published = strconv.Itoa(w.PublicationYear)
	}
	if w.PrimaryLocation != nil {
		if w.PrimaryLocation.Source != nil && w.PrimaryLocation.Source.DisplayName != "" {
			c.Publisher = strings.TrimSpace(w.PrimaryLocation.Source.DisplayName)
		} else if w.PrimaryLocation.RawSourceName != "" {
			c.Publisher = strings.TrimSpace(w.PrimaryLocation.RawSourceName)
		}
	}
	for _, a := range w.Authorships {
		name := strings.TrimSpace(a.Author.DisplayName)
		if name == "" {
			name = strings.TrimSpace(a.RawAuthorName)
		}
		if name != "" {
			c.Authors = append(c.Authors, name)
		}
	}
	c.Description = reconstructAbstract(w.AbstractInvertedIndex)
	rawTags := make([]string, 0, len(w.Topics)+len(w.Concepts))
	for _, t := range w.Topics {
		rawTags = append(rawTags, t.DisplayName)
	}
	for _, con := range w.Concepts {
		rawTags = append(rawTags, con.DisplayName)
	}
	c.Tags = scrape.DedupStrings(rawTags)
	return c
}

func reconstructAbstract(idx map[string][]int) string {
	if len(idx) == 0 {
		return ""
	}
	maxPos := -1
	for _, positions := range idx {
		for _, pos := range positions {
			if pos > maxPos {
				maxPos = pos
			}
		}
	}
	if maxPos < 0 {
		return ""
	}
	words := make([]string, maxPos+1)
	for word, positions := range idx {
		for _, pos := range positions {
			if pos >= 0 && pos <= maxPos {
				words[pos] = word
			}
		}
	}
	var out []string
	for _, w := range words {
		if w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}
