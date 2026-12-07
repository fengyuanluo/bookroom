// Package ndl implements the National Diet Library (国立国会図書館) SRU XML metadata provider.
package ndl

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://ndlsearch.ndl.go.jp"

var descriptor = scrape.Descriptor{
	ID:               "ndl",
	Name:             "国立国会図書館 NDL Search",
	Description:      "National Diet Library of Japan SRU dcndl XML bibliographic search (strict 1 req/s)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeDocument},
	Languages:        []string{"ja"},
	DefaultPriority:  220,
	DefaultEnabled:   false,
	DefaultRateLimit: 1,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
	},
	SourceProject: "NDL Search",
	DocsURL:       "https://ndlsearch.ndl.go.jp/help/api/specifications",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "baseUrl",
			Label:        "API Base URL",
			Type:         "string",
			Description:  "NDL Search base URL",
			Secret:       false,
			EnvVar:       "BOOKROOM_NDL_URL",
			DefaultValue: defaultBase,
		},
	},
	SampleQuery: scrape.Query{
		ISBN: "9784048692748",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_NDL_ENABLED", descriptor.DefaultEnabled)
		base := rc.Setting("baseUrl", "BOOKROOM_NDL_URL", defaultBase)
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

// Provider queries the NDL Search SRU endpoint.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs an NDL Search provider (rate-limited to 1 req/s).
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
		return false, "disabled by BOOKROOM_NDL_ENABLED"
	}
	return true, ""
}

type sruResponse struct {
	XMLName xml.Name `xml:"searchRetrieveResponse"`
	Records []struct {
		RecordPacking string     `xml:"recordPacking"`
		RecordData    recordData `xml:"recordData"`
	} `xml:"records>record"`
}

type recordData struct {
	InnerXML []byte `xml:",innerxml"`
	Text     string `xml:",chardata"`
}

type sruError struct {
	XMLName xml.Name `xml:"error"`
	Code    string   `xml:"code"`
	Message string   `xml:"message"`
}

type rdfRoot struct {
	BibResources []bibResource `xml:"BibResource"`
}

type bibResource struct {
	About       string        `xml:"about,attr"`
	Titles      []dcValueNode `xml:"title"`
	Creators    []dcAgentNode `xml:"creator"`
	Publishers  []dcAgentNode `xml:"publisher"`
	Issued      []string      `xml:"issued"`
	Dates       []string      `xml:"date"`
	Identifiers []dcIdentNode `xml:"identifier"`
	Subjects    []dcValueNode `xml:"subject"`
	Languages   []string      `xml:"language"`
}

type dcValueNode struct {
	Value string `xml:"Description>value"`
	Text  string `xml:",chardata"`
}

func (n dcValueNode) val() string {
	if v := strings.TrimSpace(n.Value); v != "" {
		return v
	}
	return strings.TrimSpace(n.Text)
}

type dcAgentNode struct {
	Name string `xml:"Agent>name"`
	Text string `xml:",chardata"`
}

func (n dcAgentNode) val() string {
	if v := strings.TrimSpace(n.Name); v != "" {
		return v
	}
	return strings.TrimSpace(n.Text)
}

type dcIdentNode struct {
	Datatype string `xml:"datatype,attr"`
	Text     string `xml:",chardata"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	cql := buildCQL(q)
	if cql == "" {
		return nil, nil
	}
	return p.querySRU(ctx, cql, 5)
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var cql string
	if isbn, ok := library.NormalizeISBN(id); ok {
		cql = fmt.Sprintf(`isbn="%s"`, isbn)
	} else {
		cql = fmt.Sprintf(`anywhere="%s"`, cleanCQL(id))
	}
	cands, err := p.querySRU(ctx, cql, 1)
	if err != nil {
		return scrape.Candidate{}, err
	}
	if len(cands) == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return cands[0], nil
}

func buildCQL(q scrape.Query) string {
	if isbn, ok := library.NormalizeISBN(q.ISBN); ok {
		return fmt.Sprintf(`isbn="%s"`, isbn)
	}
	title := cleanCQL(q.Title)
	author := cleanCQL(q.Author)
	switch {
	case title != "" && author != "":
		return fmt.Sprintf(`title="%s" AND creator="%s"`, title, author)
	case title != "":
		return fmt.Sprintf(`title="%s"`, title)
	case author != "":
		return fmt.Sprintf(`creator="%s"`, author)
	default:
		return ""
	}
}

func cleanCQL(s string) string {
	s = strings.ReplaceAll(s, `"`, " ")
	return strings.TrimSpace(s)
}

