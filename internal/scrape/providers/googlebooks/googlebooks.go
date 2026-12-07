// Package googlebooks implements the Google Books API v1 metadata provider.
package googlebooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://www.googleapis.com/books/v1"

var descriptor = scrape.Descriptor{
	ID:               "googlebooks",
	Name:             "Google Books",
	Description:      "Google Books API v1 bibliographic metadata and cover search",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"en", "zh", "ja", "de", "fr", "es"},
	DefaultPriority:  10,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_GOOGLE_BOOKS_KEY"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Google Books API",
	DocsURL:       "https://developers.google.com/books/docs/v1/using",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "apiKey",
			Label:       "API Key",
			Type:        "string",
			Description: "Google Books API key (the keyless daily quota is 0)",
			Secret:      true,
			EnvVar:      "BOOKROOM_GOOGLE_BOOKS_KEY",
		},
	},
	SampleQuery: scrape.Query{
		ISBN:   "9780765382030",
		Title:  "The Three-Body Problem",
		Author: "Liu Cixin",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		key := rc.GetEnv("BOOKROOM_GOOGLE_BOOKS_KEY")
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

// Provider queries the Google Books API. A key is mandatory: the keyless daily quota is 0.
type Provider struct {
	Key  string
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Google Books provider with the given API key.
func New(key string) *Provider {
	return &Provider{
		Key:  key,
		Base: defaultBase,
		c:    scrape.NewHTTPClient("googlebooks", 1, "", key),
	}
}

func (g *Provider) ID() string                    { return descriptor.ID }
func (g *Provider) Name() string                  { return descriptor.Name }
func (g *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (g *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (g *Provider) ResetPause()                   { g.c.ResetPause() }

// SetHTTPClient overrides the underlying HTTP client (intended for httptest tests).
func (g *Provider) SetHTTPClient(hc *http.Client) { g.c.SetHTTPClient(hc) }

func (g *Provider) Enabled() (bool, string) {
	if g.Key == "" {
		return false, "set BOOKROOM_GOOGLE_BOOKS_KEY (the keyless quota is 0)"
	}
	return true, ""
}

func (g *Provider) headers() http.Header {
	if g.Key == "" {
		return nil
	}
	return http.Header{"X-Goog-Api-Key": {g.Key}}
}

func (g *Provider) classifyErr(err error) error {
	if err == nil {
		return nil
	}
	err = scrape.RedactError(err, g.Key)
	var ue *scrape.UpstreamError
	if errors.As(err, &ue) && ue.StatusCode == http.StatusBadRequest {
		lower := strings.ToLower(ue.Message)
		if strings.Contains(lower, "api key not valid") ||
			strings.Contains(lower, "api_key_invalid") ||
			strings.Contains(lower, "invalid api key") {
			return &scrape.AuthError{
				Provider:   descriptor.ID,
				StatusCode: ue.StatusCode,
				Message:    ue.Message,
				Err:        ue,
			}
		}
	}
	return err
}

type googleVolume struct {
	ID         string `json:"id"`
	VolumeInfo struct {
		Title               string   `json:"title"`
		Subtitle            string   `json:"subtitle"`
		Authors             []string `json:"authors"`
		Publisher           string   `json:"publisher"`
		PublishedDate       string   `json:"publishedDate"`
		Description         string   `json:"description"`
		PageCount           int      `json:"pageCount"`
		Language            string   `json:"language"`
		Categories          []string `json:"categories"`
		IndustryIdentifiers []struct {
			Type       string `json:"type"`
			Identifier string `json:"identifier"`
		} `json:"industryIdentifiers"`
		ImageLinks map[string]string `json:"imageLinks"`
		InfoLink   string            `json:"canonicalVolumeLink"`
	} `json:"volumeInfo"`
}

func (v *googleVolume) candidate(preferredISBN string) scrape.Candidate {
	vi := &v.VolumeInfo
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: v.ID, SourceURL: vi.InfoLink}

	title := strings.TrimSpace(vi.Title)
	if sub := strings.TrimSpace(vi.Subtitle); sub != "" {
		if title == "" {
			title = sub
		} else if !strings.Contains(strings.ToLower(title), strings.ToLower(sub)) {
			title = title + ": " + sub
		}
	}
	c.Title = title
	c.Authors, c.Publisher, c.Published = vi.Authors, vi.Publisher, vi.PublishedDate
	c.Description, c.Language, c.Tags, c.WorkType = library.StripHTML(vi.Description), vi.Language, vi.Categories, api.WorkTypePublished
	if vi.PageCount > 0 {
		c.PageCount = new(vi.PageCount)
	}
	for _, id := range vi.IndustryIdentifiers {
		isbn, ok := library.NormalizeISBN(id.Identifier)
		if !ok {
			continue
		}
		if preferredISBN != "" && isbn == preferredISBN {
			c.ISBN = isbn
			break
		}
		if c.ISBN == "" || id.Type == "ISBN_13" {
			c.ISBN = isbn
		}
	}
	for _, size := range []string{"extraLarge", "large", "medium", "small", "thumbnail", "smallThumbnail"} {
		if u := vi.ImageLinks[size]; u != "" {
			c.CoverURL = cleanCoverURL(u)
			break
		}
	}
	return c
}

func cleanCoverURL(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") {
		raw = "https://" + strings.TrimPrefix(raw, "http://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return strings.ReplaceAll(raw, "&edge=curl", "")
	}
	q := u.Query()
	if q.Get("edge") == "curl" {
		q.Del("edge")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func buildTextQuery(title, author string) string {
	var parts []string
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, "intitle:"+t)
	}
	if a := strings.TrimSpace(author); a != "" {
		parts = append(parts, "inauthor:"+a)
	}
	return strings.Join(parts, " ")
}

func (g *Provider) searchVolumes(ctx context.Context, query, preferredISBN string) ([]scrape.Candidate, error) {
	var res struct {
		Items []googleVolume `json:"items"`
	}
	u := fmt.Sprintf("%s/volumes?q=%s&maxResults=5", g.Base, url.QueryEscape(query))
	if err := g.c.GetJSON(ctx, u, g.headers(), &res); err != nil {
		return nil, g.classifyErr(err)
	}
	out := make([]scrape.Candidate, 0, len(res.Items))
	for i := range res.Items {
		out = append(out, res.Items[i].candidate(preferredISBN))
	}
	return out, nil
}

func (g *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if q.ISBN != "" {
		cands, err := g.searchVolumes(ctx, "isbn:"+q.ISBN, q.ISBN)
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			if fallback := buildTextQuery(q.Title, q.Author); fallback != "" {
				return g.searchVolumes(ctx, fallback, q.ISBN)
			}
		}
		return cands, nil
	}
	textQuery := buildTextQuery(q.Title, q.Author)
	if textQuery == "" {
		return nil, nil
	}
	return g.searchVolumes(ctx, textQuery, "")
}

func (g *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	safeID, err := scrape.SafePathSegment(strings.TrimSpace(id))
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var v googleVolume
	u := fmt.Sprintf("%s/volumes/%s", g.Base, safeID)
	if err := g.c.GetJSON(ctx, u, g.headers(), &v); err != nil {
		return scrape.Candidate{}, g.classifyErr(err)
	}
	return v.candidate(""), nil
}
