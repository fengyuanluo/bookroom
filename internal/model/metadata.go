// Package model defines pure, transport-agnostic domain models and text utilities
// shared across BookRoom's domain, service, and metadata provider packages.
// It must not depend on HTTP frameworks, OpenAPI generators, or storage engines.
package model

import (
	"html"
	"regexp"
	"slices"
	"strings"
)

// WorkType classifies the publication nature of a book or work.
type WorkType string

// Canonical WorkType constants.
const (
	WorkTypeUnknown   WorkType = "unknown"
	WorkTypePublished WorkType = "published"
	WorkTypeWebnovel  WorkType = "webnovel"
	WorkTypeComic     WorkType = "comic"
	WorkTypeDocument  WorkType = "document"
	WorkTypeAudiobook WorkType = "audiobook"
)

// IsValidWorkType reports whether raw matches a supported WorkType enum value.
func IsValidWorkType(raw string) bool {
	switch WorkType(raw) {
	case WorkTypeUnknown, WorkTypePublished, WorkTypeWebnovel, WorkTypeComic, WorkTypeDocument, WorkTypeAudiobook:
		return true
	default:
		return false
	}
}

// BookFormat identifies a canonical ebook or comic container format.
type BookFormat string

// Canonical BookFormat constants.
const (
	BookFormatEPUB        BookFormat = "EPUB"
	BookFormatPDF         BookFormat = "PDF"
	BookFormatMOBI        BookFormat = "MOBI"
	BookFormatAZW         BookFormat = "AZW"
	BookFormatAZW3        BookFormat = "AZW3"
	BookFormatCBZ         BookFormat = "CBZ"
	BookFormatCBR         BookFormat = "CBR"
	BookFormatFB2         BookFormat = "FB2"
	BookFormatFBZ         BookFormat = "FBZ"
	BookFormatTXT         BookFormat = "TXT"
	BookFormatMD          BookFormat = "MD"
	BookFormatLEGADOAUDIO BookFormat = "LEGADOAUDIO"
)

// ReadingStatus classifies a user's reading progress state for a work.
type ReadingStatus string

// Canonical ReadingStatus constants.
const (
	ReadingStatusUnread    ReadingStatus = "unread"
	ReadingStatusReading   ReadingStatus = "reading"
	ReadingStatusFinished  ReadingStatus = "finished"
	ReadingStatusAbandoned ReadingStatus = "abandoned"
)

// IsValidReadingStatus reports whether raw matches a supported ReadingStatus value.
func IsValidReadingStatus(raw string) bool {
	switch ReadingStatus(raw) {
	case ReadingStatusUnread, ReadingStatusReading, ReadingStatusFinished, ReadingStatusAbandoned:
		return true
	default:
		return false
	}
}

// MetadataField identifies a bibliographic field on a work.
type MetadataField string

// Canonical MetadataField constants.
const (
	MetadataFieldTitle       MetadataField = "title"
	MetadataFieldAuthors     MetadataField = "authors"
	MetadataFieldSeries      MetadataField = "series"
	MetadataFieldSeriesIndex MetadataField = "seriesIndex"
	MetadataFieldDescription MetadataField = "description"
	MetadataFieldPublisher   MetadataField = "publisher"
	MetadataFieldPublished   MetadataField = "published"
	MetadataFieldLanguage    MetadataField = "language"
	MetadataFieldIsbn        MetadataField = "isbn"
	MetadataFieldTags        MetadataField = "tags"
	MetadataFieldCover       MetadataField = "cover"
	MetadataFieldWorkType    MetadataField = "workType"
)

// AllMetadataFields lists every metadata field in display order.
var AllMetadataFields = []MetadataField{
	MetadataFieldTitle, MetadataFieldAuthors, MetadataFieldSeries, MetadataFieldSeriesIndex,
	MetadataFieldDescription, MetadataFieldPublisher, MetadataFieldPublished,
	MetadataFieldLanguage, MetadataFieldIsbn, MetadataFieldTags, MetadataFieldCover, MetadataFieldWorkType,
}

// IsValidMetadataField reports whether f is a known metadata field.
func IsValidMetadataField(f MetadataField) bool { return slices.Contains(AllMetadataFields, f) }

// WebnovelInfoStatus classifies serialized webnovel completion state.
type WebnovelInfoStatus string

// Canonical WebnovelInfoStatus constants.
const (
	WebnovelStatusCompleted WebnovelInfoStatus = "completed"
	WebnovelStatusOngoing   WebnovelInfoStatus = "ongoing"
)

// WebnovelInfo holds serialized novel metadata.
type WebnovelInfo struct {
	ChapterCount  *int
	LatestChapter *string
	LatestUpdate  *string
	SourceUrl     *string
	Status        *WebnovelInfoStatus
	WordCount     *int64
}

// Metadata is a set of descriptive fields from any source: the file itself, a user edit, or a scrape.
type Metadata struct {
	Title       string
	Authors     []string
	Series      string
	SeriesIndex *float64
	Description string
	Publisher   string
	Published   string
	Language    string
	ISBN        string
	Tags        []string
	PageCount   *int
	WorkType    WorkType
	Webnovel    *WebnovelInfo
	Cover       []byte // image bytes, when the source provides one
	CoverExt    string // jpg, png, gif or webp
}

// NormalizeISBN validates an ISBN-10 or ISBN-13 (hyphens and spaces allowed) and returns it as ISBN-13.
func NormalizeISBN(s string) (string, bool) {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == 'x' || r == 'X':
			b.WriteByte('X')
		case r == '-' || r == ' ':
		default:
			return "", false
		}
	}
	d := b.String()
	switch len(d) {
	case 13:
		if (strings.HasPrefix(d, "978") || strings.HasPrefix(d, "979")) && !strings.Contains(d, "X") && isbn13Check(d[:12]) == d[12] {
			return d, true
		}
	case 10:
		if !strings.Contains(d[:9], "X") && isbn10Check(d[:9]) == d[9] {
			core := "978" + d[:9]
			return core + string(isbn13Check(core)), true
		}
	}
	return "", false
}

func isbn13Check(first12 string) byte {
	sum := 0
	for i := range 12 {
		w := 1
		if i%2 == 1 {
			w = 3
		}
		sum += int(first12[i]-'0') * w
	}
	return byte('0' + (10-sum%10)%10)
}

func isbn10Check(first9 string) byte {
	sum := 0
	for i := range 9 {
		sum += int(first9[i]-'0') * (10 - i)
	}
	c := (11 - sum%11) % 11
	if c == 10 {
		return 'X'
	}
	return byte('0' + c)
}

var (
	tagRe       = regexp.MustCompile(`(?s)</?[a-zA-Z!][^>]*>`)
	blockTagRe  = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/li|/h[1-6])\s*/?>`)
	blankLineRe = regexp.MustCompile(`\n{3,}`)
)

// StripHTML turns an HTML fragment into plain text with paragraph breaks.
func StripHTML(s string) string {
	s = html.UnescapeString(s)
	if !strings.Contains(s, "<") {
		return strings.TrimSpace(s)
	}
	s = blockTagRe.ReplaceAllString(s, "\n")
	s = tagRe.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(blankLineRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
