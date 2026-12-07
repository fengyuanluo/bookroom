// Package weread implements the WeRead (微信读书) official Agent API metadata provider.
package weread

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase  = "https://i.weread.qq.com"
	skillVersion = "1.0.6"
	scopePublish = 10
	scopeWeb     = 16
)

var descriptor = scrape.Descriptor{
	ID:               "weread",
	Name:             "微信读书 WeRead",
	Description:      "WeRead official Agent API for Chinese published books and web novels (requires personal wrk- token)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeWebnovel},
	Languages:        []string{"zh"},
	DefaultPriority:  110,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_WEREAD_TOKEN"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Webnovel:    true,
	},
	SourceProject: "Tencent/WeChatReading",
	DocsURL:       "https://weread.qq.com",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "baseUrl",
			Label:        "API Base URL",
			Type:         "string",
			Description:  "WeRead Agent gateway base URL",
			Secret:       false,
			EnvVar:       "BOOKROOM_WEREAD_URL",
			DefaultValue: defaultBase,
		},
		{
			Key:         "token",
			Label:       "WeRead Agent Token",
			Type:        "string",
			Description: "Personal wrk- Bearer token",
			Secret:      true,
			EnvVar:      "BOOKROOM_WEREAD_TOKEN",
		},
	},
	SampleQuery: scrape.Query{
		Title:  "三体",
		Author: "刘慈欣",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_WEREAD_ENABLED", descriptor.DefaultEnabled)
		base := rc.Setting("baseUrl", "BOOKROOM_WEREAD_URL", defaultBase)
		if rc.BaseURL != "" {
			base = rc.BaseURL
		}
		token := rc.GetEnv("BOOKROOM_WEREAD_TOKEN")
		p := New(enabled, base, token)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		return p, nil
	})
}

// Provider queries the WeRead official Agent gateway.
type Provider struct {
	On    bool
	Base  string
	Token string
	c     *scrape.HTTPClient
}

// New constructs a WeRead provider.
func New(enabled bool, base, token string) *Provider {
	if base == "" {
		base = defaultBase
	}
	c := scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, "", token)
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
		return false, "disabled by BOOKROOM_WEREAD_ENABLED"
	}
	if p.Token == "" {
		return false, "set BOOKROOM_WEREAD_TOKEN"
	}
	return true, ""
}

func (p *Provider) headers() http.Header {
	h := http.Header{}
	if p.Token != "" {
		h.Set("Authorization", "Bearer "+p.Token)
	}
	return h
}

type gatewaySearchReq struct {
	APIName      string `json:"api_name"`
	Keyword      string `json:"keyword"`
	Scope        int    `json:"scope"`
	Context      string `json:"context"`
	SkillVersion string `json:"skill_version"`
}

type gatewayDetailReq struct {
	APIName      string `json:"api_name"`
	BookID       string `json:"bookId"`
	Context      string `json:"context"`
	SkillVersion string `json:"skill_version"`
}

