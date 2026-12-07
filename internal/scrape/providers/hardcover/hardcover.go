// Package hardcover implements the Hardcover GraphQL metadata provider.
package hardcover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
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
		return scrape.RedactError(err, h.Token)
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
		var abe *scrape.AntiBotError
		if errors.As(err, &abe) && abe.StatusCode == http.StatusForbidden {
			lower := strings.ToLower(abe.Reason)
			if !strings.Contains(lower, "cloudflare") && !strings.Contains(lower, "cf-browser-verification") {
				return &scrape.AuthError{
					Provider:   descriptor.ID,
					StatusCode: abe.StatusCode,
					Message:    scrape.RedactString(abe.Reason, h.Token),
					Err:        abe,
				}
			}
		}
		return scrape.RedactError(err, h.Token)
	}
	if len(res.Errors) > 0 {
		rawMsg := res.Errors[0].Message
		lower := strings.ToLower(rawMsg)
		msg := scrape.RedactString(rawMsg, h.Token)
		if strings.Contains(lower, "invalid token") ||
			strings.Contains(lower, "invalid_token") ||
			strings.Contains(lower, "unauthorized") ||
			strings.Contains(lower, "jwt") ||
			strings.Contains(lower, "expired") {
			return &scrape.AuthError{
				Provider:   descriptor.ID,
				StatusCode: http.StatusUnauthorized,
				Message:    msg,
			}
		}
		return fmt.Errorf("hardcover: %s", msg)
	}
	return json.Unmarshal(res.Data, out)
}

type hcURL struct {
	URL string `json:"url"`
}

type hcLang struct {
	Code2    string `json:"code2"`
	Code3    string `json:"code3"`
	Language string `json:"language"`
}

type hcEdition struct {
	ISBN13      string  `json:"isbn_13"`
	ISBN10      string  `json:"isbn_10"`
	Title       string  `json:"title"`
	Subtitle    string  `json:"subtitle"`
	ReleaseDate string  `json:"release_date"`
	Pages       int     `json:"pages"`
	Image       *hcURL  `json:"image"`
	Language    *hcLang `json:"language"`
	Publisher   *struct {
		Name string `json:"name"`
	} `json:"publisher"`
}

type hcCon struct {
	Contribution string `json:"contribution"`
	Author       struct {
		Name string `json:"name"`
	} `json:"author"`
}

type hcBookSeries struct {
	Position *float64 `json:"position"`
	Series   *struct {
		Name string `json:"name"`
	} `json:"series"`
}

type hcBook struct {
	ID            int             `json:"id"`
	Title         string          `json:"title"`
	Subtitle      string          `json:"subtitle"`
	Description   string          `json:"description"`
	ReleaseDate   string          `json:"release_date"`
	Pages         int             `json:"pages"`
	Slug          string          `json:"slug"`
	Image         *hcURL          `json:"image"`
	Contributions []hcCon         `json:"contributions"`
	BookSeries    []hcBookSeries  `json:"book_series"`
	CachedTags    json.RawMessage `json:"cached_tags"`
	Editions      []hcEdition     `json:"editions"`
}

var iso6392To1 = map[string]string{
	"chi": "zh", "zho": "zh",
	"eng": "en",
	"jpn": "ja",
	"deu": "de", "ger": "de",
	"fre": "fr", "fra": "fr",
	"rus": "ru",
	"pol": "pl",
	"spa": "es",
	"ita": "it",
	"por": "pt",
	"kor": "ko",
}

func mergeTitleSubtitle(title, subtitle string) string {
	t := strings.TrimSpace(title)
	s := strings.TrimSpace(subtitle)
	if s == "" {
		return t
	}
	if t == "" {
		return s
	}
	if strings.Contains(strings.ToLower(t), strings.ToLower(s)) {
		return t
	}
	return t + ": " + s
}

