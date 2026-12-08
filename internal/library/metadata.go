package library

import (
	"encoding/json"
	"slices"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Metadata is a set of descriptive fields from any source: the file itself, a user edit or a scrape.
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
	WorkType    api.WorkType
	Webnovel    *api.WebnovelInfo
	Cover       []byte // image bytes, when the source provides one
	CoverExt    string // jpg, png, gif or webp
}

// AllFields lists every metadata field in display order.
var AllFields = []api.MetadataField{
	api.MetadataFieldTitle, api.MetadataFieldAuthors, api.MetadataFieldSeries, api.MetadataFieldSeriesIndex,
	api.MetadataFieldDescription, api.MetadataFieldPublisher, api.MetadataFieldPublished,
	api.MetadataFieldLanguage, api.MetadataFieldIsbn, api.MetadataFieldTags, api.MetadataFieldCover, api.MetadataFieldWorkType,
}

// has reports whether m carries a value for f.
func (m *Metadata) has(f api.MetadataField) bool {
	switch f {
	case api.MetadataFieldTitle:
		return m.Title != ""
	case api.MetadataFieldAuthors:
		return len(m.Authors) > 0
	case api.MetadataFieldSeries:
		return m.Series != ""
	case api.MetadataFieldSeriesIndex:
		return m.SeriesIndex != nil
	case api.MetadataFieldDescription:
		return m.Description != ""
	case api.MetadataFieldPublisher:
		return m.Publisher != ""
	case api.MetadataFieldPublished:
		return m.Published != ""
	case api.MetadataFieldLanguage:
		return m.Language != ""
	case api.MetadataFieldIsbn:
		return m.ISBN != ""
	case api.MetadataFieldTags:
		return len(m.Tags) > 0
	case api.MetadataFieldCover:
		return len(m.Cover) > 0
	case api.MetadataFieldWorkType:
		return m.WorkType != "" && m.WorkType != api.WorkTypeUnknown
	}
	return false
}

// empty reports whether the work row has no value for f.
func empty(w *db.Work, f api.MetadataField) bool {
	switch f {
	case api.MetadataFieldTitle:
		return w.Title == ""
	case api.MetadataFieldAuthors:
		return w.Authors == "" || w.Authors == "[]"
	case api.MetadataFieldSeries:
		return w.Series == ""
	case api.MetadataFieldSeriesIndex:
		return w.SeriesIndex == nil
	case api.MetadataFieldDescription:
		return w.Description == ""
	case api.MetadataFieldPublisher:
		return w.Publisher == ""
	case api.MetadataFieldPublished:
		return w.Published == ""
	case api.MetadataFieldLanguage:
		return w.Language == ""
	case api.MetadataFieldIsbn:
		return w.Isbn == ""
	case api.MetadataFieldTags:
		return w.Tags == "" || w.Tags == "[]"
	case api.MetadataFieldCover:
		return w.CoverFile == ""
	case api.MetadataFieldWorkType:
		return w.WorkType == "" || w.WorkType == string(api.WorkTypeUnknown)
	}
	return false
}

// set copies field f from m into the work row (cover bytes are written by the caller).
func set(w *db.Work, m *Metadata, f api.MetadataField) {
	switch f {
	case api.MetadataFieldTitle:
		w.Title = m.Title
		w.NormTitle = store.NormWorkTitle(w.Title)
	case api.MetadataFieldAuthors:
		w.Authors = encodeList(m.Authors)
		w.NormAuthor = store.NormWorkAuthorsJSON(w.Authors)
	case api.MetadataFieldSeries:
		w.Series = m.Series
	case api.MetadataFieldSeriesIndex:
		w.SeriesIndex = m.SeriesIndex
	case api.MetadataFieldDescription:
		w.Description = m.Description
	case api.MetadataFieldPublisher:
		w.Publisher = m.Publisher
	case api.MetadataFieldPublished:
		w.Published = m.Published
	case api.MetadataFieldLanguage:
		w.Language = m.Language
	case api.MetadataFieldIsbn:
		w.Isbn = m.ISBN
	case api.MetadataFieldTags:
		w.Tags = encodeList(m.Tags)
	case api.MetadataFieldWorkType:
		w.WorkType = string(m.WorkType)
		if m.WorkType == api.WorkTypeWebnovel && m.Webnovel != nil {
			b, _ := json.Marshal(m.Webnovel)
			w.Webnovel = new(string(b))
		}
	}
}

func refreshWorkNorms(w *db.Work) {
	w.NormTitle = store.NormWorkTitle(w.Title)
	w.NormAuthor = store.NormWorkAuthorsJSON(w.Authors)
}

func hasEmptyUnlockedFields(w *db.Work) bool {
	locked := decodeFields(w.LockedFields)
	for _, f := range AllFields {
		if !slices.Contains(locked, f) && empty(w, f) {
			return true
		}
	}
	return false
}

// cleanList trims, drops empties and de-duplicates (case-insensitively) while keeping order.
func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		k := strings.ToLower(s)
		if s == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	return out
}

func encodeList(in []string) string {
	b, _ := json.Marshal(cleanList(in))
	return string(b)
}

func decodeList(s string) []string {
	var out []string
	if s == "" || json.Unmarshal([]byte(s), &out) != nil || out == nil {
		return []string{}
	}
	return out
}

func decodeFields(s string) []api.MetadataField {
	var out []api.MetadataField
	if json.Unmarshal([]byte(s), &out) != nil || out == nil {
		return []api.MetadataField{}
	}
	return out
}

func encodeFields(fs []api.MetadataField) string {
	slices.Sort(fs)
	fs = slices.Compact(fs)
	b, _ := json.Marshal(fs)
	return string(b)
}

func fieldStrings(fs []api.MetadataField) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = string(f)
	}
	return out
}

// ValidField reports whether f is a known metadata field.
func ValidField(f api.MetadataField) bool { return slices.Contains(AllFields, f) }