type wrBook struct {
	BookID      string   `json:"bookId"`
	Title       string   `json:"title"`
	Author      string   `json:"author"`
	Authors     []string `json:"authors"`
	ISBN        string   `json:"isbn"`
	Publisher   string   `json:"publisher"`
	PublishTime string   `json:"publishTime"`
	PublishDate string   `json:"publishDate"`
	Intro       string   `json:"intro"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Categories  []string `json:"categories"`
	TotalWords  int64    `json:"totalWords"`
	WordCount   int64    `json:"wordCount"`
	Cover       string   `json:"cover"`
	FinishState int      `json:"finishState"`
}

type wrSearchResp struct {
	ErrCode int      `json:"errCode"`
	ErrMsg  string   `json:"errMsg"`
	Books   []wrBook `json:"books"`
	Results []wrBook `json:"results"`
	Items   []wrBook `json:"items"`
	Data    struct {
		Books   []wrBook `json:"books"`
		Results []wrBook `json:"results"`
		Items   []wrBook `json:"items"`
	} `json:"data"`
}

func (r *wrSearchResp) allBooks() []wrBook {
	for _, list := range [][]wrBook{r.Books, r.Results, r.Items, r.Data.Books, r.Data.Results, r.Data.Items} {
		if len(list) > 0 {
			return list
		}
	}
	return nil
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if p.Token == "" {
		return nil, &scrape.AuthError{Provider: descriptor.ID, StatusCode: http.StatusUnauthorized, Message: "missing token"}
	}
	kw := strings.TrimSpace(q.ISBN)
	if kw == "" {
		kw = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if kw == "" {
		return nil, nil
	}

	books, err := p.searchScope(ctx, kw, scopePublish)
	if err != nil {
		return nil, err
	}
	scope := scopePublish
	if len(books) == 0 && q.ISBN == "" {
		books, err = p.searchScope(ctx, kw, scopeWeb)
		if err != nil {
			return nil, err
		}
		scope = scopeWeb
	}

	out := make([]scrape.Candidate, 0, len(books))
	for i := range books {
		out = append(out, books[i].candidate(scope))
	}
	return out, nil
}

func (p *Provider) searchScope(ctx context.Context, kw string, scope int) ([]wrBook, error) {
	reqBody := gatewaySearchReq{
		APIName:      "/store/search",
		Keyword:      kw,
		Scope:        scope,
		Context:      "bookroom metadata search",
		SkillVersion: skillVersion,
	}
	var resp wrSearchResp
	if err := p.c.PostJSON(ctx, p.Base+"/api/agent/gateway", p.headers(), reqBody, &resp); err != nil {
		return nil, err
	}
	if resp.ErrCode != 0 {
		return nil, &scrape.UpstreamError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusBadGateway,
			Message:    fmt.Sprintf("weread errCode %d: %s", resp.ErrCode, scrape.RedactString(resp.ErrMsg, p.Token)),
		}
	}
	return resp.allBooks(), nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	if p.Token == "" {
		return scrape.Candidate{}, &scrape.AuthError{Provider: descriptor.ID, StatusCode: http.StatusUnauthorized, Message: "missing token"}
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	reqBody := gatewayDetailReq{
		APIName:      "/book/info",
		BookID:       id,
		Context:      "bookroom metadata detail",
		SkillVersion: skillVersion,
	}
	var raw map[string]json.RawMessage
	if err := p.c.PostJSON(ctx, p.Base+"/api/agent/gateway", p.headers(), reqBody, &raw); err != nil {
		return scrape.Candidate{}, err
	}
	if codeRaw, ok := raw["errCode"]; ok {
		var code int
		if json.Unmarshal(codeRaw, &code) == nil && code != 0 {
			var msg string
			if msgRaw, ok := raw["errMsg"]; ok {
				_ = json.Unmarshal(msgRaw, &msg)
			}
			return scrape.Candidate{}, &scrape.UpstreamError{
				Provider:   descriptor.ID,
				StatusCode: http.StatusBadGateway,
				Message:    fmt.Sprintf("weread errCode %d: %s", code, scrape.RedactString(msg, p.Token)),
			}
		}
	}

	payload := raw
	if dataRaw, ok := raw["data"]; ok && len(dataRaw) > 2 && dataRaw[0] == '{' {
		var nested map[string]json.RawMessage
		if json.Unmarshal(dataRaw, &nested) == nil && len(nested) > 0 {
			payload = nested
		}
	}
	reencoded, err := json.Marshal(payload)
	if err != nil {
		return scrape.Candidate{}, err
	}
	var b wrBook
	if err := json.Unmarshal(reencoded, &b); err != nil {
		return scrape.Candidate{}, err
	}
	if b.BookID == "" {
		b.BookID = id
	}
	if b.Title == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return b.candidate(scopePublish), nil
}

func (b *wrBook) candidate(scope int) scrape.Candidate {
	var sourceURL string
	if b.BookID != "" {
		sourceURL = "https://weread.qq.com/web/bookDetail/" + b.BookID
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: b.BookID,
		CoverURL:   strings.TrimSpace(b.Cover),
		SourceURL:  sourceURL,
	}
	c.Title = strings.TrimSpace(b.Title)

	if len(b.Authors) > 0 {
		for _, a := range b.Authors {
			if a = strings.TrimSpace(a); a != "" {
				c.Authors = append(c.Authors, a)
			}
		}
	} else if a := strings.TrimSpace(b.Author); a != "" {
		c.Authors = []string{a}
	}

	if isbn, ok := library.NormalizeISBN(b.ISBN); ok {
		c.ISBN = isbn
	}
	c.Publisher = strings.TrimSpace(b.Publisher)

	pub := strings.TrimSpace(b.PublishTime)
	if pub == "" {
		pub = strings.TrimSpace(b.PublishDate)
	}
	if len(pub) >= 10 {
		pub = pub[:10]
	}
	c.Published = pub

	desc := b.Intro
	if desc == "" {
		desc = b.Description
	}
	c.Description = strings.TrimSpace(library.StripHTML(desc))

	if b.Category != "" {
		c.Tags = append(c.Tags, strings.TrimSpace(b.Category))
	}
	for _, cat := range b.Categories {
		if cat = strings.TrimSpace(cat); cat != "" {
			c.Tags = append(c.Tags, cat)
		}
	}

	words := b.TotalWords
	if words <= 0 {
		words = b.WordCount
	}
	if c.ISBN == "" && scope == scopeWeb {
		c.WorkType = api.WorkTypeWebnovel
		info := &api.WebnovelInfo{}
		if sourceURL != "" {
			info.SourceUrl = new(sourceURL)
		}
		if words > 0 {
			info.WordCount = new(words)
		}
		c.Webnovel = info
	} else {
		c.WorkType = api.WorkTypePublished
	}
	c.Language = "zh"
	return c
}
