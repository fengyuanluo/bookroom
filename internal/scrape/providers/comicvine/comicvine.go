// Package comicvine implements the Comic Vine REST API metadata provider.
package comicvine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase      = "https://comicvine.gamespot.com/api"
	defaultUserAgent = "BookRoom/1.0 (self-hosted library server)"
)

var descriptor = scrape.Descriptor{
	ID:               "comicvine",
	Name:             "Comic Vine",
	Description:      "Comic Vine REST API comic volume and issue metadata",
	WorkType:         api.WorkTypeComic,
	WorkTypes:        []api.WorkType{api.WorkTypeComic},
	Languages:        []string{"en"},
	DefaultPriority:  260,
	DefaultEnabled:   true,
	DefaultRateLimit: 0.5,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_COMICVINE_KEY"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookLore / Grimmory / Calibre-Web / CWA / BookOrbit / Komf",
	DocsURL:       "https://comicvine.gamespot.com/api/documentation",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "apiKey",
			Label:       "API Key",
			Type:        "string",
			Description: "Comic Vine API key (200 req/hr limit)",
			Secret:      true,
			EnvVar:      "BOOKROOM_COMICVINE_KEY",
		},
	},
	SampleQuery: scrape.Query{
		Title: "Batman",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		key := rc.GetEnv("BOOKROOM_COMICVINE_KEY")
		p := New(key)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the Comic Vine API using a user-supplied API key.
type Provider struct {
	Key  string
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Comic Vine provider with the given API key.
func New(key string) *Provider {
	key = strings.TrimSpace(key)
	return &Provider{
		Key:  key,
		Base: defaultBase,
		c:    scrape.NewHTTPClient(descriptor.ID, descriptor.DefaultRateLimit, defaultUserAgent, key),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if p.Key == "" {
		return false, "set BOOKROOM_COMICVINE_KEY"
	}
	return true, ""
}

type cvImage struct {
	OriginalURL string `json:"original_url"`
	SuperURL    string `json:"super_url"`
	MediumURL   string `json:"medium_url"`
	SmallURL    string `json:"small_url"`
}

func (img *cvImage) bestURL() string {
	if img == nil {
		return ""
	}
	for _, u := range []string{img.OriginalURL, img.SuperURL, img.MediumURL, img.SmallURL} {
		if u != "" {
			return u
		}
	}
	return ""
}

type cvPersonCredit struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type cvRecord struct {
	ID            int              `json:"id"`
	ResourceType  string           `json:"resource_type"`
	Name          string           `json:"name"`
	IssueNumber   string           `json:"issue_number"`
	StartYear     string           `json:"start_year"`
	CoverDate     string           `json:"cover_date"`
	StoreDate     string           `json:"store_date"`
	Deck          string           `json:"deck"`
	Description   string           `json:"description"`
	SiteDetailURL string           `json:"site_detail_url"`
	Image         *cvImage         `json:"image"`
	PersonCredits []cvPersonCredit `json:"person_credits"`
	Publisher     *struct {
		Name string `json:"name"`
	} `json:"publisher"`
	Volume *struct {
		Name string `json:"name"`
	} `json:"volume"`
}

func (r *cvRecord) candidate() scrape.Candidate {
	pid := strconv.Itoa(r.ID)
	title := r.Name
	if r.ResourceType == "issue" || r.IssueNumber != "" {
		pid = "4000-" + strconv.Itoa(r.ID)
		if r.Volume != nil && r.Volume.Name != "" && r.IssueNumber != "" {
			if title == "" {
				title = r.Volume.Name + " #" + r.IssueNumber
			} else {
				title = r.Volume.Name + " #" + r.IssueNumber + " - " + title
			}
		}
	}
	desc := library.StripHTML(r.Description)
	if desc == "" {
		desc = strings.TrimSpace(r.Deck)
	}
	var publisher string
	if r.Publisher != nil {
		publisher = r.Publisher.Name
	}
	published := strings.TrimSpace(r.StartYear)
	if published == "" {
		published = strings.TrimSpace(r.CoverDate)
	}
	if published == "" {
		published = strings.TrimSpace(r.StoreDate)
	}

	var authors []string
	seen := map[string]struct{}{}
	for _, pc := range r.PersonCredits {
		name := strings.TrimSpace(pc.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			authors = append(authors, name)
		}
	}

	var series string
	if r.Volume != nil {
		series = r.Volume.Name
	}

	return scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: pid,
		CoverURL:   r.Image.bestURL(),
		SourceURL:  r.SiteDetailURL,
		Metadata: library.Metadata{
			Title:       title,
			Authors:     authors,
			Series:      series,
			Description: desc,
			Publisher:   publisher,
			Published:   published,
			Language:    "en",
			WorkType:    api.WorkTypeComic,
		},
	}
}

type cvEnvelope struct {
	StatusCode int             `json:"status_code"`
	Error      string          `json:"error"`
	Results    json.RawMessage `json:"results"`
}

func (p *Provider) checkStatus(env cvEnvelope) error {
	msg := scrape.RedactString(env.Error, p.Key)
	switch env.StatusCode {
	case 1:
		return nil
	case 100:
		return &scrape.AuthError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusUnauthorized,
			Message:    msg,
		}
	case 101:
		return scrape.ErrNotFound
	case 107:
		return &scrape.PauseError{
			Provider:   descriptor.ID,
			RetryAt:    time.Now().Add(time.Hour),
			Reason:     msg,
			StatusCode: http.StatusTooManyRequests,
		}
	default:
		return &scrape.UpstreamError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusBadGateway,
			Message:    msg,
		}
	}
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	queryStr := strings.TrimSpace(q.Title)
	if queryStr == "" {
		return nil, nil
	}
	params := url.Values{
		"api_key":   {p.Key},
		"format":    {"json"},
		"resources": {"volume,issue"},
		"query":     {queryStr},
		"limit":     {"10"},
	}
	var env cvEnvelope
	if err := p.c.GetJSON(ctx, p.Base+"/search/?"+params.Encode(), nil, &env); err != nil {
		return nil, err
	}
	if err := p.checkStatus(env); err != nil {
		return nil, err
	}
	var records []cvRecord
	if len(env.Results) > 0 && string(env.Results) != "null" {
		if err := json.Unmarshal(env.Results, &records); err != nil {
			return nil, err
		}
	}
	out := make([]scrape.Candidate, 0, len(records))
	for i := range records {
		out = append(out, records[i].candidate())
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var endpoint string
	switch {
	case strings.HasPrefix(id, "4000-"):
		endpoint = p.Base + "/issue/" + safeID + "/"
	case strings.HasPrefix(id, "4050-"):
		endpoint = p.Base + "/volume/" + safeID + "/"
	default:
		endpoint = p.Base + "/volume/4050-" + safeID + "/"
	}
	params := url.Values{
		"api_key": {p.Key},
		"format":  {"json"},
	}
	var env cvEnvelope
	if err := p.c.GetJSON(ctx, endpoint+"?"+params.Encode(), nil, &env); err != nil {
		return scrape.Candidate{}, err
	}
	if err := p.checkStatus(env); err != nil {
		return scrape.Candidate{}, err
	}
	var rec cvRecord
	if err := json.Unmarshal(env.Results, &rec); err != nil {
		return scrape.Candidate{}, err
	}
	if rec.ID == 0 {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return rec.candidate(), nil
}
