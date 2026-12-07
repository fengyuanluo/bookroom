// Package hardcover implements the Hardcover GraphQL metadata provider.
package hardcover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultEndpoint = "https://api.hardcover.app/v1/graphql"

var descriptor = scrape.Descriptor{
	ID:               "hardcover",
	Name:             "Hardcover",
	Description:      "Hardcover GraphQL book metadata and series database",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"en"},
	DefaultPriority:  50,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_HARDCOVER_TOKEN"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "Hardcover",
	DocsURL:       "https://docs.hardcover.app/api/getting-started/",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "token",
			Label:       "API Token",
			Type:        "string",
			Description: "Hardcover personal access token",
			Secret:      true,
			EnvVar:      "BOOKROOM_HARDCOVER_TOKEN",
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
		tok := rc.GetEnv("BOOKROOM_HARDCOVER_TOKEN")
		p := New(tok)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Endpoint = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries the Hardcover GraphQL API with a personal access token.
type Provider struct {
	Token    string
	Endpoint string
	c        *scrape.HTTPClient
}

// New constructs a Hardcover provider with the given personal access token.
func New(token string) *Provider {
	return &Provider{
		Token:    token,
		Endpoint: defaultEndpoint,
		c:        scrape.NewHTTPClient(descriptor.ID, 1, "", token),
	}
}

