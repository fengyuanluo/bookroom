// Package bangumi implements the Bangumi (番组计划) metadata provider for books, light novels, and comics.
package bangumi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase = "https://api.bgm.tv"
	userAgent   = "BookRoom/1.0 (https://github.com/fengyuanluo/bookroom)"
)

var digitsRe = regexp.MustCompile(`\d+`)

var descriptor = scrape.Descriptor{
	ID:               "bangumi",
	Name:             "番组计划 Bangumi",
	Description:      "Bangumi v0 API for Chinese & Japanese light novels, books, and comics",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeComic},
	Languages:        []string{"zh", "ja"},
	DefaultPriority:  120,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	AuthEnvVars:      []string{"BOOKROOM_BANGUMI_TOKEN"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Komf",
	DocsURL:       "https://bangumi.github.io/api/",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "baseUrl",
			Label:        "API Base URL",
			Type:         "string",
			Description:  "Bangumi API base URL",
			Secret:       false,
			EnvVar:       "BOOKROOM_BANGUMI_URL",
			DefaultValue: defaultBase,
		},
		{
			Key:         "token",
			Label:       "Bangumi Access Token",
			Type:        "string",
			Description: "Optional Bearer token to raise rate limits",
			Secret:      true,
			EnvVar:      "BOOKROOM_BANGUMI_TOKEN",
		},
	},
	SampleQuery: scrape.Query{
		Title: "狼与香辛料",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_BANGUMI_ENABLED", descriptor.DefaultEnabled)
		base := rc.Setting("baseUrl", "BOOKROOM_BANGUMI_URL", defaultBase)
		if rc.BaseURL != "" {
			base = rc.BaseURL
		}
		token := rc.GetEnv("BOOKROOM_BANGUMI_TOKEN")
		p := New(enabled, base, token)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		return p, nil
	})
}

// Provider queries the Bangumi v0 REST API.
type Provider struct {
	On    bool
	Base  string
	Token string
	c     *scrape.HTTPClient
}

// New constructs a Bangumi provider.
func New(enabled bool, base, token string) *Provider {
	if base == "" {
		base = defaultBase
	}
	c := scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, userAgent, token)
	return &Provider{
		On:    enabled,
		Base:  strings.TrimRight(base, "/"),
		Token: strings.TrimSpace(token),
		c:     c,
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_BANGUMI_ENABLED"
	}
	return true, ""
}

func (p *Provider) headers() http.Header {
	h := http.Header{}
	h.Set("User-Agent", userAgent)
	if p.Token != "" {
		h.Set("Authorization", "Bearer "+p.Token)
	}
	return h
}

type searchReq struct {
	Keyword string       `json:"keyword"`
	Filter  searchFilter `json:"filter"`
}

type searchFilter struct {
	Type []int `json:"type"`
}

type infoboxItem struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type infoboxKV struct {
	K string `json:"k"`
	V string `json:"v"`
}

type subject struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	NameCN   string `json:"name_cn"`
	Platform string `json:"platform"`
	Date     string `json:"date"`
	Summary  string `json:"summary"`
	Image    string `json:"image"`
	Images   struct {
		Large  string `json:"large"`
		Common string `json:"common"`
		Medium string `json:"medium"`
	} `json:"images"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Infobox []infoboxItem `json:"infobox"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	kw := strings.TrimSpace(q.ISBN)
	if kw == "" {
		kw = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if kw == "" {
		return nil, nil
	}

	reqBody := searchReq{
		Keyword: kw,
		Filter:  searchFilter{Type: []int{1}},
	}
	var res struct {
		Data []subject `json:"data"`
	}
	if err := p.c.PostJSON(ctx, p.Base+"/v0/search/subjects", p.headers(), reqBody, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Data))
	for i := range res.Data {
		out = append(out, res.Data[i].candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var s subject
	if err := p.c.GetJSON(ctx, p.Base+"/v0/subjects/"+id, p.headers(), &s); err != nil {
		return scrape.Candidate{}, err
	}
	if s.ID == 0 && s.Name == "" && s.NameCN == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return s.candidate(), nil
}

func (s *subject) candidate() scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.FormatInt(s.ID, 10),
		SourceURL:  fmt.Sprintf("https://bgm.tv/subject/%d", s.ID),
	}
	c.Title = strings.TrimSpace(s.NameCN)
	if c.Title == "" {
		c.Title = strings.TrimSpace(s.Name)
	}
	c.Description = strings.TrimSpace(s.Summary)
	c.Published = strings.TrimSpace(s.Date)

	cover := strings.TrimSpace(s.Images.Large)
	if cover == "" {
		cover = strings.TrimSpace(s.Images.Common)
	}
	if cover == "" {
		cover = strings.TrimSpace(s.Images.Medium)
	}
	if cover == "" {
		cover = strings.TrimSpace(s.Image)
	}
	c.CoverURL = cover

	if strings.Contains(s.Platform, "漫画") || strings.EqualFold(s.Platform, "Comic") {
		c.WorkType = api.WorkTypeComic
	} else {
		c.WorkType = api.WorkTypePublished
	}
	if strings.TrimSpace(s.NameCN) != "" {
		c.Language = "zh"
	} else {
		c.Language = "ja"
	}

	seenTags := map[string]bool{}
	for _, t := range s.Tags {
		name := strings.TrimSpace(t.Name)
		if name == "" || seenTags[name] {
			continue
		}
		seenTags[name] = true
		c.Tags = append(c.Tags, name)
		if len(c.Tags) >= 15 {
			break
		}
	}

	parseInfobox(&c, s.Infobox)
	return c
}

func parseInfobox(c *scrape.Candidate, items []infoboxItem) {
	for _, item := range items {
		key := strings.TrimSpace(item.Key)
		vals := decodeInfoboxValues(item.Value)
		if len(vals) == 0 {
			continue
		}
		first := vals[0]
		switch key {
		case "作者", "原作":
			for _, v := range vals {
				for _, author := range splitAuthors(v) {
					if !slices.Contains(c.Authors, author) {
						c.Authors = append(c.Authors, author)
					}
				}
			}
		case "出版社":
			if c.Publisher == "" {
				c.Publisher = first
			}
		case "ISBN":
			if c.ISBN == "" {
				if isbn, ok := library.NormalizeISBN(first); ok {
					c.ISBN = isbn
				}
			}
		case "页数":
			if c.PageCount == nil {
				if m := digitsRe.FindString(first); m != "" {
					if n, err := strconv.Atoi(m); err == nil && n > 0 {
						c.PageCount = new(n)
					}
				}
			}
		case "发售日":
			if c.Published == "" {
				c.Published = first
			}
		}
	}
}

func decodeInfoboxValues(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s = strings.TrimSpace(s); s != "" {
			return []string{s}
		}
		return nil
	}
	var list []infoboxKV
	if json.Unmarshal(raw, &list) == nil {
		var out []string
		for _, kv := range list {
			if v := strings.TrimSpace(kv.V); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	return nil
}

func splitAuthors(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '、' || r == ',' || r == '，' || r == '/'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
