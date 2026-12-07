// Package openlibrary implements the Open Library metadata provider.
package openlibrary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const (
	defaultBase   = "https://openlibrary.org"
	defaultCovers = "https://covers.openlibrary.org"
)

var descriptor = scrape.Descriptor{
	ID:               "openlibrary",
	Name:             "Open Library",
	Description:      "Internet Archive Open Library works, editions, and covers",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"en", "zh", "fr", "de", "es", "ja"},
	DefaultPriority:  20,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "Open Library",
	DocsURL:       "https://openlibrary.org/developers/api",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "contact",
			Label:       "Contact Email",
			Type:        "string",
			Description: "Optional contact email included in User-Agent to raise rate limit from 1 to 3 req/s",
			Secret:      false,
			EnvVar:      "BOOKROOM_OPENLIBRARY_CONTACT",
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
		enabled := rc.ResolveEnabled("BOOKROOM_OPENLIBRARY_ENABLED", descriptor.DefaultEnabled)
		contact := rc.Setting("contact", "BOOKROOM_OPENLIBRARY_CONTACT", "")
		p := New(enabled, contact)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider queries openlibrary.org (1 req/s, 3 req/s with a contact address in the User-Agent).
type Provider struct {
	On     bool
	Base   string
	Covers string
	c      *scrape.HTTPClient
}

// New constructs an Open Library provider.
func New(enabled bool, contact string) *Provider {
	ua, perSecond := "", 1.0
	if contact != "" {
		ua, perSecond = "BookRoom ("+contact+")", 3
	}
	return &Provider{
		On:     enabled,
		Base:   defaultBase,
		Covers: defaultCovers,
		c:      scrape.NewHTTPClient(descriptor.ID, perSecond, ua),
	}
}

func (o *Provider) ID() string                    { return descriptor.ID }
func (o *Provider) Name() string                  { return descriptor.Name }
func (o *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (o *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (o *Provider) ResetPause()                   { o.c.ResetPause() }

// SetHTTPClient overrides the underlying HTTP client (intended for httptest tests).
func (o *Provider) SetHTTPClient(hc *http.Client) { o.c.SetHTTPClient(hc) }

func (o *Provider) Enabled() (bool, string) {
	if !o.On {
		return false, "disabled by BOOKROOM_OPENLIBRARY_ENABLED"
	}
	return true, ""
}

func coverByID(coversBase string, id int) string {
	return fmt.Sprintf("%s/b/id/%d-L.jpg?default=false", strings.TrimRight(coversBase, "/"), id)
}

func (o *Provider) coverWithDefaultFalse(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if !strings.Contains(raw, "default=") {
			if strings.Contains(raw, "?") {
				return raw + "&default=false"
			}
			return raw + "?default=false"
		}
		return raw
	}
	host := strings.ToLower(u.Hostname())
	coversHost := ""
	if cu, cerr := url.Parse(o.Covers); cerr == nil {
		coversHost = strings.ToLower(cu.Hostname())
	}
	if host == "covers.openlibrary.org" || (coversHost != "" && host == coversHost) {
		q := u.Query()
		if q.Get("default") == "" {
			q.Set("default", "false")
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}

type olDoc struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	AuthorName  []string `json:"author_name"`
	ISBN        []string `json:"isbn"`
	CoverI      int      `json:"cover_i"`
	FirstPub    int      `json:"first_publish_year"`
	Publisher   []string `json:"publisher"`
	Language    []string `json:"language"`
	Subject     []string `json:"subject"`
	PagesMedian int      `json:"number_of_pages_median"`
}

const olFields = "key,title,author_name,isbn,cover_i,first_publish_year,publisher,language,subject,number_of_pages_median"

func (o *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	params := url.Values{"fields": {olFields}, "limit": {"5"}}
	if q.ISBN != "" {
		params.Set("isbn", q.ISBN)
	} else {
		params.Set("title", q.Title)
		if q.Author != "" {
			params.Set("author", q.Author)
		}
	}
	var res struct {
		Docs []olDoc `json:"docs"`
	}
	if err := o.c.GetJSON(ctx, o.Base+"/search.json?"+params.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Docs))
	for _, d := range res.Docs {
		c := scrape.Candidate{Provider: descriptor.ID, ProviderID: strings.TrimPrefix(d.Key, "/works/"), SourceURL: o.Base + d.Key}
		c.Title, c.Authors, c.WorkType = d.Title, d.AuthorName, api.WorkTypePublished
		if q.ISBN != "" {
			// Search returns works carrying dozens of ISBNs; pin the edition that was asked for.
			for _, i := range d.ISBN {
				if n, ok := library.NormalizeISBN(i); ok && n == q.ISBN {
					c.ISBN, c.ProviderID = n, "isbn:"+n
					break
				}
			}
		} else if len(d.ISBN) == 1 {
			if n, ok := library.NormalizeISBN(d.ISBN[0]); ok {
				c.ISBN = n
			}
		}
		// Avoid cross-edition pollution when search.json aggregates multiple publishers/languages.
		if len(d.Publisher) == 1 {
			c.Publisher = strings.TrimSpace(d.Publisher[0])
		}
		if d.FirstPub > 0 {
			c.Published = strconv.Itoa(d.FirstPub)
		}
		if len(d.Language) == 1 {
			c.Language = scrape.NormalizeLang(d.Language[0])
		}
		c.Tags = first(d.Subject, 10)
		if d.PagesMedian > 0 {
			c.PageCount = new(d.PagesMedian)
		}
		if d.CoverI > 0 {
			c.CoverURL = coverByID(o.Covers, d.CoverI)
		}
		out = append(out, c)
	}
	return out, nil
}

type olText struct{ Value string }

func (t *olText) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		t.Value = s
		return nil
	}
	var o struct {
		Value string `json:"value"`
	}
	err := json.Unmarshal(b, &o)
	t.Value = o.Value
	return err
}