func (h *Provider) ID() string                    { return descriptor.ID }
func (h *Provider) Name() string                  { return descriptor.Name }
func (h *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (h *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (h *Provider) ResetPause()                   { h.c.ResetPause() }

func (h *Provider) Enabled() (bool, string) {
	if h.Token == "" {
		return false, "set BOOKROOM_HARDCOVER_TOKEN"
	}
	return true, ""
}

func (h *Provider) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": q, "variables": vars})
	req, err := http.NewRequest(http.MethodPost, h.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	auth := h.Token
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		auth = "Bearer " + auth
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	var res struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := h.c.DecodeJSON(ctx, req, &res); err != nil {
		return err
	}
	if len(res.Errors) > 0 {
		return fmt.Errorf("hardcover: %s", res.Errors[0].Message)
	}
	return json.Unmarshal(res.Data, out)
}

type hcEdition struct {
	ISBN13    string `json:"isbn_13"`
	Publisher *struct {
		Name string `json:"name"`
	} `json:"publisher"`
}

type hcBook struct {
	ID            int         `json:"id"`
	Title         string      `json:"title"`
	Description   string      `json:"description"`
	ReleaseDate   string      `json:"release_date"`
	Pages         int         `json:"pages"`
	Slug          string      `json:"slug"`
	Image         *hcURL      `json:"image"`
	Contributions []hcCon     `json:"contributions"`
	Editions      []hcEdition `json:"editions"`
}

type hcURL struct {
	URL string `json:"url"`
}

type hcCon struct {
	Author struct {
		Name string `json:"name"`
	} `json:"author"`
}

func (b *hcBook) candidate() scrape.Candidate {
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: strconv.Itoa(b.ID)}
	c.Title, c.Description, c.Published, c.WorkType = b.Title, library.StripHTML(b.Description), b.ReleaseDate, api.WorkTypePublished
	if b.Slug != "" {
		c.SourceURL = "https://hardcover.app/books/" + b.Slug
	}
	if b.Pages > 0 {
		c.PageCount = new(b.Pages)
	}
	if b.Image != nil {
		c.CoverURL = b.Image.URL
	}
	for _, a := range b.Contributions {
		c.Authors = append(c.Authors, a.Author.Name)
	}
	for _, ed := range b.Editions {
		if c.Publisher == "" && ed.Publisher != nil && ed.Publisher.Name != "" {
			c.Publisher = ed.Publisher.Name
		}
		if c.ISBN == "" && ed.ISBN13 != "" {
			if n, ok := library.NormalizeISBN(ed.ISBN13); ok {
				c.ISBN = n
			}
		}
	}
	return c
}

const hcBookFields = `id title description release_date pages slug image { url } contributions { author { name } }`

func (h *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if q.ISBN != "" {
		var res struct {
			Editions []struct {
				ISBN13    string `json:"isbn_13"`
				Publisher *struct {
					Name string `json:"name"`
				} `json:"publisher"`
				Book hcBook `json:"book"`
			} `json:"editions"`
		}
		err := h.query(ctx, `query ($isbn: String!) { editions(where: {isbn_13: {_eq: $isbn}}, limit: 5) { isbn_13 publisher { name } book { `+hcBookFields+` } } }`,
			map[string]any{"isbn": q.ISBN}, &res)
		if err != nil {
			return nil, err
		}
		out := make([]scrape.Candidate, 0, len(res.Editions))
		for _, e := range res.Editions {
			c := e.Book.candidate()
			if norm, ok := library.NormalizeISBN(e.ISBN13); ok {
				c.ISBN = norm
				c.ProviderID = strconv.Itoa(e.Book.ID) + ":" + norm
			} else if e.ISBN13 != "" {
				c.ISBN = e.ISBN13
				c.ProviderID = strconv.Itoa(e.Book.ID) + ":" + e.ISBN13
			}
			if e.Publisher != nil {
				c.Publisher = e.Publisher.Name
			}
			out = append(out, c)
		}
		return out, nil
	}
	var res struct {
		Search struct {
			Results struct {
				Hits []struct {
					Document struct {
						ID          json.Number `json:"id"`
						Title       string      `json:"title"`
						AuthorNames []string    `json:"author_names"`
						ISBNs       []string    `json:"isbns"`
						ReleaseYear int         `json:"release_year"`
						Pages       int         `json:"pages"`
						Slug        string      `json:"slug"`
						Image       *hcURL      `json:"image"`
					} `json:"document"`
				} `json:"hits"`
			} `json:"results"`
		} `json:"search"`
	}
	term := strings.TrimSpace(q.Title + " " + q.Author)
	err := h.query(ctx, `query ($q: String!) { search(query: $q, query_type: "Book", per_page: 5, page: 1) { results } }`,
		map[string]any{"q": term}, &res)
	if err != nil {
		return nil, err
	}
	var out []scrape.Candidate
	for _, hit := range res.Search.Results.Hits {
		d := hit.Document
		c := scrape.Candidate{Provider: descriptor.ID, ProviderID: d.ID.String()}
		c.Title, c.Authors, c.WorkType = d.Title, d.AuthorNames, api.WorkTypePublished
		if d.ReleaseYear > 0 {
			c.Published = strconv.Itoa(d.ReleaseYear)
		}
		if d.Pages > 0 {
			c.PageCount = new(d.Pages)
		}
		if d.Image != nil {
			c.CoverURL = d.Image.URL
		}
		if d.Slug != "" {
			c.SourceURL = "https://hardcover.app/books/" + d.Slug
		}
		for _, i := range d.ISBNs {
			if n, ok := library.NormalizeISBN(i); ok {
				c.ISBN = n
				break
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (h *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	bookIDStr, isbn, hasISBN := strings.Cut(id, ":")
	n, err := strconv.Atoi(bookIDStr)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var res struct {
		Book *hcBook `json:"books_by_pk"`
	}
	if hasISBN {
		norm, ok := library.NormalizeISBN(isbn)
		if !ok {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		isbn = norm
		q := `query ($id: Int!, $isbn: String!) { books_by_pk(id: $id) { ` + hcBookFields + ` editions(where: {isbn_13: {_eq: $isbn}}, limit: 1) { isbn_13 publisher { name } } } }`
		if err := h.query(ctx, q, map[string]any{"id": n, "isbn": isbn}, &res); err != nil {
			return scrape.Candidate{}, err
		}
	} else {
		if err := h.query(ctx, `query ($id: Int!) { books_by_pk(id: $id) { `+hcBookFields+` editions(limit: 1) { isbn_13 publisher { name } } } }`, map[string]any{"id": n}, &res); err != nil {
			return scrape.Candidate{}, err
		}
	}
	if res.Book == nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	c := res.Book.candidate()
	if hasISBN {
		c.ProviderID = strconv.Itoa(n) + ":" + isbn
		if c.ISBN == "" {
			c.ISBN = isbn
		}
	}
	return c, nil
}
