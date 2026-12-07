// Package wikidata implements the Wikidata (MediaWiki Wikibase API) metadata provider.
package wikidata

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultEndpoint  = "https://www.wikidata.org/w/api.php"
	defaultUserAgent = "BookRoom/1.0"
)

var descriptor = scrape.Descriptor{
	ID:               "wikidata",
	Name:             "Wikidata",
	Description:      "Wikidata structured bibliographic entity metadata (ISBN, author, publisher, Wikimedia Commons covers)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished, api.WorkTypeDocument},
	Languages:        []string{"global", "zh", "en"},
	DefaultPriority:  310,
	DefaultEnabled:   false,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskCommunity,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Wikimedia",
	DocsURL:       "https://www.wikidata.org/w/api.php",
	SampleQuery: scrape.Query{
		Title:  "The Three-Body Problem",
		Author: "Liu Cixin",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_WIKIDATA_ENABLED", descriptor.DefaultEnabled)
		p := New(enabled)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Endpoint = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the Wikidata Action API.
type Provider struct {
	On       bool
	Endpoint string
	c        *scrape.HTTPClient
}

// New constructs a Wikidata provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:       enabled,
		Endpoint: defaultEndpoint,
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
		return false, "disabled by BOOKROOM_WIKIDATA_ENABLED"
	}
	return true, ""
}