func extractLanguage(l *hcLang) string {
	if l == nil {
		return ""
	}
	if c2 := strings.ToLower(strings.TrimSpace(l.Code2)); c2 != "" {
		return c2
	}
	if c3 := strings.ToLower(strings.TrimSpace(l.Code3)); c3 != "" {
		if m, ok := iso6392To1[c3]; ok {
			return m
		}
		return c3
	}
	switch strings.ToLower(strings.TrimSpace(l.Language)) {
	case "english":
		return "en"
	case "chinese":
		return "zh"
	case "japanese":
		return "ja"
	case "german":
		return "de"
	case "french":
		return "fr"
	case "spanish":
		return "es"
	}
	return ""
}

func filterContributions(cons []hcCon) []string {
	var primary, fallback []string
	for _, con := range cons {
		name := strings.TrimSpace(con.Author.Name)
		if name == "" {
			continue
		}
		if !slices.Contains(fallback, name) {
			fallback = append(fallback, name)
		}
		role := strings.ToLower(strings.TrimSpace(con.Contribution))
		if role == "" || role == "author" || role == "co-author" || role == "writer" {
			if !slices.Contains(primary, name) {
				primary = append(primary, name)
			}
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return fallback
}

func parseCachedTags(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var out []string
	appendTag := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) && len(out) < 15 {
			out = append(out, s)
		}
	}
	extractItem := func(v any) {
		switch x := v.(type) {
		case string:
			appendTag(x)
		case map[string]any:
			if t, ok := x["tag"].(string); ok {
				appendTag(t)
			} else if n, ok := x["name"].(string); ok {
				appendTag(n)
			}
		}
	}
	extractSlice := func(arr []any) {
		for _, item := range arr {
			extractItem(item)
		}
	}

	var arr []any
	if json.Unmarshal(raw, &arr) == nil {
		extractSlice(arr)
		return out
	}
	var obj map[string][]any
	if json.Unmarshal(raw, &obj) == nil {
		if genre, ok := obj["Genre"]; ok {
			extractSlice(genre)
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			if k != "Genre" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			extractSlice(obj[k])
		}
	}
	return out
}

func editionScore(ed hcEdition) int {
	score := 0
	if _, ok := library.NormalizeISBN(ed.ISBN13); ok {
		score += 4
	} else if _, ok := library.NormalizeISBN(ed.ISBN10); ok {
		score += 3
	}
	if ed.Publisher != nil && strings.TrimSpace(ed.Publisher.Name) != "" {
		score += 2
	}
	if extractLanguage(ed.Language) != "" {
		score += 2
	}
	if ed.ReleaseDate != "" {
		score++
	}
	if ed.Pages > 0 {
		score++
	}
	if ed.Image != nil && ed.Image.URL != "" {
		score++
	}
	if ed.Subtitle != "" {
		score++
	}
	return score
}

func applyEdition(c *scrape.Candidate, ed *hcEdition) {
	if ed == nil {
		return
	}
	if c.Title == "" && ed.Title != "" {
		c.Title = mergeTitleSubtitle(ed.Title, ed.Subtitle)
	} else if ed.Subtitle != "" {
		c.Title = mergeTitleSubtitle(c.Title, ed.Subtitle)
	}
	if ed.Publisher != nil && strings.TrimSpace(ed.Publisher.Name) != "" {
		c.Publisher = strings.TrimSpace(ed.Publisher.Name)
	}
	if ed.ReleaseDate != "" {
		c.Published = ed.ReleaseDate
	}
	if ed.Pages > 0 {
		c.PageCount = new(ed.Pages)
	}
	if ed.Image != nil && ed.Image.URL != "" {
		c.CoverURL = ed.Image.URL
	}
	if lang := extractLanguage(ed.Language); lang != "" {
		c.Language = lang
	}
	if n, ok := library.NormalizeISBN(ed.ISBN13); ok {
		c.ISBN = n
	} else if n, ok := library.NormalizeISBN(ed.ISBN10); ok {
		c.ISBN = n
	}
}

