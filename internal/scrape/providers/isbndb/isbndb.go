// Package isbndb implements the ISBNdb API v2 metadata provider.
package isbndb

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

const defaultBase = "https://api2.isbndb.com"

var descriptor = scrape.Descriptor{
	ID:               "isbndb",
	Name:             "ISBNdb",
	Description:      "ISBNdb API v2 comprehensive commercial book metadata and ISBN database",
	WorkType:         model.WorkTypePublished,
	WorkTypes:        []model.WorkType{model.WorkTypePublished},
	Languages:        []string{"global", "en"},
	DefaultPriority:  60,
	DefaultEnabled:   true,
	DefaultRateLimit: 1,
	RequiresAuth:     true,
	AuthEnvVars:      []string{"BOOKROOM_ISBNDB_KEY"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
	},
	SourceProject: "BookRoom research / ISBNdb API v2",
	DocsURL:       "https://isbndb.com/apidocs/v2",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "apiKey",
			Label:       "API Key",
			Type:        "string",
			Description: "ISBNdb REST API key (BOOKROOM_ISBNDB_KEY)",
			Secret:      true,
			EnvVar:      "BOOKROOM_ISBNDB_KEY",
		},
	},
	SampleQuery: scrape.Query{
		ISBN:   "9780765382030",
		Title:  "The Three-Body Problem",
		Author: "Liu Cixin",
	},
}

func init() {
	scrape.RegisterConfigured(descriptor, func(rc scrape.RuntimeConfig) (*Provider, error) {
		return New(rc.GetEnv("BOOKROOM_ISBNDB_KEY")), nil
	})
}

// Provider queries the ISBNdb API v2.
type Provider struct {
	scrape.BaseProvider
	Key string
	c   *scrape.HTTPClient

	// Short-TTL ISBN cache: Search(isbn) is implemented via Get, and the
	// caller then Gets again; without this each fill paid two upstream
	// calls (F-37).
	mu    sync.Mutex
	cache map[string]isbndbCacheEntry
}

type isbndbCacheEntry struct {
	cand    scrape.Candidate
	expires time.Time
}

// New constructs an ISBNdb provider with the given API key.
func New(key string) *Provider {
	key = strings.TrimSpace(key)
	p := &Provider{Key: key}
	p.BaseProvider, p.c = scrape.NewBase(descriptor, true, defaultBase, "", key)
	return p
}

func (p *Provider) Enabled() (bool, string) {
	if p.Key == "" {
		return false, "set BOOKROOM_ISBNDB_KEY"
	}
	return true, ""
}

type isbndbBook struct {
	Title         string   `json:"title"`
	TitleLong     string   `json:"title_long"`
	ISBN          string   `json:"isbn"`
	ISBN13        string   `json:"isbn13"`
	Authors       []string `json:"authors"`
	Publisher     string   `json:"publisher"`
	DatePublished string   `json:"date_published"`
	Pages         int      `json:"pages"`
	Language      string   `json:"language"`
	Synopsis      string   `json:"synopsis"`
	Overview      string   `json:"overview"`
	Subjects      []string `json:"subjects"`
	Image         string   `json:"image"`
}

func (p *Provider) getJSON(ctx context.Context, rawURL string, dst any) error {
	hdr := http.Header{}
	if p.Key != "" {
		hdr.Set("Authorization", p.Key)
	}
	err := p.c.GetJSON(ctx, rawURL, hdr, dst)
	if err == nil {
		return nil
	}
	var abe *scrape.AntiBotError
	if errors.As(err, &abe) && abe.StatusCode == http.StatusForbidden {
		return &scrape.AuthError{
			Provider:   descriptor.ID,
			StatusCode: http.StatusForbidden,
			Message:    abe.Reason,
			Err:        abe,
		}
	}
	return err
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if isbn := strings.TrimSpace(q.ISBN); isbn != "" {
		c, err := p.Get(ctx, isbn)
		if err != nil {
			if errors.Is(err, scrape.ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		return []scrape.Candidate{c}, nil
	}
	term := strings.TrimSpace(strings.TrimSpace(q.Title) + " " + strings.TrimSpace(q.Author))
	if term == "" {
		return nil, nil
	}
	var res struct {
		Total int          `json:"total"`
		Books []isbndbBook `json:"books"`
	}
	u := p.Base + "/books/" + url.PathEscape(term) + "?page=1&pageSize=10"
	if err := p.getJSON(ctx, u, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Books))
	for _, b := range res.Books {
		out = append(out, toCandidate(b))
	}
	return out, nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(strings.TrimPrefix(id, "isbn:"))
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	p.mu.Lock()
	if ent, ok := p.cache[safeID]; ok && time.Now().Before(ent.expires) {
		p.mu.Unlock()
		return ent.cand, nil
	}
	p.mu.Unlock()
	var res struct {
		Book *isbndbBook `json:"book"`
	}
	if err := p.getJSON(ctx, p.Base+"/book/"+safeID, &res); err != nil {
		return scrape.Candidate{}, err
	}
	if res.Book == nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	cand := toCandidate(*res.Book)
	p.mu.Lock()
	if p.cache == nil || len(p.cache) >= 128 {
		p.cache = map[string]isbndbCacheEntry{}
	}
	p.cache[safeID] = isbndbCacheEntry{cand: cand, expires: time.Now().Add(time.Minute)}
	p.mu.Unlock()
	return cand, nil
}

func toCandidate(b isbndbBook) scrape.Candidate {
	isbn := b.ISBN13
	if isbn == "" {
		isbn = b.ISBN
	}
	if n, ok := model.NormalizeISBN(isbn); ok {
		isbn = n
	}
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: isbn,
		CoverURL:   strings.TrimSpace(b.Image),
	}
	if isbn != "" {
		c.SourceURL = "https://isbndb.com/book/" + isbn
	}
	c.WorkType = model.WorkTypePublished
	c.Title = strings.TrimSpace(b.TitleLong)
	if c.Title == "" {
		c.Title = strings.TrimSpace(b.Title)
	}
	for _, a := range b.Authors {
		if t := strings.TrimSpace(a); t != "" {
			c.Authors = append(c.Authors, t)
		}
	}
	c.Publisher = strings.TrimSpace(b.Publisher)
	c.Published = strings.TrimSpace(b.DatePublished)
	c.ISBN = isbn
	c.Language = strings.TrimSpace(b.Language)
	if b.Pages > 0 {
		c.PageCount = new(b.Pages)
	}
	desc := b.Synopsis
	if desc == "" {
		desc = b.Overview
	}
	if desc != "" {
		c.Description = model.StripHTML(desc)
	}
	if len(b.Subjects) > 10 {
		c.Tags = b.Subjects[:10]
	} else {
		c.Tags = b.Subjects
	}
	return c
}