func (p *Provider) querySRU(ctx context.Context, cql string, maxRecords int) ([]scrape.Candidate, error) {
	params := url.Values{
		"operation":      {"searchRetrieve"},
		"version":        {"1.2"},
		"recordSchema":   {"dcndl"},
		"maximumRecords": {fmt.Sprintf("%d", maxRecords)},
		"query":          {cql},
	}
	raw, err := p.c.GetBytes(ctx, p.Base+"/api/sru?"+params.Encode(), nil, "application/xml, text/xml")
	if err != nil {
		return nil, err
	}

	var errDoc sruError
	if xml.Unmarshal(raw, &errDoc) == nil && errDoc.XMLName.Local == "error" {
		if strings.TrimSpace(errDoc.Code) == "429" {
			return nil, &scrape.PauseError{
				Provider:   descriptor.ID,
				RetryAt:    time.Now().Add(time.Minute),
				Reason:     strings.TrimSpace(errDoc.Message),
				StatusCode: http.StatusTooManyRequests,
			}
		}
		return nil, &scrape.UpstreamError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusBadGateway,
			Message:    strings.TrimSpace(errDoc.Message),
		}
	}

	var resp sruResponse
	if err := xml.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("%s: decode xml: %w", descriptor.ID, err)
	}

	out := make([]scrape.Candidate, 0, len(resp.Records))
	for _, rec := range resp.Records {
		rdfBytes := []byte(strings.TrimSpace(rec.RecordData.Text))
		if len(rdfBytes) == 0 || !bytes.Contains(rdfBytes, []byte("<")) {
			rdfBytes = rec.RecordData.InnerXML
		}
		if len(bytes.TrimSpace(rdfBytes)) == 0 {
			continue
		}
		var rdf rdfRoot
		dec := xml.NewDecoder(bytes.NewReader(rdfBytes))
		if err := dec.Decode(&rdf); err != nil && err != io.EOF {
			continue
		}
		for i := range rdf.BibResources {
			if cand := rdf.BibResources[i].candidate(); cand.Title != "" {
				out = append(out, cand)
			}
		}
	}
	return out, nil
}

func (b *bibResource) candidate() scrape.Candidate {
	sourceURL := strings.TrimSuffix(strings.TrimSpace(b.About), "#material")
	c := scrape.Candidate{
		Provider:  descriptor.ID,
		SourceURL: sourceURL,
	}
	c.WorkType = api.WorkTypePublished

	for _, t := range b.Titles {
		if v := t.val(); v != "" {
			c.Title = v
			break
		}
	}

	for _, cr := range b.Creators {
		if v := cleanCreator(cr.val()); v != "" && !slices.Contains(c.Authors, v) {
			c.Authors = append(c.Authors, v)
		}
	}

	for _, pub := range b.Publishers {
		if v := pub.val(); v != "" {
			c.Publisher = v
			break
		}
	}

	for _, d := range b.Issued {
		if v := formatIssued(d); v != "" {
			c.Published = v
			break
		}
	}
	if c.Published == "" {
		for _, d := range b.Dates {
			if v := formatIssued(d); v != "" {
				c.Published = v
				break
			}
		}
	}

	var ndlID string
	for _, id := range b.Identifiers {
		val := strings.TrimSpace(id.Text)
		if val == "" {
			continue
		}
		if strings.HasSuffix(id.Datatype, "/ISBN") {
			if isbn, ok := library.NormalizeISBN(val); ok && c.ISBN == "" {
				c.ISBN = isbn
			}
		} else if strings.HasSuffix(id.Datatype, "/NDLBibID") && ndlID == "" {
			ndlID = val
		}
	}

	switch {
	case ndlID != "":
		c.ProviderID = ndlID
	case c.ISBN != "":
		c.ProviderID = c.ISBN
	default:
		c.ProviderID = sourceURL
	}

	for _, s := range b.Subjects {
		if v := s.val(); v != "" && !slices.Contains(c.Tags, v) {
			c.Tags = append(c.Tags, v)
		}
	}

	for _, lang := range b.Languages {
		if norm := normalizeLang(lang); norm != "" {
			c.Language = norm
			break
		}
	}
	if c.Language == "" {
		c.Language = "ja"
	}

	return c
}

func cleanCreator(s string) string {
	// NDL dc:creator often includes roles or birth/death years like "山田, 玲子" or "支倉凍砂 著".
	s = strings.TrimSpace(s)
	for _, suffix := range []string{" 著", " 編", " 訳", " 画"} {
		s = strings.TrimSuffix(s, suffix)
	}
	return strings.TrimSpace(s)
}

func formatIssued(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// NDL issued can be "2015.1", "2015-01", or "2015-01-15".
	if strings.Contains(s, ".") {
		parts := strings.Split(s, ".")
		if len(parts) == 2 && len(parts[0]) == 4 {
			if len(parts[1]) == 1 {
				return parts[0] + "-0" + parts[1]
			}
			if len(parts[1]) == 2 {
				return parts[0] + "-" + parts[1]
			}
		}
	}
	return s
}

func normalizeLang(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "jpn", "ja":
		return "ja"
	case "eng", "en":
		return "en"
	case "chi", "zho", "zh":
		return "zh"
	default:
		return strings.TrimSpace(s)
	}
}