func (b *hcBook) candidate() scrape.Candidate {
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: strconv.Itoa(b.ID)}
	c.Title = mergeTitleSubtitle(b.Title, b.Subtitle)
	c.Description = library.StripHTML(b.Description)
	c.Published = b.ReleaseDate
	c.WorkType = api.WorkTypePublished
	if b.Slug != "" {
		c.SourceURL = "https://hardcover.app/books/" + b.Slug
	}
	if b.Pages > 0 {
		c.PageCount = new(b.Pages)
	}
	if b.Image != nil {
		c.CoverURL = b.Image.URL
	}
	c.Authors = filterContributions(b.Contributions)
	for _, bs := range b.BookSeries {
		if bs.Series != nil && strings.TrimSpace(bs.Series.Name) != "" {
			c.Series = strings.TrimSpace(bs.Series.Name)
			if bs.Position != nil {
				c.SeriesIndex = new(*bs.Position)
			}
			break
		}
	}
	c.Tags = parseCachedTags(b.CachedTags)

	bestIdx := -1
	bestScore := -1
	for i := range b.Editions {
		if sc := editionScore(b.Editions[i]); sc > bestScore {
			bestScore = sc
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		applyEdition(&c, &b.Editions[bestIdx])
	}
	return c
}

func isbn13To10(isbn13 string) string {
	norm, ok := library.NormalizeISBN(isbn13)
	if !ok || !strings.HasPrefix(norm, "978") || len(norm) != 13 {
		return ""
	}
	core := norm[3:12]
	sum := 0
	for i := range 9 {
		sum += int(core[i]-'0') * (10 - i)
	}
	chk := (11 - sum%11) % 11
	if chk == 10 {
		return core + "X"
	}
	return core + string(byte('0'+chk))
}

const (
	hcBookFields    = `id title subtitle description release_date pages slug image { url } contributions { contribution author { name } } book_series { position series { name } } cached_tags`
	hcEditionFields = `isbn_13 isbn_10 title subtitle release_date pages publisher { name } language { code2 code3 language } image { url }`
)

type hcSearchEdition struct {
	hcEdition
	Book hcBook `json:"book"`
}

func (h *Provider) searchByISBNField(ctx context.Context, field, value string) ([]hcSearchEdition, error) {
	var res struct {
		Editions []hcSearchEdition `json:"editions"`
	}
	q := fmt.Sprintf(`query ($isbn: String!) { editions(where: {%s: {_eq: $isbn}}, limit: 5) { %s book { %s } } }`,
		field, hcEditionFields, hcBookFields)
	if err := h.query(ctx, q, map[string]any{"isbn": value}, &res); err != nil {
		return nil, err
	}
	return res.Editions, nil
}

