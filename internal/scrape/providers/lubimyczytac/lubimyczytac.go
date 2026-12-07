// Package lubimyczytac implements the opt-in Lubimyczytac.pl HTML scraper metadata provider.
package lubimyczytac

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"bookroom/internal/api"
	"bookroom/internal/library"
	"bookroom/internal/scrape"
)

const defaultBase = "https://lubimyczytac.pl"

var (
	bookIDRe      = regexp.MustCompile(`/ksiazka/(\d+)(?:/([^/?#]+))?`)
	seriesIndexRe = regexp.MustCompile(`^(.*?)\s*\((?:tom|część|cz\.|vol\.|#)?\s*(\d+(?:[.,]\d+)?)\s*\)$`)
	digitsRe      = regexp.MustCompile(`\b(\d{1,5})\b`)
)

var descriptor = scrape.Descriptor{
	ID:               "lubimyczytac",
	Name:             "Lubimyczytać.pl (scraping, opt-in)",
	Description:      "Polish book database HTML scraper (opt-in only; fragile to markup changes)",
	WorkType:         api.WorkTypePublished,
	WorkTypes:        []api.WorkType{api.WorkTypePublished},
	Languages:        []string{"pl"},
	DefaultPriority:  910,
	DefaultEnabled:   false,
	DefaultRateLimit: 1,
	RequiresAuth:     false,
	RiskLevel:        scrape.RiskScraping,
	Capabilities: scrape.ProviderCapabilities{
		ISBN:        true,
		TitleAuthor: true,
		Cover:       true,
		Series:      true,
	},
	SourceProject: "BookLore / Calibre-Web / BookOrbit",
	DocsURL:       "https://lubimyczytac.pl/",
	SampleQuery: scrape.Query{
		Title:  "Solaris",
		Author: "Stanisław Lem",
	},
}

func init() {
	scrape.Register(descriptor, func(rc scrape.RuntimeConfig) (scrape.Provider, error) {
		enabled := rc.ResolveEnabled("BOOKROOM_LUBIMYCZYTAC_ENABLED", descriptor.DefaultEnabled)
		p := New(enabled)
		if rc.RateLimit > 0 {
			p.c.SetRateLimit(rc.RateLimit)
		}
		if rc.BaseURL != "" {
			p.Base = strings.TrimRight(rc.BaseURL, "/")
		}
		return p, nil
	})
}

// Provider scrapes lubimyczytac.pl.
type Provider struct {
	On   bool
	Base string
	c    *scrape.HTTPClient
}

// New constructs a Lubimyczytac provider.
func New(enabled bool) *Provider {
	return &Provider{
		On:   enabled,
		Base: defaultBase,
		c: scrape.NewHTTPClient(
			descriptor.ID,
			descriptor.DefaultRateLimit,
			"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36",
		),
	}
}

func (p *Provider) ID() string                    { return descriptor.ID }
func (p *Provider) Name() string                  { return descriptor.Name }
func (p *Provider) WorkType() api.WorkType        { return descriptor.WorkType }
func (p *Provider) Descriptor() scrape.Descriptor { return descriptor }
func (p *Provider) ResetPause()                   { p.c.ResetPause() }

func (p *Provider) Enabled() (bool, string) {
	if !p.On {
		return false, "scraping; enable with BOOKROOM_LUBIMYCZYTAC_ENABLED at your own risk"
	}
	return true, ""
}

func (p *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	term := q.ISBN
	if term == "" {
		term = strings.TrimSpace(q.Title + " " + q.Author)
	}
	if term == "" {
		return nil, nil
	}
	u := p.Base + "/szukaj/ksiazki?phrase=" + url.QueryEscape(term)
	doc, err := p.c.GetHTML(ctx, u, http.Header{"Referer": {p.Base + "/"}})
	if err != nil {
		return nil, err
	}
	return parseSearchDoc(doc, p.Base), nil
}

