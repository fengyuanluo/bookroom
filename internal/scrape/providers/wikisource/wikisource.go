// Package wikisource implements the Wikisource (MediaWiki API) public-domain book metadata provider.
package wikisource

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultUserAgent = "BookRoom/1.0"

var descriptor = scrape.Descriptor{
	ID:               "wikisource",
	Name:             "Wikisource",
	Description:      "Wikisource public-domain and classical text metadata via MediaWiki API",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeDocument},
	Languages:        []string{"zh", "en"},
	DefaultPriority:  320,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskCommunity,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
	},
	SourceProject: "Wikimedia",
	DocsURL:       "https://www.mediawiki.org/wiki/API:Main_page",
	SettingsSchema: []scrape.SettingField{
		{
			Key:          "language",
			Label:        "Wikisource Language",
			Type:         "string",
			Description:  "Wikisource subdomain language code (e.g. zh, en)",
			Secret:       false,
			EnvVar:       "BOOKROOM_WIKISOURCE_LANGUAGE",
			DefaultValue: "zh",
		},
	},
	SampleQuery: scrape.Query{
		Title: "紅樓夢",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_WIKISOURCE_ENABLED", descriptor.DefaultEnabled)
		lang := strings.ToLower(strings.TrimSpace(rc.Setting("language", "BOOKROOM_WIKISOURCE_LANGUAGE", "zh")))
		if lang == "" {
			lang = "zh"
		}
		if !scrape.ValidWikiLanguage(lang) {
			return nil, fmt.Errorf("wikisource: invalid language %q", lang)
		}
		p := New(enabled, lang)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Endpoint = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries a Wikisource MediaWiki API endpoint.
type Provider struct {
	On       bool
	Language string
	Endpoint string
	c        *scrape.HTTPClient
}

// New constructs a Wikisource provider for the given language subdomain (default "zh").
func New(enabled bool, language string) *Provider {
	lang := strings.ToLower(strings.TrimSpace(language))
	if !scrape.ValidWikiLanguage(lang) {
		lang = "zh"
	}
	return &Provider{
		On:       enabled,
		Language: lang,
		Endpoint: fmt.Sprintf("https://%s.wikisource.org/w/api.php", lang),
		c:        scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, defaultUserAgent),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "disabled by BOOKROOM_WIKISOURCE_ENABLED"
	}
	return true, ""
}

type wsSearchResp struct {
	Query struct {
		Search []struct {
			PageID  int64  `json:"pageid"`
			Title   string `json:"title"`
			Snippet string `json:"snippet"`
		} `json:"search"`
	} `json:"query"`
}

type wsPage struct {
	PageID       int64           `json:"pageid"`
	Title        string          `json:"title"`
	Missing      json.RawMessage `json:"missing"`
	Extract      string          `json:"extract"`
	PageLanguage string          `json:"pagelanguage"`
	FullURL      string          `json:"fullurl"`
	CanonicalURL string          `json:"canonicalurl"`
	Categories   []struct {
		Title string `json:"title"`
	} `json:"categories"`
}

func (p wsPage) isMissing() bool {
	raw := bytes.TrimSpace(p.Missing)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		// MediaWiki formatversion=1 represents missing pages as `"missing": ""`.
		return true
	}
	return false
}

// wsPages decodes MediaWiki query.pages from both formatversion=2 (array) and formatversion=1 (object map).
type wsPages map[string]wsPage

func (p *wsPages) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = nil
		return nil
	}
	if trimmed[0] == '[' {
		var list []wsPage
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return err
		}
		m := make(map[string]wsPage, len(list))
		for i, pg := range list {
			key := strconv.Itoa(i)
			if pg.PageID > 0 {
				key = strconv.FormatInt(pg.PageID, 10)
			} else if pg.Title != "" {
				key = pg.Title
			}
			m[key] = pg
		}
		*p = m
		return nil
	}
	var m map[string]wsPage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	*p = m
	return nil
}

