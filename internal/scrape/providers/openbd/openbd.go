// Package openbd implements the openBD Japanese bibliographic ONIX JSON metadata provider.
package openbd

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

const defaultBase = "https://api.openbd.jp"

var descriptor = scrape.Descriptor{
	ID:               "openbd",
	Name:             "openBD",
	Description:      "Japanese open bibliographic database (ONIX JSON, fast ISBN-only lookup)",
	WorkType:         model.WorkTypePublished,
	WorkTypes:        []model.WorkType{model.WorkTypePublished},
	Languages:        []string{"ja"},
	DefaultPriority:  210,
	DefaultEnabled:   true,
	DefaultRateLimit: 5,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: false,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "openBD",
	DocsURL:       "https://openbd.jp/",
	SampleQuery: scrape.Query{
		ISBN: "9784780802047",
	},
}

func init() {
	scrape.RegisterConfigured(descriptor, func(rc scrape.RuntimeConfig) (*Provider, error) {
		return New(
			rc.ResolveEnabled(scrape.EnabledEnvVar(descriptor.ID), descriptor.DefaultEnabled),
			rc.ResolveBase("BOOKROOM_OPENBD_URL", defaultBase),
		), nil
	})
}

// Provider queries the openBD v1 JSON API by ISBN.
type Provider struct {
	scrape.BaseProvider
	c *scrape.HTTPClient
}

// New constructs an openBD provider.
func New(enabled bool, base string) *Provider {
	if base == "" {
		base = defaultBase
	}
	p := &Provider{}
	p.BaseProvider, p.c = scrape.NewBase(descriptor, enabled, base, "")
	return p
}

type openbdRecord struct {
	Summary struct {
		ISBN      string `json:"isbn"`
		Title     string `json:"title"`
		Volume    string `json:"volume"`
		Series    string `json:"series"`
		Publisher string `json:"publisher"`
		Pubdate   string `json:"pubdate"`
		Cover     string `json:"cover"`
		Author    string `json:"author"`
	} `json:"summary"`
	Onix struct {
		DescriptiveDetail struct {
			TitleDetail struct {
				TitleElement struct {
					TitleText struct {
						Content string `json:"content"`
					} `json:"TitleText"`
				} `json:"TitleElement"`
			} `json:"TitleDetail"`
			Contributor []struct {
				PersonName struct {
					Content string `json:"content"`
				} `json:"PersonName"`
			} `json:"Contributor"`
			Extent []struct {
				ExtentType  string `json:"ExtentType"`
				ExtentValue string `json:"ExtentValue"`
			} `json:"Extent"`
		} `json:"DescriptiveDetail"`
		CollateralDetail struct {
			TextContent []struct {
				TextType string `json:"TextType"`
				Text     string `json:"Text"`
			} `json:"TextContent"`
		} `json:"CollateralDetail"`
		PublishingDetail struct {
			Imprint struct {
				ImprintName string `json:"ImprintName"`
			} `json:"Imprint"`
		} `json:"PublishingDetail"`
	} `json:"onix"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	// openBD only supports ISBN lookup; return empty immediately for title-only queries.
	if strings.TrimSpace(q.ISBN) == "" {
		return nil, nil
	}
	cand, err := p.Get(ctx, q.ISBN)
	if err != nil {
		if err == scrape.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return []scrape.Candidate{cand}, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	isbn, ok := model.NormalizeISBN(id)
	if !ok {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var records []*openbdRecord
	u := p.Base + "/v1/get?isbn=" + url.QueryEscape(isbn)
	if err := p.c.GetJSON(ctx, u, nil, &records); err != nil {
		return scrape.Candidate{}, err
	}
	for _, rec := range records {
		if rec != nil && (rec.Summary.Title != "" || rec.Onix.DescriptiveDetail.TitleDetail.TitleElement.TitleText.Content != "") {
			return rec.candidate(isbn), nil
		}
	}
	return scrape.Candidate{}, scrape.ErrNotFound
}

func (r *openbdRecord) candidate(fallbackISBN string) scrape.Candidate {
	isbn := fallbackISBN
	if norm, ok := model.NormalizeISBN(r.Summary.ISBN); ok {
		isbn = norm
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: isbn,
		CoverURL:   strings.TrimSpace(r.Summary.Cover),
		SourceURL:  fmt.Sprintf("https://openbd.jp/?isbn=%s", isbn),
	}
	c.ISBN = isbn
	c.WorkType = model.WorkTypePublished
	c.Language = "ja"

	c.Title = strings.TrimSpace(r.Summary.Title)
	if c.Title == "" {
		c.Title = strings.TrimSpace(r.Onix.DescriptiveDetail.TitleDetail.TitleElement.TitleText.Content)
	}
	c.Series = strings.TrimSpace(r.Summary.Series)
	if vol := strings.TrimSpace(r.Summary.Volume); vol != "" {
		if idx, err := strconv.ParseFloat(vol, 64); err == nil && idx > 0 {
			c.SeriesIndex = new(idx)
		}
	}

	c.Publisher = strings.TrimSpace(r.Summary.Publisher)
	if c.Publisher == "" {
		c.Publisher = strings.TrimSpace(r.Onix.PublishingDetail.Imprint.ImprintName)
	}
	c.Published = formatPubdate(r.Summary.Pubdate)

	for _, contrib := range r.Onix.DescriptiveDetail.Contributor {
		name := cleanPersonName(contrib.PersonName.Content)
		if name != "" && !slices.Contains(c.Authors, name) {
			c.Authors = append(c.Authors, name)
		}
	}
	if len(c.Authors) == 0 && strings.TrimSpace(r.Summary.Author) != "" {
		for _, part := range strings.Fields(r.Summary.Author) {
			name, _, _ := strings.Cut(part, "／")
			name = strings.TrimSpace(name)
			if name != "" && !slices.Contains(c.Authors, name) {
				c.Authors = append(c.Authors, name)
			}
		}
	}

	var shortDesc string
	for _, tc := range r.Onix.CollateralDetail.TextContent {
		txt := strings.TrimSpace(model.StripHTML(tc.Text))
		if txt == "" {
			continue
		}
		if tc.TextType == "03" {
			c.Description = txt
			break
		}
		if tc.TextType == "02" && shortDesc == "" {
			shortDesc = txt
		} else if shortDesc == "" {
			shortDesc = txt
		}
	}
	if c.Description == "" {
		c.Description = shortDesc
	}

	for _, ext := range r.Onix.DescriptiveDetail.Extent {
		if ext.ExtentType == "11" {
			if n, err := strconv.Atoi(strings.TrimSpace(ext.ExtentValue)); err == nil && n > 0 {
				c.PageCount = new(n)
				break
			}
		}
	}

	return c
}

func cleanPersonName(s string) string {
	s = strings.ReplaceAll(s, "\u3000", " ")
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

func formatPubdate(s string) string {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 8:
		return s[:4] + "-" + s[4:6] + "-" + s[6:8]
	case 6:
		return s[:4] + "-" + s[4:6]
	default:
		return s
	}
}