func (p *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	path, canonID, ok := safeBookPath(id)
	if !ok {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	doc, err := p.c.GetHTML(ctx, p.Base+path, http.Header{"Referer": {p.Base + "/"}})
	if err != nil {
		return scrape.Candidate{}, err
	}
	c := parseDetailDoc(doc, canonID, p.Base)
	if c.Title == "" {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	return c, nil
}

func safeBookPath(id string) (path, canonID string, ok bool) {
	var numPart, slugPart string
	if m := bookIDRe.FindStringSubmatch(id); len(m) >= 2 {
		// Reject unexpected prefix/suffix garbage around /ksiazka/<id> (e.g. "../../foo?/ksiazka/1").
		if !strings.HasPrefix(id, "/ksiazka/") && !strings.HasPrefix(id, "http://") && !strings.HasPrefix(id, "https://") {
			return "", "", false
		}
		if strings.ContainsAny(id, "?#") {
			return "", "", false
		}
		numPart = m[1]
		if len(m) >= 3 {
			slugPart = m[2]
		}
	} else {
		var hasSlug bool
		numPart, slugPart, hasSlug = strings.Cut(strings.TrimPrefix(id, "/"), "/")
		if hasSlug && slugPart == "" {
			return "", "", false
		}
	}
	n, err := strconv.Atoi(numPart)
	if err != nil || n <= 0 || numPart != strconv.Itoa(n) {
		return "", "", false
	}
	if _, err := scrape.SafePathSegment(numPart); err != nil {
		return "", "", false
	}
	if slugPart == "" {
		return "/ksiazka/" + numPart, numPart, true
	}
	safeSlug, err := scrape.SafePathSegment(slugPart)
	if err != nil {
		return "", "", false
	}
	return "/ksiazka/" + numPart + "/" + safeSlug, numPart + "/" + safeSlug, true
}

func parseSearchDoc(doc *goquery.Document, base string) []scrape.Candidate {
	var out []scrape.Candidate
	seen := map[string]struct{}{}

	// Modern lubimyczytac.pl layout (.book-card)
	doc.Find(".book-card").Each(func(_ int, s *goquery.Selection) {
		link := s.Find("a.book-card__title").First()
		href, _ := link.Attr("href")
		id, fullURL := extractBookID(href, base)
		title := strings.TrimSpace(link.Text())
		if id == "" || title == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		c := scrape.Candidate{
			Provider:   descriptor.ID,
			ProviderID: id,
			SourceURL:  fullURL,
			CoverURL:   strings.TrimSpace(s.Find("img.book-card__cover-image").AttrOr("src", "")),
		}
		c.Title = title
		c.WorkType = api.WorkTypePublished
		s.Find(".book-card__author a").Each(func(_ int, a *goquery.Selection) {
			if name := strings.TrimSpace(a.Text()); name != "" {
				c.Authors = append(c.Authors, name)
			}
		})
		out = append(out, c)
	})

	if len(out) > 0 {
		return out
	}

	// Legacy layout fallback (.authorAllBooks__single)
	doc.Find(".authorAllBooks__single").Each(func(_ int, s *goquery.Selection) {
		link := s.Find("a.authorAllBooks__singleTextTitle").First()
		href, _ := link.Attr("href")
		id, fullURL := extractBookID(href, base)
		title := strings.TrimSpace(link.Text())
		if id == "" || title == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		c := scrape.Candidate{
			Provider:   descriptor.ID,
			ProviderID: id,
			SourceURL:  fullURL,
			CoverURL:   strings.TrimSpace(s.Find("img").AttrOr("src", "")),
		}
		c.Title = title
		c.WorkType = api.WorkTypePublished
		s.Find(".authorAllBooks__singleTextAuthor a").Each(func(_ int, a *goquery.Selection) {
			if name := strings.TrimSpace(a.Text()); name != "" {
				c.Authors = append(c.Authors, name)
			}
		})
		out = append(out, c)
	})
	return out
}

func parseDetailDoc(doc *goquery.Document, id, base string) scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: id,
		SourceURL:  base + "/ksiazka/" + id,
	}
	c.WorkType = api.WorkTypePublished
	c.Title = strings.TrimSpace(doc.Find("h1.book__title").First().Text())
	c.CoverURL = strings.TrimSpace(doc.Find(`meta[property="og:image"]`).AttrOr("content", ""))

	doc.Find("span.author a, a.link-name").Each(func(_ int, a *goquery.Selection) {
		if name := strings.TrimSpace(a.Text()); name != "" {
			for _, existing := range c.Authors {
				if existing == name {
					return
				}
			}
			c.Authors = append(c.Authors, name)
		}
	})
	if len(c.Authors) == 0 {
		if metaAuthor := strings.TrimSpace(doc.Find(`meta[property="books:author"]`).AttrOr("content", "")); metaAuthor != "" {
			c.Authors = []string{metaAuthor}
		}
	}

	c.Publisher = strings.TrimSpace(doc.Find(`span.book__txt a[href*="/wydawnictwo/"]`).First().Text())
	if rawISBN := strings.TrimSpace(doc.Find(`meta[property="books:isbn"]`).AttrOr("content", "")); rawISBN != "" {
		if n, ok := library.NormalizeISBN(rawISBN); ok {
			c.ISBN = n
		}
	}

	tagSeen := map[string]struct{}{}
	doc.Find("dl dt").Each(func(_ int, dt *goquery.Selection) {
		key := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(dt.Text(), ":")))
		dd := dt.NextFiltered("dd")
		if dd.Length() == 0 {
			return
		}
		val := strings.Join(strings.Fields(dd.Text()), " ")
		switch {
		case strings.Contains(key, "wydawnictwo"):
			if c.Publisher == "" {
				c.Publisher = val
			}
		case strings.Contains(key, "data wydania"):
			if c.Published == "" {
				c.Published = val
			}
		case strings.Contains(key, "liczba stron"):
			if c.PageCount == nil {
				if m := digitsRe.FindStringSubmatch(val); len(m) == 2 {
					if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
						c.PageCount = &n
					}
				}
			}
		case strings.Contains(key, "język") || strings.Contains(key, "jezyk"):
			if c.Language == "" {
				c.Language = scrape.NormalizeLang(val)
			}
		case strings.Contains(key, "isbn"):
			if c.ISBN == "" {
				if n, ok := library.NormalizeISBN(val); ok {
					c.ISBN = n
				}
			}
		case strings.Contains(key, "cykl"):
			if c.Series == "" && val != "" {
				c.Series, c.SeriesIndex = parseSeries(val)
			}
		case strings.Contains(key, "kategoria"):
			for _, part := range strings.Split(val, ",") {
				if t := strings.TrimSpace(part); t != "" {
					if _, ok := tagSeen[t]; !ok {
						tagSeen[t] = struct{}{}
						c.Tags = append(c.Tags, t)
					}
				}
			}
		}
	})

	if desc := doc.Find("#book-description").First().Text(); desc != "" {
		c.Description = strings.Join(strings.Fields(desc), " ")
	}
	return c
}

func extractBookID(href, base string) (string, string) {
	m := bookIDRe.FindStringSubmatch(href)
	if len(m) < 2 {
		return "", ""
	}
	id := m[1]
	if len(m) >= 3 && m[2] != "" {
		id += "/" + m[2]
	}
	fullURL := href
	if strings.HasPrefix(href, "/") {
		fullURL = base + href
	}
	return id, fullURL
}

func parseSeries(raw string) (string, *float64) {
	raw = strings.TrimSpace(raw)
	if m := seriesIndexRe.FindStringSubmatch(raw); len(m) == 3 {
		name := strings.TrimSpace(m[1])
		numStr := strings.ReplaceAll(m[2], ",", ".")
		if idx, err := strconv.ParseFloat(numStr, 64); err == nil {
			return name, &idx
		}
		return name, nil
	}
	return raw, nil
}