type wsPagesResp struct {
	Query struct {
		Pages wsPages `json:"pages"`
	} `json:"query"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := strings.TrimSpace(strings.TrimSpace(q.Title) + " " + strings.TrimSpace(q.Author))
	if term == "" {
		term = strings.TrimSpace(q.ISBN)
	}
	if term == "" {
		return nil, nil
	}
	params := url.Values{
		"action":   {"query"},
		"list":     {"search"},
		"srsearch": {term},
		"srlimit":  {"10"},
		"format":   {"json"},
	}
	var sr wsSearchResp
	if err := p.c.GetJSON(ctx, p.Endpoint+"?"+params.Encode(), nil, &sr); err != nil {
		return nil, err
	}
	if len(sr.Query.Search) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(sr.Query.Search))
	snippets := make(map[int64]string, len(sr.Query.Search))
	for _, item := range sr.Query.Search {
		if item.PageID > 0 {
			ids = append(ids, strconv.FormatInt(item.PageID, 10))
			snippets[item.PageID] = library.StripHTML(item.Snippet)
		}
	}
	pages, err := p.fetchPages(ctx, "pageids", strings.Join(ids, "|"))
	if err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(ids))
	for _, idStr := range ids {
		pg, ok := pages[idStr]
		if !ok || pg.isMissing() {
			continue
		}
		out = append(out, p.pageToCandidate(pg, snippets[pg.PageID]))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	key := "titles"
	if _, err := strconv.ParseInt(id, 10, 64); err == nil {
		key = "pageids"
	}
	pages, err := p.fetchPages(ctx, key, id)
	if err != nil {
		return scrape.Candidate{}, err
	}
	for _, pg := range pages {
		if pg.isMissing() || pg.PageID == 0 {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		snippet := ""
		if strings.TrimSpace(pg.Extract) == "" && pg.Title != "" {
			snippet = p.searchSnippet(ctx, pg.Title, pg.PageID)
		}
		return p.pageToCandidate(pg, snippet), nil
	}
	return scrape.Candidate{}, scrape.ErrNotFound
}

func (p *Provider) searchSnippet(ctx context.Context, title string, pageID int64) string {
	params := url.Values{
		"action":        {"query"},
		"list":          {"search"},
		"srsearch":      {title},
		"srlimit":       {"5"},
		"format":        {"json"},
		"formatversion": {"2"},
	}
	var sr wsSearchResp
	if err := p.c.GetJSON(ctx, p.Endpoint+"?"+params.Encode(), nil, &sr); err != nil {
		return ""
	}
	for _, item := range sr.Query.Search {
		if item.PageID == pageID {
			return library.StripHTML(item.Snippet)
		}
	}
	return ""
}

func (p *Provider) fetchPages(ctx context.Context, key, val string) (map[string]wsPage, error) {
	params := url.Values{
		"action":        {"query"},
		key:             {val},
		"prop":          {"extracts|info|categories"},
		"exchars":       {"600"},
		"explaintext":   {"1"},
		"inprop":        {"url"},
		"cllimit":       {"20"},
		"format":        {"json"},
		"formatversion": {"2"},
	}
	var res wsPagesResp
	if err := p.c.GetJSON(ctx, p.Endpoint+"?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	return res.Query.Pages, nil
}

func (p *Provider) pageToCandidate(pg wsPage, snippet string) scrape.Candidate {
	sourceURL := pg.FullURL
	if sourceURL == "" {
		sourceURL = pg.CanonicalURL
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.FormatInt(pg.PageID, 10),
		SourceURL:  sourceURL,
	}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(pg.Title)
	c.Description = strings.TrimSpace(pg.Extract)
	if c.Description == "" {
		c.Description = snippet
	}
	c.Language = pg.PageLanguage
	if c.Language == "" {
		c.Language = p.Language
	}
	for _, cat := range pg.Categories {
		tag := stripCategoryPrefix(cat.Title)
		if tag == "" || strings.HasSuffix(tag, "%") {
			continue
		}
		if author, ok := extractAuthorFromCategory(tag); ok {
			c.Authors = append(c.Authors, author)
			continue
		}
		c.Tags = append(c.Tags, tag)
		if len(c.Tags) == 10 {
			break
		}
	}
	return c
}

func stripCategoryPrefix(title string) string {
	for _, prefix := range []string{"Category:", "分类:", "分類:"} {
		if after, ok := strings.CutPrefix(title, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	return strings.TrimSpace(title)
}

func extractAuthorFromCategory(tag string) (string, bool) {
	for _, prefix := range []string{"Author:", "作者:", "作者："} {
		if after, ok := strings.CutPrefix(tag, prefix); ok {
			if a := strings.TrimSpace(after); a != "" {
				return a, true
			}
		}
	}
	return "", false
}
