// Package dnb implements the German National Library (DNB) SRU MARC21-XML metadata provider.
package dnb

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase      = "https://services.dnb.de"
	defaultCoverBase = "https://portal.dnb.de"
)

var (
	pagesRe = regexp.MustCompile(`\b(\d{1,5})\s*(?:Seiten|S\.|p\.|pages?)\b`)
	yearRe  = regexp.MustCompile(`\b(1[5-9]\d{2}|20\d{2})\b`)
	floatRe = regexp.MustCompile(`(\d+(?:[.,]\d+)?)`)
)

var descriptor = scrape.Descriptor{
	ID:               "dnb",
	Name:             "Deutsche Nationalbibliothek (DNB)",
	Description:      "German National Library SRU MARC21-XML bibliographic catalog",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"de"},
	DefaultPriority:  290,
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
	DocsURL:       "https://www.dnb.de/EN/Professionell/Metadatendienste/Datenbezug/SRU/sru_node.html",
	SampleQuery: scrape.Query{
		Title:  "Der Prozess",
		Author: "Franz Kafka",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_DNB_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries services.dnb.de SRU MARC21-XML.
type Provider struct {
	On        bool
	Base      string
	CoverBase string
	c         *scrape.HTTPClient
}

// New constructs a DNB provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:        enabled,
		Base:      defaultBase,
		CoverBase: defaultCoverBase,
		c:         scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, ""),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_DNB_ENABLED"
	}
	return true, ""
}

type sruResponse struct {
	Records struct {
		Record []struct {
			RecordData struct {
				Record marcRecord `xml:"record"`
			} `xml:"recordData"`
		} `xml:"record"`
	} `xml:"records"`
}

type marcRecord struct {
	ControlFields []struct {
		Tag   string `xml:"tag,attr"`
		Value string `xml:",chardata"`
	} `xml:"controlfield"`
	DataFields []struct {
		Tag       string `xml:"tag,attr"`
		Subfields []struct {
			Code  string `xml:"code,attr"`
			Value string `xml:",chardata"`
		} `xml:"subfield"`
	} `xml:"datafield"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := buildSRUQuery(q)
	if queryStr == "" {
		return nil, nil
	}
	return p.querySRU(ctx, queryStr, 10, q.ISBN)
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "https://d-nb.info/")
	id = strings.TrimPrefix(id, "http://d-nb.info/")
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	cands, err := p.querySRU(ctx, "idn="+id, 1, "")
	if err != nil {
		return scrape.Candidate{}, err
	}
	if len(cands) == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return cands[0], nil
}

func (p *Provider) querySRU(ctx context.Context, queryStr string, maxRecords int, preferredISBN string) ([]scrape.Candidate, error) {
	params := url.Values{
		"version":        {"1.1"},
		"operation":      {"searchRetrieve"},
		"recordSchema":   {"MARC21-xml"},
		"maximumRecords": {strconv.Itoa(maxRecords)},
		"query":          {queryStr},
	}
	var resp sruResponse
	if err := p.c.GetXML(ctx, p.Base+"/sru/dnb?"+params.Encode(), nil, &resp); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(resp.Records.Record))
	for _, rec := range resp.Records.Record {
		c := p.marcToCandidate(rec.RecordData.Record, preferredISBN)
		if c.Title != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

func buildSRUQuery(q scrape.Query) string {
	if q.ISBN != "" {
		return "num=" + q.ISBN
	}
	title := escapeSRU(q.Title)
	author := escapeSRU(q.Author)
	switch {
	case title != "" && author != "":
		return `tit="` + title + `" and per="` + author + `"`
	case title != "":
		return `tit="` + title + `"`
	case author != "":
		return `per="` + author + `"`
	default:
		return ""
	}
}

func escapeSRU(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), `"`, `\"`)
}

