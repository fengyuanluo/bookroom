// Package opds renders the library as an OPDS 1.2 Atom catalog (https://specs.opds.io/opds-1.2).
package opds

import (
	"bytes"
	"container/list"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/model"
)

// Media types of the two OPDS feed kinds.
const (
	Navigation  = "application/atom+xml;profile=opds-catalog;kind=navigation"
	Acquisition = "application/atom+xml;profile=opds-catalog;kind=acquisition"
	OpenSearch  = "application/opensearchdescription+xml"
	pageSize    = 25
	maxOPDSPage = 1_000_000
	// maxOPDSOffsetFallback bounds direct ?page=N jumps that miss the cursor cache; deep pages must use cursors.
	maxOPDSOffsetFallback = 10_000
)

type link struct {
	Rel    string `xml:"rel,attr,omitempty"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr,omitempty"`
	Length int64  `xml:"length,attr,omitempty"`
	Title  string `xml:"title,attr,omitempty"`
}

type person struct {
	Name string `xml:"name"`
}

type category struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

type text struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type entry struct {
	Title      string     `xml:"title"`
	ID         string     `xml:"id"`
	Updated    string     `xml:"updated"`
	Authors    []person   `xml:"author"`
	Language   string     `xml:"dc:language,omitempty"`
	Publisher  string     `xml:"dc:publisher,omitempty"`
	Issued     string     `xml:"dc:issued,omitempty"`
	Identifier string     `xml:"dc:identifier,omitempty"`
	Categories []category `xml:"category"`
	Summary    *text      `xml:"summary,omitempty"`
	Content    *text      `xml:"content,omitempty"`
	Links      []link     `xml:"link"`
}

type feed struct {
	XMLName      xml.Name `xml:"feed"`
	Xmlns        string   `xml:"xmlns,attr"`
	XmlnsDC      string   `xml:"xmlns:dc,attr"`
	XmlnsOS      string   `xml:"xmlns:opensearch,attr"`
	XmlnsOPDS    string   `xml:"xmlns:opds,attr"`
	ID           string   `xml:"id"`
	Title        string   `xml:"title"`
	Updated      string   `xml:"updated"`
	Author       person   `xml:"author"`
	TotalResults *int     `xml:"opensearch:totalResults,omitempty"`
	ItemsPerPage int      `xml:"opensearch:itemsPerPage,omitempty"`
	StartIndex   int      `xml:"opensearch:startIndex,omitempty"`
	Links        []link   `xml:"link"`
	Entries      []entry  `xml:"entry"`
}

// Feed is a rendered document and its media type.
type Feed struct {
	ContentType string
	Body        []byte
}

type pageKey struct {
	userID, feedID, sort, status, tag, q, shelf string
	page                                        int
}

type cursorEntry struct {
	key       pageKey
	cursor    string
	expiresAt time.Time
}

const (
	opdsCursorTTL      = 30 * time.Minute
	opdsCursorMaxItems = 4096
)

// Catalog builds feeds for one user against a base URL such as https://host.
type Catalog struct {
	Lib     *library.Service
	mu      sync.Mutex
	cursors map[pageKey]*list.Element
	lru     *list.List
}

func (c *Catalog) cursorKey(userID, feedID string, q BookQuery, page int) pageKey {
	shelf := ""
	if q.Shelf != nil {
		shelf = *q.Shelf
	}
	return pageKey{userID: userID, feedID: feedID, sort: q.Sort, status: q.Status, tag: q.Tag, q: q.Q, shelf: shelf, page: page}
}

func (c *Catalog) removeCursorElemLocked(el *list.Element) {
	if el == nil {
		return
	}
	ent := el.Value.(*cursorEntry)
	delete(c.cursors, ent.key)
	c.lru.Remove(el)
}

func (c *Catalog) pruneExpiredTailLocked(now time.Time) {
	if c.lru == nil {
		return
	}
	// Evict any expired entries from the tail first (most likely stale) and keep work bounded.
	for steps := 0; steps < 64; steps++ {
		back := c.lru.Back()
		if back == nil {
			return
		}
		if !now.After(back.Value.(*cursorEntry).expiresAt) {
			return
		}
		c.removeCursorElemLocked(back)
	}
}