type olLangRef struct {
	Key string `json:"key"`
}

type olWorkAuthor struct {
	Author struct {
		Key string `json:"key"`
	} `json:"author"`
	Type struct {
		Key string `json:"key"`
	} `json:"type"`
	Role string `json:"role"`
}

type olWork struct {
	Key         string         `json:"key"`
	Title       string         `json:"title"`
	Description olText         `json:"description"`
	Subjects    []string       `json:"subjects"`
	Covers      []int          `json:"covers"`
	Authors     []olWorkAuthor `json:"authors"`
}

type olEdition struct {
	Title       string      `json:"title"`
	Subtitle    string      `json:"subtitle"`
	Description olText      `json:"description"`
	Publishers  []string    `json:"publishers"`
	PublishDate string      `json:"publish_date"`
	Pages       int         `json:"number_of_pages"`
	Covers      []int       `json:"covers"`
	ISBN13      []string    `json:"isbn_13"`
	ISBN10      []string    `json:"isbn_10"`
	Languages   []olLangRef `json:"languages"`
	Works       []struct {
		Key string `json:"key"`
	} `json:"works"`
}

type olBookData struct {
	URL           string `json:"url"`
	Title         string `json:"title"`
	Subtitle      string `json:"subtitle"`
	NumberOfPages int    `json:"number_of_pages"`
	PublishDate   string `json:"publish_date"`
	Authors       []struct {
		Name string `json:"name"`
	} `json:"authors"`
	Publishers []struct {
		Name string `json:"name"`
	} `json:"publishers"`
	Subjects []struct {
		Name string `json:"name"`
	} `json:"subjects"`
	Cover struct {
		Small  string `json:"small"`
		Medium string `json:"medium"`
		Large  string `json:"large"`
	} `json:"cover"`
	Notes olText `json:"notes"`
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

func isSecondaryAuthorRole(a olWorkAuthor) bool {
	combined := strings.ToLower(strings.TrimSpace(a.Role + " " + a.Type.Key))
	if combined == "" {
		return false
	}
	for _, nonAuthor := range []string{
		"translator", "illustrator", "narrator", "editor",
		"foreword", "afterword", "introduction", "cover",
		"adapter", "compiler",
	} {
		if strings.Contains(combined, nonAuthor) {
			return true
		}
	}
	return false
}

func filterWorkAuthorKeys(authors []olWorkAuthor) []string {
	var primary, all []string
	for _, a := range authors {
		if a.Author.Key == "" {
			continue
		}
		if !slices.Contains(all, a.Author.Key) {
			all = append(all, a.Author.Key)
		}
		if !isSecondaryAuthorRole(a) && !slices.Contains(primary, a.Author.Key) {
			primary = append(primary, a.Author.Key)
		}
	}
	if len(primary) > 0 {
		return first(primary, 3)
	}
	return first(all, 3)
}

func (o *Provider) applyEdition(c *scrape.Candidate, ed *olEdition) {
	if c.Title == "" && ed.Title != "" {
		c.Title = mergeTitleSubtitle(ed.Title, ed.Subtitle)
	}
	if c.Description == "" && ed.Description.Value != "" {
		c.Description = library.StripHTML(ed.Description.Value)
	}
	if c.Publisher == "" && len(ed.Publishers) > 0 {
		c.Publisher = strings.TrimSpace(ed.Publishers[0])
	}
	if c.Published == "" && ed.PublishDate != "" {
		c.Published = ed.PublishDate
	}
	if c.PageCount == nil && ed.Pages > 0 {
		c.PageCount = new(ed.Pages)
	}
	if c.Language == "" {
		for _, l := range ed.Languages {
			if norm := scrape.NormalizeLang(l.Key); norm != "" {
				c.Language = norm
				break
			}
		}
	}
	if c.ISBN == "" {
		for _, raw := range ed.ISBN13 {
			if n, ok := library.NormalizeISBN(raw); ok {
				c.ISBN = n
				break
			}
		}
	}
	if c.ISBN == "" {
		for _, raw := range ed.ISBN10 {
			if n, ok := library.NormalizeISBN(raw); ok {
				c.ISBN = n
				break
			}
		}
	}
	if c.CoverURL == "" {
		for _, cid := range ed.Covers {
			if cid > 0 {
				c.CoverURL = coverByID(o.Covers, cid)
				break
			}
		}
	}
}

func editionScore(ed olEdition) int {
	score := 0
	for _, raw := range ed.ISBN13 {
		if _, ok := library.NormalizeISBN(raw); ok {
			score += 4
			break
		}
	}
	if score == 0 {
		for _, raw := range ed.ISBN10 {
			if _, ok := library.NormalizeISBN(raw); ok {
				score += 3
				break
			}
		}
	}
	if len(ed.Publishers) > 0 && strings.TrimSpace(ed.Publishers[0]) != "" {
		score += 2
	}
	if len(ed.Languages) > 0 && scrape.NormalizeLang(ed.Languages[0].Key) != "" {
		score += 2
	}
	if ed.PublishDate != "" {
		score++
	}
	if ed.Pages > 0 {
		score++
	}
	if len(ed.Covers) > 0 && ed.Covers[0] > 0 {
		score++
	}
	return score
}

func (o *Provider) applyBookData(c *scrape.Candidate, d olBookData) {
	if c.Title == "" && d.Title != "" {
		c.Title = mergeTitleSubtitle(d.Title, d.Subtitle)
	}
	if c.SourceURL == "" && d.URL != "" {
		c.SourceURL = d.URL
	}
	if len(c.Authors) == 0 {
		for _, a := range d.Authors {
			if name := strings.TrimSpace(a.Name); name != "" && !slices.Contains(c.Authors, name) {
				c.Authors = append(c.Authors, name)
			}
		}
	}
	if c.Publisher == "" && len(d.Publishers) > 0 {
		c.Publisher = strings.TrimSpace(d.Publishers[0].Name)
	}
	if c.Published == "" && d.PublishDate != "" {
		c.Published = d.PublishDate
	}
	if c.PageCount == nil && d.NumberOfPages > 0 {
		c.PageCount = new(d.NumberOfPages)
	}
	if len(c.Tags) == 0 && len(d.Subjects) > 0 {
		for _, s := range d.Subjects {
			if name := strings.TrimSpace(s.Name); name != "" && !slices.Contains(c.Tags, name) {
				c.Tags = append(c.Tags, name)
				if len(c.Tags) == 10 {
					break
				}
			}
		}
	}
	if c.CoverURL == "" {
		for _, u := range []string{d.Cover.Large, d.Cover.Medium, d.Cover.Small} {
			if u != "" {
				c.CoverURL = o.coverWithDefaultFalse(u)
				break
			}
		}
	}
	if c.Description == "" && d.Notes.Value != "" {
		c.Description = library.StripHTML(d.Notes.Value)
	}
}

func (o *Provider) fetchWork(ctx context.Context, workID string, c *scrape.Candidate) error {
	safeWorkID, err := scrape.SafePathSegment(workID)
	if err != nil {
		return scrape.ErrNotFound
	}
	var w olWork
	if err := o.c.GetJSON(ctx, o.Base+"/works/"+safeWorkID+".json", nil, &w); err != nil {
		return err
	}
	if c.SourceURL == "" {
		c.SourceURL = o.Base + "/works/" + safeWorkID
	}
	if c.Title == "" {
		c.Title = w.Title
	}
	if c.Description == "" && w.Description.Value != "" {
		c.Description = library.StripHTML(w.Description.Value)
	}
	if len(c.Tags) == 0 && len(w.Subjects) > 0 {
		c.Tags = first(w.Subjects, 10)
	}
	if c.CoverURL == "" {
		for _, cid := range w.Covers {
			if cid > 0 {
				c.CoverURL = coverByID(o.Covers, cid)
				break
			}
		}
	}
	if len(c.Authors) == 0 {
		for _, key := range filterWorkAuthorKeys(w.Authors) {
			authorID, ok := strings.CutPrefix(key, "/authors/")
			if !ok {
				continue
			}
			safeAuthorID, err := scrape.SafePathSegment(authorID)
			if err != nil {
				continue
			}
			var author struct {
				Name string `json:"name"`
			}
			if err := o.c.GetJSON(ctx, o.Base+"/authors/"+safeAuthorID+".json", nil, &author); err == nil && author.Name != "" {
				c.Authors = append(c.Authors, author.Name)
			}
		}
	}
	return nil
}

// Get accepts a work id (OL123W) or "isbn:<isbn13>" for a specific edition.
func (o *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	c := scrape.Candidate{Provider: descriptor.ID, ProviderID: id}
	c.WorkType = api.WorkTypePublished
	if rawISBN, ok := strings.CutPrefix(id, "isbn:"); ok {
		isbn, ok := library.NormalizeISBN(strings.TrimSpace(rawISBN))
		if !ok {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		safeISBN, err := scrape.SafePathSegment(isbn)
		if err != nil {
			return scrape.Candidate{}, scrape.ErrNotFound
		}
		c.ISBN = isbn
		c.ProviderID = "isbn:" + isbn
		hasBookData := false
		var bookMap map[string]olBookData
		bibKey := "ISBN:" + isbn
		apiURL := fmt.Sprintf("%s/api/books?bibkeys=%s&format=json&jscmd=data", o.Base, url.QueryEscape(bibKey))
		if err := o.c.GetJSON(ctx, apiURL, nil, &bookMap); err != nil {
			if !errors.Is(err, scrape.ErrNotFound) {
				return c, err
			}
		} else if bd, exists := bookMap[bibKey]; exists {
			hasBookData = true
			o.applyBookData(&c, bd)
		}

		needEdition := !hasBookData || c.Language == "" || c.Description == "" || len(c.Authors) == 0 || c.Title == ""
		if !needEdition {
			if c.SourceURL == "" {
				c.SourceURL = o.Base + "/isbn/" + safeISBN
			}
			return c, nil
		}

		var ed olEdition
		err = o.c.GetJSON(ctx, o.Base+"/isbn/"+safeISBN+".json", nil, &ed)
		if err != nil {
			if hasBookData && errors.Is(err, scrape.ErrNotFound) {
				if c.SourceURL == "" {
					c.SourceURL = o.Base + "/isbn/" + safeISBN
				}
				return c, nil
			}
			return c, err
		}
		o.applyEdition(&c, &ed)

		if len(ed.Works) > 0 && (c.Description == "" || len(c.Tags) == 0 || len(c.Authors) == 0 || c.CoverURL == "" || c.Title == "") {
			workID := strings.TrimPrefix(ed.Works[0].Key, "/works/")
			if err := o.fetchWork(ctx, workID, &c); err != nil {
				if !hasBookData || !errors.Is(err, scrape.ErrNotFound) {
					return c, err
				}
			}
		}
		if c.SourceURL == "" {
			c.SourceURL = o.Base + "/isbn/" + safeISBN
		}
		return c, nil
	}

	workID := strings.TrimSpace(strings.TrimPrefix(id, "/works/"))
	safeWorkID, err := scrape.SafePathSegment(workID)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	if err := o.fetchWork(ctx, safeWorkID, &c); err != nil {
		return c, err
	}
	var eds struct {
		Entries []olEdition `json:"entries"`
	}
	edURL := fmt.Sprintf("%s/works/%s/editions.json?limit=5", o.Base, safeWorkID)
	if err := o.c.GetJSON(ctx, edURL, nil, &eds); err != nil {
		var pe *scrape.PauseError
		if errors.As(err, &pe) {
			return c, err
		}
		return c, nil
	}
	bestIdx := -1
	bestScore := -1
	for i := range eds.Entries {
		if sc := editionScore(eds.Entries[i]); sc > bestScore {
			bestScore = sc
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		o.applyEdition(&c, &eds.Entries[bestIdx])
	}
	return c, nil
}

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
