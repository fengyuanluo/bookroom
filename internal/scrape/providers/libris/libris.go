// Package libris implements the Swedish National Library (Libris) metadata provider.
package libris

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://libris.kb.se"

var yearRe = regexp.MustCompile(`\b(1[5-9]\d{2}|20\d{2})\b`)

var descriptor = scrape.Descriptor{
	ID:               "libris",
	Name:             "Libris (Kungliga biblioteket)",
	Description:      "National Library of Sweden (Libris) xsearch JSON bibliographic catalog",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"sv", "en"},
	DefaultPriority:  300,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
	},
	SourceProject: "BookOrbit",
	DocsURL:       "https://libris.kb.se/help/xsearch_eng.jsp",
	SampleQuery: scrape.Query{
		Title: "Pippi Långstrump",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_LIBRIS_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries libris.kb.se/xsearch.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Libris provider.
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
		return false, "disabled by BOOKROOM_LIBRIS_ENABLED"
	}
	return true, ""
}

// flexStrings decodes either a JSON string or an array of JSON strings.
type flexStrings []string

func (f *flexStrings) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if single = strings.TrimSpace(single); single != "" {
			*f = flexStrings{single}
		}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(data, &multi); err != nil {
		return err
	}
	for _, s := range multi {
		if s = strings.TrimSpace(s); s != "" {
			*f = append(*f, s)
		}
	}
	return nil
}

type librisItem struct {
	Identifier string      `json:"identifier"`
	Title      flexStrings `json:"title"`
	Creator    flexStrings `json:"creator"`
	Publisher  flexStrings `json:"publisher"`
	Date       flexStrings `json:"date"`
	ISBN       flexStrings `json:"isbn"`
	Language   flexStrings `json:"language"`
	Subject    flexStrings `json:"subject"`
	Type       flexStrings `json:"type"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := ""
	if q.ISBN != "" {
		queryStr = "ISBN:" + q.ISBN
	} else {
		queryStr = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if queryStr == "" {
		return nil, nil
	}
	return p.queryXSearch(ctx, queryStr, 10, q.ISBN)
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "https://libris.kb.se/bib/")
	id = strings.TrimPrefix(id, "http://libris.kb.se/bib/")
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	cands, err := p.queryXSearch(ctx, "ONR:"+id, 1, "")
	if err != nil {
		return scrape.Candidate{}, err
	}
	if len(cands) == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return cands[0], nil
}

func (p *Provider) queryXSearch(ctx context.Context, queryStr string, n int, preferredISBN string) ([]scrape.Candidate, error) {
	params := url.Values{
		"query":  {queryStr},
		"format": {"json"},
		"n":      {strconvItoa(n)},
	}
	var res struct {
		XSearch struct {
			List []librisItem `json:"list"`
		} `json:"xsearch"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/xsearch?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.XSearch.List))
	for _, item := range res.XSearch.List {
		c := itemToCandidate(item, preferredISBN)
		if c.Title != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

func itemToCandidate(item librisItem, preferredISBN string) scrape.Candidate {
	pid := strings.TrimPrefix(item.Identifier, "https://libris.kb.se/bib/")
	pid = strings.TrimPrefix(pid, "http://libris.kb.se/bib/")
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: pid,
		SourceURL:  item.Identifier,
	}
	c.WorkType = api.WorkTypePublished
	if len(item.Title) > 0 {
		c.Title = item.Title[0]
	}
	c.Authors = []string(item.Creator)
	if len(item.Publisher) > 0 {
		c.Publisher = item.Publisher[0]
	}
	c.Published = pickDate(item.Date)
	c.ISBN = pickISBN(item.ISBN, preferredISBN)
	if len(item.Language) > 0 {
		c.Language = mapLang(item.Language[0])
	}
	c.Tags = dedupe(item.Subject)
	return c
}

func pickDate(dates []string) string {
	for _, d := range dates {
		if m := yearRe.FindString(d); m != "" {
			return m
		}
	}
	if len(dates) > 0 {
		return dates[0]
	}
	return ""
}

func pickISBN(raw []string, preferred string) string {
	first := ""
	for _, s := range raw {
		n, ok := library.NormalizeISBN(s)
		if !ok {
			continue
		}
		if preferred != "" && n == preferred {
			return n
		}
		if first == "" {
			first = n
		}
	}
	return first
}

func dedupe(in []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func mapLang(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "swe", "sv":
		return "sv"
	case "eng", "en":
		return "en"
	case "ger", "deu", "de":
		return "de"
	case "fre", "fra", "fr":
		return "fr"
	default:
		return strings.ToLower(strings.TrimSpace(code))
	}
}

func strconvItoa(n int) string {
	if n <= 0 {
		return "10"
	}
	const digits = "0123456789"
	if n < 10 {
		return digits[n : n+1]
	}
	return "10"
}