func (c *Catalog) lookupCursor(k pageKey) string {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cursors == nil {
		return ""
	}
	el, ok := c.cursors[k]
	if !ok {
		return ""
	}
	ent := el.Value.(*cursorEntry)
	if now.After(ent.expiresAt) {
		c.removeCursorElemLocked(el)
		return ""
	}
	c.lru.MoveToFront(el)
	return ent.cursor
}

func (c *Catalog) saveCursor(k pageKey, cur string) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur == "" {
		if el, ok := c.cursors[k]; ok {
			c.removeCursorElemLocked(el)
		}
		return
	}
	if c.cursors == nil {
		c.cursors = make(map[pageKey]*list.Element)
		c.lru = list.New()
	}
	if el, ok := c.cursors[k]; ok {
		ent := el.Value.(*cursorEntry)
		ent.cursor = cur
		ent.expiresAt = now.Add(opdsCursorTTL)
		c.lru.MoveToFront(el)
		return
	}
	c.pruneExpiredTailLocked(now)
	for len(c.cursors) >= opdsCursorMaxItems {
		c.removeCursorElemLocked(c.lru.Back())
	}
	el := c.lru.PushFront(&cursorEntry{key: k, cursor: cur, expiresAt: now.Add(opdsCursorTTL)})
	c.cursors[k] = el
}

func escapeURNID(id string) string {
	parts := strings.Split(id, ":")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "urn:bookroom:" + strings.Join(parts, ":")
}

var fixedFeedEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func newFeed(base, id, title string) *feed {
	return &feed{
		Xmlns: "http://www.w3.org/2005/Atom", XmlnsDC: "http://purl.org/dc/terms/",
		XmlnsOS: "http://a9.com/-/spec/opensearch/1.1/", XmlnsOPDS: "http://opds-spec.org/2010/catalog",
		ID: escapeURNID(id), Title: title, Updated: stamp(fixedFeedEpoch), Author: person{Name: "BookRoom"},
		Links: []link{
			{Rel: "start", Href: base + "/opds", Type: Navigation, Title: "BookRoom"},
			{Rel: "search", Href: base + "/opds/opensearch.xml", Type: OpenSearch, Title: "Search"},
		},
	}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func render(f *feed, contentType string) (Feed, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", " ")
	if err := enc.Encode(f); err != nil {
		return Feed{}, err
	}
	return Feed{ContentType: contentType, Body: buf.Bytes()}, nil
}

func navEntry(id, title, href, kind, content string) entry {
	e := entry{Title: title, ID: escapeURNID(id), Updated: stamp(fixedFeedEpoch),
		Links: []link{{Rel: "subsection", Href: href, Type: kind}}}
	if content != "" {
		e.Content = &text{Type: "text", Value: content}
	}
	return e
}

// Root is the start feed.
func (c *Catalog) Root(base string) (Feed, error) {
	f := newFeed(base, "root", "BookRoom")
	f.Links = append(f.Links, link{Rel: "self", Href: base + "/opds", Type: Navigation})
	f.Entries = []entry{
		navEntry("new", "Recently added", base+"/opds/books?sort=added", Acquisition, "Newest books first"),
		navEntry("title", "All books by title", base+"/opds/books?sort=title", Acquisition, ""),
		navEntry("reading", "Currently reading", base+"/opds/books?status=reading", Acquisition, ""),
		navEntry("shelves", "Shelves", base+"/opds/shelves", Navigation, ""),
		navEntry("tags", "Tags", base+"/opds/tags", Navigation, ""),
	}
	return render(f, Navigation)
}

// BookQuery selects the books of an acquisition feed.
type BookQuery struct {
	Sort, Status, Tag, Q string
	Shelf                *string
	Page                 int
	Cursor               string
}

// Books renders one page of books; self is the feed path with its query (without page).
func (c *Catalog) Books(ctx context.Context, base, userID, title, id, self string, q BookQuery) (Feed, error) {
	f, err := c.booksFeed(ctx, base, userID, title, id, self, base+"/opds", Navigation, q)
	if err != nil {
		return Feed{}, err
	}
	return render(f, Acquisition)
}

func (c *Catalog) booksFeed(ctx context.Context, base, userID, title, id, self, up, upType string, q BookQuery) (*feed, error) {
	if q.Page < 1 {
		q.Page = 1
	}
	if q.Page > maxOPDSPage || q.Page-1 > (math.MaxInt-1)/pageSize {
		return nil, apperr.BadRequest("page is out of range")
	}
	lq := library.ListQuery{Q: q.Q, Status: q.Status, Tag: q.Tag, Shelf: q.Shelf, Sort: "added", Desc: true, Limit: pageSize}
	if q.Sort == "title" {
		lq.Sort, lq.Desc = "title", false
	}
	switch {
	case q.Cursor != "":
		if err := validateOPDSCursor(q.Cursor); err != nil {
			return nil, err
		}
		lq.Cursor = q.Cursor
	case q.Page > 1:
		if cached := c.lookupCursor(c.cursorKey(userID, id, q, q.Page)); cached != "" {
			lq.Cursor = cached
		} else {
			offset := (q.Page - 1) * pageSize
			if offset > maxOPDSOffsetFallback {
				return nil, apperr.BadRequest("page jump too deep without cursor; use cursor pagination")
			}
			lq.Cursor = cursorFor(offset)
		}
	}
	page, err := c.Lib.List(ctx, userID, lq)
	if err != nil {
		return nil, err
	}
	nextCursor := ""
	if page.NextCursor != nil && *page.NextCursor != "" {
		nextCursor = *page.NextCursor
	}
	c.saveCursor(c.cursorKey(userID, id, q, q.Page+1), nextCursor)
	if q.Page > 1 && lq.Cursor != "" {
		c.saveCursor(c.cursorKey(userID, id, q, q.Page), lq.Cursor)
	}
	var coverHashes []string
	for i := range page.Items {
		if page.Items[i].HasCover {
			coverHashes = append(coverHashes, page.Items[i].Hash)
		}
	}
	var coverMIMEs map[string]string
	if len(coverHashes) > 0 {
		coverMIMEs, err = c.Lib.CoverMIMEs(ctx, coverHashes)
		if err != nil {
			return nil, err
		}
	}
	f := newFeed(base, id, title)
	f.TotalResults, f.ItemsPerPage, f.StartIndex = new(page.Total), pageSize, (q.Page-1)*pageSize+1
	cleanSelf, supportsCursor := normalizeSelfPath(self)
	pageURL := func(n int) string { return withPage(base+cleanSelf, n) }
	selfHref := pageURL(q.Page)
	if supportsCursor && q.Cursor != "" {
		selfHref = withCursor(selfHref, q.Cursor)
	}
	last := max(1, (page.Total+pageSize-1)/pageSize)
	f.Links = append(f.Links,
		link{Rel: "self", Href: selfHref, Type: Acquisition},
		link{Rel: "first", Href: pageURL(1), Type: Acquisition},
		link{Rel: "last", Href: pageURL(last), Type: Acquisition},
		link{Rel: "up", Href: up, Type: upType},
	)
	if q.Page > 1 {
		prevPage := min(q.Page-1, last)
		prevHref := pageURL(prevPage)
		if supportsCursor && prevPage > 1 {
			if prevCur := c.lookupCursor(c.cursorKey(userID, id, q, prevPage)); prevCur != "" {
				prevHref = withCursor(prevHref, prevCur)
			}
		}
		f.Links = append(f.Links, link{Rel: "previous", Href: prevHref, Type: Acquisition})
	}
	if nextCursor != "" {
		nextHref := pageURL(q.Page + 1)
		if supportsCursor {
			nextHref = withCursor(nextHref, nextCursor)
		}
		f.Links = append(f.Links, link{Rel: "next", Href: nextHref, Type: Acquisition})
	}
	var maxUpdated time.Time
	for i := range page.Items {
		if page.Items[i].UpdatedAt.After(maxUpdated) {
			maxUpdated = page.Items[i].UpdatedAt
		}
		f.Entries = append(f.Entries, bookEntry(base, &page.Items[i], coverMIMEs[page.Items[i].Hash]))
	}
	if !maxUpdated.IsZero() {
		f.Updated = stamp(maxUpdated)
	}
	return f, nil
}

// cursorFor reuses the library's opaque cursor format for an offset fallback.
func cursorFor(offset int) string {
	return library.EncodeCursor(offset)
}

func validateOPDSCursor(cur string) error {
	b, err := base64.RawURLEncoding.DecodeString(cur)
	if err != nil {
		return apperr.BadRequest("invalid cursor")
	}
	var parsed struct {
		Offset int `json:"o"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		return apperr.BadRequest("invalid cursor")
	}
	if parsed.Offset < 0 || parsed.Offset > maxOPDSOffsetFallback {
		return apperr.BadRequest("cursor offset exceeds limit")
	}
	return nil
}

// normalizeSelfPath strips any existing page/cursor query params from self so pagination
// links never emit duplicate or stale cursor parameters, and reports whether the target
// route accepts the cursor query parameter (/opds/books does; /opds/search & /opds/shelves do not).
func normalizeSelfPath(self string) (string, bool) {
	u, err := url.Parse(self)
	if err != nil {
		return self, strings.HasPrefix(self, "/opds/books")
	}
	q := u.Query()
	q.Del("cursor")
	q.Del("page")
	u.RawQuery = q.Encode()
	return u.String(), u.Path == "/opds/books"
}

func withPage(u string, page int) string {
	if page <= 1 {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "page=" + strconv.Itoa(page)
}

func withCursor(u, cursor string) string {
	if cursor == "" {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "cursor=" + url.QueryEscape(cursor)
}

func bookEntry(base string, b *model.Book, coverType string) entry {
	entryID := escapeURNID("book:" + b.Hash)
	if b.WorkId != nil && *b.WorkId != "" {
		entryID = escapeURNID("work:" + *b.WorkId)
	}
	e := entry{
		Title: b.Title, ID: entryID, Updated: stamp(b.UpdatedAt),
		Language: deref(b.Language), Publisher: deref(b.Publisher), Issued: deref(b.Published),
	}
	for _, a := range b.Authors {
		e.Authors = append(e.Authors, person{Name: a})
	}
	if b.Isbn != nil {
		e.Identifier = "urn:isbn:" + *b.Isbn
	}
	for _, t := range b.Tags {
		e.Categories = append(e.Categories, category{Term: t, Label: t})
	}
	if b.Series != nil {
		label := *b.Series
		if b.SeriesIndex != nil {
			label += fmt.Sprintf(" #%g", *b.SeriesIndex)
		}
		e.Content = &text{Type: "text", Value: label}
	}
	if b.Description != nil {
		e.Summary = &text{Type: "text", Value: truncate(*b.Description, 2000)}
	}
	if b.Files != nil && len(*b.Files) > 0 {
		counts := make(map[model.BookFormat]int, len(*b.Files))
		for _, f := range *b.Files {
			counts[f.Format]++
		}
		for _, f := range *b.Files {
			title := string(f.Format)
			if counts[f.Format] >= 2 && f.OriginalFilename != nil && *f.OriginalFilename != "" {
				title += " — " + *f.OriginalFilename
			}
			e.Links = append(e.Links, link{
				Rel:    "http://opds-spec.org/acquisition",
				Href:   fmt.Sprintf("%s/opds/books/%s/file", base, f.Hash),
				Type:   mediaType(f.Format),
				Length: f.Size,
				Title:  title,
			})
		}
	} else {
		file := fmt.Sprintf("%s/opds/books/%s/file", base, b.Hash)
		e.Links = append(e.Links, link{
			Rel:    "http://opds-spec.org/acquisition",
			Href:   file,
			Type:   mediaType(b.Format),
			Length: b.Size,
			Title:  string(b.Format),
		})
	}
	if b.HasCover {
		cover := fmt.Sprintf("%s/opds/books/%s/cover", base, b.Hash)
		thumb := cover + "?w=320"
		if b.CoverHash != nil && *b.CoverHash != "" {
			v := url.QueryEscape(*b.CoverHash)
			cover += "?v=" + v
			thumb = cover + "&w=320"
		}
		if coverType == "" {
			coverType = "image/jpeg"
		}
		e.Links = append(e.Links,
			link{Rel: "http://opds-spec.org/image", Href: cover, Type: coverType},
			link{Rel: "http://opds-spec.org/image/thumbnail", Href: thumb, Type: coverType})
	}
	return e
}

func mediaType(f model.BookFormat) string {
	mt := library.Format(f).MIME()
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = mt[:i]
	}
	return mt
}

func truncate(s string, n int) string {
	if n <= 0 {
		return "…"
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Shelf renders a shelf level: sub-shelves as navigation entries, then the books directly on it.
func (c *Catalog) Shelf(ctx context.Context, base, userID, path string, page int) (Feed, error) {
	if page < 1 {
		page = 1
	}
	if page > maxOPDSPage || page-1 > (math.MaxInt-1)/pageSize {
		return Feed{}, apperr.BadRequest("page is out of range")
	}
	path = library.NormalizeShelf(path)
	shelves, err := c.Lib.Shelves(ctx, userID)
	if err != nil {
		return Feed{}, err
	}
	directCount := make(map[string]int, len(shelves))
	for _, s := range shelves {
		directCount[s.Path] = s.Count
	}
	shelfFeedKind := func(p string) string {
		if p != "" && directCount[p] > 0 {
			return Acquisition
		}
		return Navigation
	}
	depth, prefix := 0, ""
	if path != "" {
		depth, prefix = strings.Count(path, "/")+1, path+"/"
	}
	var subs []entry
	for _, s := range shelves {
		if s.Depth == depth && strings.HasPrefix(s.Path, prefix) {
			subs = append(subs, navEntry("shelf:"+s.Path, s.Name, base+"/opds/shelves?path="+url.QueryEscape(s.Path),
				shelfFeedKind(s.Path), fmt.Sprintf("%d books", s.TotalCount)))
		}
	}
	if path == "" {
		f := newFeed(base, "shelves", "Shelves")
		f.Links = append(f.Links, link{Rel: "self", Href: base + "/opds/shelves", Type: Navigation},
			link{Rel: "up", Href: base + "/opds", Type: Navigation})
		f.Entries = subs
		return render(f, Navigation)
	}
	up := base + "/opds/shelves"
	upType := Navigation
	if i := strings.LastIndexByte(path, '/'); i > 0 {
		parent := path[:i]
		up = base + "/opds/shelves?path=" + url.QueryEscape(parent)
		upType = shelfFeedKind(parent)
	}
	if directCount[path] == 0 {
		f := newFeed(base, "shelf:"+path, path)
		f.Links = append(f.Links,
			link{Rel: "self", Href: base + "/opds/shelves?path=" + url.QueryEscape(path), Type: Navigation},
			link{Rel: "up", Href: up, Type: upType},
		)
		if page <= 1 {
			f.Entries = subs
		}
		return render(f, Navigation)
	}
	f, err := c.booksFeed(ctx, base, userID, path, "shelf:"+path, "/opds/shelves?path="+url.QueryEscape(path), up, upType,
		BookQuery{Shelf: &path, Page: page})
	if err != nil {
		return Feed{}, err
	}
	if page <= 1 {
		f.Entries = append(subs, f.Entries...)
	}
	return render(f, Acquisition)
}

// Tags renders the tag list.
func (c *Catalog) Tags(ctx context.Context, base string) (Feed, error) {
	tags, err := c.Lib.Tags(ctx)
	if err != nil {
		return Feed{}, err
	}
	f := newFeed(base, "tags", "Tags")
	f.Links = append(f.Links, link{Rel: "self", Href: base + "/opds/tags", Type: Navigation},
		link{Rel: "up", Href: base + "/opds", Type: Navigation})
	for _, t := range tags {
		f.Entries = append(f.Entries, navEntry("tag:"+t.Name, t.Name, base+"/opds/books?tag="+url.QueryEscape(t.Name),
			Acquisition, fmt.Sprintf("%d books", t.Count)))
	}
	return render(f, Navigation)
}

// OpenSearchDescription is the search template document.
func OpenSearchDescription(base string) Feed {
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<OpenSearchDescription xmlns="http://a9.com/-/spec/opensearch/1.1/">
 <ShortName>BookRoom</ShortName>
 <Description>Search the BookRoom library</Description>
 <InputEncoding>UTF-8</InputEncoding>
 <OutputEncoding>UTF-8</OutputEncoding>
 <Url type="%s" template="%s/opds/search?q={searchTerms}"/>
</OpenSearchDescription>
`, Acquisition, xmlEscape(base))
	return Feed{ContentType: OpenSearch, Body: []byte(body)}
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
