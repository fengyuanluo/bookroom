// Package fantlab implements the FantLab.ru metadata provider.
package fantlab

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase    = "https://api.fantlab.ru"
	defaultWebBase = "https://fantlab.ru"
)

var bbTagRe = regexp.MustCompile(`\[/?[a-zA-Z]+(?:=[^\]]+)?\]`)

var descriptor = scrape.Descriptor{
	ID:               "fantlab",
	Name:             "FantLab (Лаборатория Фантастики)",
	Description:      "Russian speculative fiction and fantasy bibliographic database (api.fantlab.ru)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"ru"},
	DefaultPriority:  330,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskCommunity,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        false,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookOrbit",
	DocsURL:       "https://api.fantlab.ru/",
	SampleQuery: scrape.Query{
		Title:  "Солярис",
		Author: "Станислав Лем",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_FANTLAB_ENABLED", descriptor.DefaultEnabled)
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

// Provider queries api.fantlab.ru.
type Provider struct {
	On      bool
	Base    string
	WebBase string
	c       *scrape.HTTPClient
}

// New constructs a FantLab provider.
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
		return false, "disabled by BOOKROOM_FANTLAB_ENABLED"
	}
	return true, ""
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := strings.TrimSpace(q.Title + " " + q.Author)
	if term == "" {
		term = q.ISBN
	}
	if term == "" {
		return nil, nil
	}
	params := url.Values{
		"q":    {term},
		"page": {"1"},
	}
	var res struct {
		Matches []struct {
			WorkID           int    `json:"work_id"`
			RusName          string `json:"rusname"`
			Name             string `json:"name"`
			AllAutorRusName  string `json:"all_autor_rusname"`
			AllAutorName     string `json:"all_autor_name"`
			Year             int    `json:"year"`
			Keywords         string `json:"keywords"`
			PicEditionID     int    `json:"pic_edition_id"`
			PicEditionIDAuto int    `json:"pic_edition_id_auto"`
		} `json:"matches"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/search-works?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Matches))
	for _, m := range res.Matches {
		if m.WorkID <= 0 {
			continue
		}
		title := strings.TrimSpace(m.RusName)
		if title == "" {
			title = strings.TrimSpace(m.Name)
		}
		if title == "" {
			continue
		}
		pid := strconv.Itoa(m.WorkID)
		c := scrape.Candidate{
			Provider:   descriptor.ID,
			ProviderID: pid,
			SourceURL:  fmt.Sprintf("%s/work%s", p.WebBase, pid),
		}
		c.Title = title
		c.WorkType = api.WorkTypePublished
		c.Authors = splitCSV(firstNonEmpty(m.AllAutorRusName, m.AllAutorName), ",")
		if m.Year > 0 {
			c.Published = strconv.Itoa(m.Year)
		}
		c.Tags = splitCSV(m.Keywords, ";")
		edID := m.PicEditionID
		if edID <= 0 {
			edID = m.PicEditionIDAuto
		}
		if edID > 0 {
			c.CoverURL = fmt.Sprintf("%s/images/editions/big/%d", p.WebBase, edID)
		}
		out = append(out, c)
	}
	return out, nil
}

type flGenre struct {
	Label string    `json:"label"`
	Genre []flGenre `json:"genre"`
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "work")
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	n, err := strconv.Atoi(id)
	if err != nil || n <= 0 || id != strconv.Itoa(n) {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		WorkID          int    `json:"work_id"`
		WorkName        string `json:"work_name"`
		WorkNameOrig    string `json:"work_name_orig"`
		WorkYear        int    `json:"work_year"`
		WorkDescription string `json:"work_description"`
		LangCode        string `json:"lang_code"`
		Image           string `json:"image"`
		Authors         []struct {
			Name string `json:"name"`
			Role string `json:"role"`
		} `json:"authors"`
		Classificatory struct {
			GenreGroup []struct {
				Genre []flGenre `json:"genre"`
			} `json:"genre_group"`
		} `json:"classificatory"`
		EditionsBlocks map[string]struct {
			List []struct {
				ISBN      string `json:"isbn"`
				Publisher string `json:"publisher"`
				Series    string `json:"series"`
				Pages     int    `json:"pages"`
			} `json:"list"`
		} `json:"editions_blocks"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/work/"+safeID+"/extended", nil, &res); err != nil {
		return scrape.Candidate{}, err
	}
	title := strings.TrimSpace(res.WorkName)
	if title == "" {
		title = strings.TrimSpace(res.WorkNameOrig)
	}
	if title == "" && res.WorkID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: id,
		SourceURL:  p.WebBase + "/work" + id,
		CoverURL:   p.resolveURL(res.Image),
	}
	c.Title = title
	c.WorkType = api.WorkTypePublished
	c.Language = strings.TrimSpace(res.LangCode)
	c.Description = cleanBBCode(res.WorkDescription)
	if res.WorkYear > 0 {
		c.Published = strconv.Itoa(res.WorkYear)
	}
	for _, a := range res.Authors {
		if name := strings.TrimSpace(a.Name); name != "" {
			c.Authors = append(c.Authors, name)
		}
	}
	tagSeen := map[string]struct{}{}
	for _, gg := range res.Classificatory.GenreGroup {
		collectGenres(gg.Genre, &c.Tags, tagSeen)
	}
	for _, blk := range res.EditionsBlocks {
		for _, ed := range blk.List {
			if c.Publisher == "" {
				c.Publisher = cleanBBCode(ed.Publisher)
			}
			if c.Series == "" {
				c.Series = cleanBBCode(ed.Series)
			}
			if c.PageCount == nil && ed.Pages > 0 {
				pages := ed.Pages
				c.PageCount = &pages
			}
			if c.ISBN == "" && ed.ISBN != "" {
				for _, part := range strings.Split(ed.ISBN, ",") {
					if n, ok := library.NormalizeISBN(part); ok {
						c.ISBN = n
						break
					}
				}
			}
		}
	}
	return c, nil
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

func collectGenres(genres []flGenre, dst *[]string, seen map[string]struct{}) {
	for _, g := range genres {
		if label := strings.TrimSpace(g.Label); label != "" {
			if _, ok := seen[label]; !ok {
				seen[label] = struct{}{}
				*dst = append(*dst, label)
			}
		}
		if len(g.Genre) > 0 {
			collectGenres(g.Genre, dst, seen)
		}
	}
}

func cleanBBCode(s string) string {
	if s == "" {
		return ""
	}
	return strings.TrimSpace(bbTagRe.ReplaceAllString(s, ""))
}

func splitCSV(s, sep string) []string {
	var out []string
	for _, part := range strings.Split(s, sep) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