type wbSearchResult struct {
	Search []struct {
		ID          string `json:"id"`
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"search"`
}

type wbLangValue struct {
	Language string `json:"language"`
	Value    string `json:"value"`
}

type wbDataValue struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type wbSnak struct {
	SnakType  string       `json:"snaktype"`
	DataValue *wbDataValue `json:"datavalue"`
}

type wbClaim struct {
	MainSnak   wbSnak              `json:"mainsnak"`
	Qualifiers map[string][]wbSnak `json:"qualifiers"`
}

type wbEntity struct {
	ID           string                 `json:"id"`
	Missing      *string                `json:"missing"`
	Labels       map[string]wbLangValue `json:"labels"`
	Descriptions map[string]wbLangValue `json:"descriptions"`
	Claims       map[string][]wbClaim   `json:"claims"`
}

type wbEntitiesResp struct {
	Entities map[string]wbEntity `json:"entities"`
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := strings.TrimSpace(q.ISBN)
	if term == "" {
		term = strings.TrimSpace(strings.TrimSpace(q.Title) + " " + strings.TrimSpace(q.Author))
	}
	if term == "" {
		return nil, nil
	}
	params := url.Values{
		"action":   {"wbsearchentities"},
		"search":   {term},
		"language": {"en"},
		"format":   {"json"},
		"limit":    {"5"},
	}
	var sr wbSearchResult
	if err := p.c.GetJSON(ctx, p.Endpoint+"?"+params.Encode(), nil, &sr); err != nil {
		return nil, err
	}
	if len(sr.Search) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(sr.Search))
	for _, item := range sr.Search {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	entities, err := p.fetchEntities(ctx, ids, "labels|descriptions|claims")
	if err != nil {
		return nil, err
	}
	labelMap := p.resolveRelatedLabels(ctx, entities, ids)
	out := make([]scrape.Candidate, 0, len(ids))
	for _, id := range ids {
		ent, ok := entities[id]
		if !ok || ent.Missing != nil {
			continue
		}
		out = append(out, entityToCandidate(ent, labelMap))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	entities, err := p.fetchEntities(ctx, []string{id}, "labels|descriptions|claims")
	if err != nil {
		return scrape.Candidate{}, err
	}
	ent, ok := entities[id]
	if !ok || ent.Missing != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	labelMap := p.resolveRelatedLabels(ctx, entities, []string{id})
	return entityToCandidate(ent, labelMap), nil
}

func (p *Provider) fetchEntities(ctx context.Context, ids []string, props string) (map[string]wbEntity, error) {
	params := url.Values{
		"action":    {"wbgetentities"},
		"ids":       {strings.Join(ids, "|")},
		"props":     {props},
		"languages": {"en|zh"},
		"format":    {"json"},
	}
	var res wbEntitiesResp
	if err := p.c.GetJSON(ctx, p.Endpoint+"?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	return res.Entities, nil
}

func (p *Provider) resolveRelatedLabels(ctx context.Context, entities map[string]wbEntity, ids []string) map[string]string {
	seen := map[string]bool{}
	var refIDs []string
	for _, id := range ids {
		ent, ok := entities[id]
		if !ok {
			continue
		}
		for _, prop := range []string{"P50", "P123"} {
			for _, cl := range ent.Claims[prop] {
				if stated := qualifierString(cl, "P1932"); stated != "" {
					continue
				}
				if refID := snakEntityID(cl.MainSnak); refID != "" && !seen[refID] {
					seen[refID] = true
					refIDs = append(refIDs, refID)
				}
			}
		}
	}
	labels := map[string]string{}
	if len(refIDs) == 0 {
		return labels
	}
	if len(refIDs) > 20 {
		refIDs = refIDs[:20]
	}
	refEnts, err := p.fetchEntities(ctx, refIDs, "labels")
	if err != nil {
		return labels
	}
	for id, ent := range refEnts {
		if l := pickLang(ent.Labels, "en", "zh"); l != "" {
			labels[id] = l
		}
	}
	return labels
}

func entityToCandidate(ent wbEntity, labels map[string]string) scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: ent.ID,
		SourceURL:  "https://www.wikidata.org/wiki/" + ent.ID,
	}
	c.WorkType = api.WorkTypePublished
	c.Title = firstMonolingualText(ent.Claims["P1476"])
	if c.Title == "" {
		c.Title = pickLang(ent.Labels, "en", "zh")
	}
	c.Description = pickLang(ent.Descriptions, "en", "zh")

	for _, cl := range ent.Claims["P50"] {
		if stated := qualifierString(cl, "P1932"); stated != "" {
			c.Authors = append(c.Authors, stated)
			continue
		}
		if refID := snakEntityID(cl.MainSnak); refID != "" {
			if name := labels[refID]; name != "" {
				c.Authors = append(c.Authors, name)
			}
		}
	}
	for _, cl := range ent.Claims["P123"] {
		if stated := qualifierString(cl, "P1932"); stated != "" {
			c.Publisher = stated
			break
		}
		if refID := snakEntityID(cl.MainSnak); refID != "" {
			if name := labels[refID]; name != "" {
				c.Publisher = name
				break
			}
		}
	}
	for _, prop := range []string{"P212", "P957"} {
		if raw := firstStringClaim(ent.Claims[prop]); raw != "" {
			if n, ok := library.NormalizeISBN(raw); ok {
				c.ISBN = n
				break
			}
		}
	}
	if pub := firstTimeClaim(ent.Claims["P577"]); pub != "" {
		c.Published = pub
	}
	if img := firstStringClaim(ent.Claims["P18"]); img != "" {
		c.CoverURL = "https://commons.wikimedia.org/wiki/Special:FilePath/" + url.PathEscape(strings.ReplaceAll(img, " ", "_")) + "?width=600"
	}
	return c
}

func pickLang(m map[string]wbLangValue, prefs ...string) string {
	for _, lang := range prefs {
		if v, ok := m[lang]; ok && v.Value != "" {
			return v.Value
		}
	}
	for _, v := range m {
		if v.Value != "" {
			return v.Value
		}
	}
	return ""
}

func snakEntityID(s wbSnak) string {
	if s.DataValue == nil || s.DataValue.Type != "wikibase-entityid" {
		return ""
	}
	var v struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(s.DataValue.Value, &v) == nil {
		return v.ID
	}
	return ""
}

func qualifierString(cl wbClaim, prop string) string {
	for _, q := range cl.Qualifiers[prop] {
		if s := snakString(q); s != "" {
			return s
		}
	}
	return ""
}

func snakString(s wbSnak) string {
	if s.DataValue == nil || s.DataValue.Type != "string" {
		return ""
	}
	var out string
	if json.Unmarshal(s.DataValue.Value, &out) == nil {
		return strings.TrimSpace(out)
	}
	return ""
}

func firstStringClaim(claims []wbClaim) string {
	for _, cl := range claims {
		if s := snakString(cl.MainSnak); s != "" {
			return s
		}
	}
	return ""
}

func firstMonolingualText(claims []wbClaim) string {
	for _, cl := range claims {
		if cl.MainSnak.DataValue == nil || cl.MainSnak.DataValue.Type != "monolingualtext" {
			continue
		}
		var v struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(cl.MainSnak.DataValue.Value, &v) == nil && v.Text != "" {
			return strings.TrimSpace(v.Text)
		}
	}
	return ""
}

func firstTimeClaim(claims []wbClaim) string {
	for _, cl := range claims {
		if cl.MainSnak.DataValue == nil || cl.MainSnak.DataValue.Type != "time" {
			continue
		}
		var v struct {
			Time string `json:"time"`
		}
		if json.Unmarshal(cl.MainSnak.DataValue.Value, &v) != nil || v.Time == "" {
			continue
		}
		raw := strings.TrimPrefix(v.Time, "+")
		if idx := strings.IndexByte(raw, 'T'); idx > 0 {
			raw = raw[:idx]
		}
		raw = strings.TrimSuffix(raw, "-00-00")
		raw = strings.TrimSuffix(raw, "-00")
		if raw != "" {
			return raw
		}
	}
	return ""
}