func (h *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if q.ISBN != "" {
		eds, err := h.searchByISBNField(ctx, "isbn_13", q.ISBN)
		if err != nil {
			return nil, err
		}
		if len(eds) == 0 {
			if isbn10 := isbn13To10(q.ISBN); isbn10 != "" {
				eds, err = h.searchByISBNField(ctx, "isbn_10", isbn10)
				if err != nil {
					return nil, err
				}
			}
		}
		out := make([]scrape.Candidate, 0, len(eds))
		for i := range eds {
			e := &eds[i]
			c := e.Book.candidate()
			applyEdition(&c, &e.hcEdition)
			if c.ISBN != "" {
				c.ProviderID = strconv.Itoa(e.Book.ID) + ":" + c.ISBN
			} else if e.ISBN13 != "" {
				c.ISBN = e.ISBN13
				c.ProviderID = strconv.Itoa(e.Book.ID) + ":" + e.ISBN13
			} else if e.ISBN10 != "" {
				c.ISBN = e.ISBN10
				c.ProviderID = strconv.Itoa(e.Book.ID) + ":" + e.ISBN10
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
						ID             json.Number     `json:"id"`
						Title          string          `json:"title"`
						Subtitle       string          `json:"subtitle"`
						Description    string          `json:"description"`
						AuthorNames    []string        `json:"author_names"`
						ISBNs          []string        `json:"isbns"`
						ReleaseYear    int             `json:"release_year"`
						ReleaseDate    string          `json:"release_date"`
						Pages          int             `json:"pages"`
						Slug           string          `json:"slug"`
						Image          *hcURL          `json:"image"`
						Genres         []string        `json:"genres"`
						Tags           []string        `json:"tags"`
						CachedTags     json.RawMessage `json:"cached_tags"`
						PublisherNames []string        `json:"publisher_names"`
						SeriesNames    []string        `json:"series_names"`
						FeaturedSeries *hcBookSeries   `json:"featured_series"`
					} `json:"document"`
				} `json:"hits"`
			} `json:"results"`
		} `json:"search"`
	}
	term := strings.TrimSpace(q.Title + " " + q.Author)
	if term == "" {
		return nil, nil
	}
	err := h.query(ctx, `query ($q: String!) { search(query: $q, query_type: "Book", per_page: 5, page: 1) { results } }`,
		map[string]any{"q": term}, &res)
	if err != nil {
		return nil, err
	}
	var out []scrape.Candidate
	for _, hit := range res.Search.Results.Hits {
		d := hit.Document
		c := scrape.Candidate{Provider: descriptor.ID, ProviderID: d.ID.String()}
		c.Title = mergeTitleSubtitle(d.Title, d.Subtitle)
		c.Authors = d.AuthorNames
		c.Description = library.StripHTML(d.Description)
		c.WorkType = api.WorkTypePublished
		if d.ReleaseDate != "" {
			c.Published = d.ReleaseDate
		} else if d.ReleaseYear > 0 {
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
		if len(d.PublisherNames) > 0 {
			c.Publisher = strings.TrimSpace(d.PublisherNames[0])
		}
		if d.FeaturedSeries != nil && d.FeaturedSeries.Series != nil && strings.TrimSpace(d.FeaturedSeries.Series.Name) != "" {
			c.Series = strings.TrimSpace(d.FeaturedSeries.Series.Name)
			if d.FeaturedSeries.Position != nil {
				c.SeriesIndex = new(*d.FeaturedSeries.Position)
			}
		} else if len(d.SeriesNames) > 0 {
			c.Series = strings.TrimSpace(d.SeriesNames[0])
		}
		var tags []string
		for _, list := range [][]string{d.Genres, d.Tags, parseCachedTags(d.CachedTags)} {
			for _, t := range list {
				t = strings.TrimSpace(t)
				if t != "" && !slices.Contains(tags, t) && len(tags) < 15 {
					tags = append(tags, t)
				}
			}
		}
		c.Tags = tags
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

func (h *Provider) getBookByID(ctx context.Context, id int, whereClause string, vars map[string]any) (*hcBook, error) {
	var res struct {
		Book *hcBook `json:"books_by_pk"`
	}
	varDef := "$id: Int!"
	if _, hasISBN := vars["isbn"]; hasISBN {
		varDef = "$id: Int!, $isbn: String!"
	}
	q := fmt.Sprintf(`query (%s) { books_by_pk(id: $id) { %s editions(%s) { %s } } }`,
		varDef, hcBookFields, whereClause, hcEditionFields)
	if err := h.query(ctx, q, vars, &res); err != nil {
		return nil, err
	}
	return res.Book, nil
}

func (h *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	bookIDStr, isbn, hasISBN := strings.Cut(id, ":")
	n, err := strconv.Atoi(bookIDStr)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	var book *hcBook
	if hasISBN {
		norm, ok := library.NormalizeISBN(isbn)
		if !ok {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		isbn = norm
		book, err = h.getBookByID(ctx, n, "where: {isbn_13: {_eq: $isbn}}, limit: 1", map[string]any{"id": n, "isbn": isbn})
		if err != nil {
			return scrape.Candidate{}, err
		}
		if book != nil && len(book.Editions) == 0 {
			if isbn10 := isbn13To10(isbn); isbn10 != "" {
				fb, fberr := h.getBookByID(ctx, n, "where: {isbn_10: {_eq: $isbn}}, limit: 1", map[string]any{"id": n, "isbn": isbn10})
				if fberr != nil {
					return scrape.Candidate{}, fberr
				}
				if fb != nil {
					book = fb
				}
			}
		}
	} else {
		book, err = h.getBookByID(ctx, n, "limit: 5, order_by: {users_count: desc}", map[string]any{"id": n})
		if err != nil {
			return scrape.Candidate{}, err
		}
	}
	if book == nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	c := book.candidate()
	if hasISBN {
		c.ProviderID = strconv.Itoa(n) + ":" + isbn
		if c.ISBN == "" {
			c.ISBN = isbn
		}
	}
	return c, nil
}