func (p *Provider) marcToCandidate(rec marcRecord, preferredISBN string) scrape.Candidate {
	var idn string
	for _, cf := range rec.ControlFields {
		if cf.Tag == "001" {
			idn = strings.TrimSpace(cf.Value)
			break
		}
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: idn,
	}
	c.WorkType = api.WorkTypePublished
	if idn != "" {
		c.SourceURL = "https://d-nb.info/" + idn
	}

	var isbns []string
	var authors []string
	authorSeen := map[string]struct{}{}
	var tags []string
	tagSeen := map[string]struct{}{}

	for _, df := range rec.DataFields {
		subs := map[string][]string{}
		for _, sf := range df.Subfields {
			val := cleanMARC(sf.Value)
			if val != "" {
				subs[sf.Code] = append(subs[sf.Code], val)
			}
		}
		switch df.Tag {
		case "020":
			isbns = append(isbns, subs["a"]...)
		case "041":
			if c.Language == "" && len(subs["a"]) > 0 {
				c.Language = mapLang(subs["a"][0])
			}
		case "100", "700":
			for _, a := range subs["a"] {
				addUnique(&authors, authorSeen, a)
			}
		case "245":
			if c.Title == "" && len(subs["a"]) > 0 {
				c.Title = subs["a"][0]
				if len(subs["b"]) > 0 {
					c.Title += ": " + subs["b"][0]
				}
			}
		case "264", "260":
			if c.Publisher == "" && len(subs["b"]) > 0 {
				c.Publisher = subs["b"][0]
			}
			if c.Published == "" && len(subs["c"]) > 0 {
				c.Published = extractYear(subs["c"][0])
			}
		case "300":
			if c.PageCount == nil && len(subs["a"]) > 0 {
				if pages := extractPages(subs["a"][0]); pages > 0 {
					c.PageCount = &pages
				}
			}
		case "490", "830":
			if c.Series == "" && len(subs["a"]) > 0 {
				c.Series = subs["a"][0]
				if len(subs["v"]) > 0 {
					if idx := parseSeriesIndex(subs["v"][0]); idx != nil {
						c.SeriesIndex = idx
					}
				}
			}
		case "650", "655":
			for _, t := range subs["a"] {
				addUnique(&tags, tagSeen, t)
			}
		}
	}

	c.Authors = authors
	c.Tags = tags
	c.ISBN = pickISBN(isbns, preferredISBN)
	if c.ISBN != "" && p.CoverBase != "" {
		c.CoverURL = p.CoverBase + "/opac/mvb/cover?isbn=" + url.QueryEscape(c.ISBN)
	}
	return c
}

func cleanMARC(s string) string {
	s = strings.ReplaceAll(s, "\u0098", "")
	s = strings.ReplaceAll(s, "\u009c", "")
	return strings.TrimSpace(s)
}

func addUnique(dst *[]string, seen map[string]struct{}, v string) {
	if v == "" {
		return
	}
	if _, ok := seen[v]; ok {
		return
	}
	seen[v] = struct{}{}
	*dst = append(*dst, v)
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

func extractYear(s string) string {
	if m := yearRe.FindString(s); m != "" {
		return m
	}
	return strings.TrimSpace(s)
}

func extractPages(s string) int {
	if m := pagesRe.FindStringSubmatch(s); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func parseSeriesIndex(s string) *float64 {
	m := floatRe.FindString(s)
	if m == "" {
		return nil
	}
	m = strings.ReplaceAll(m, ",", ".")
	v, err := strconv.ParseFloat(m, 64)
	if err != nil {
		return nil
	}
	return &v
}

func mapLang(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "ger", "deu", "de":
		return "de"
	case "eng", "en":
		return "en"
	case "fre", "fra", "fr":
		return "fr"
	case "spa", "es":
		return "es"
	case "ita", "it":
		return "it"
	case "rus", "ru":
		return "ru"
	default:
		return strings.ToLower(strings.TrimSpace(code))
	}
}
