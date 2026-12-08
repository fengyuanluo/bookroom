package library

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Metadata is a set of descriptive fields from any source: the file itself, a user edit or a scrape.
type Metadata = model.Metadata

// AllFields lists every metadata field in display order.
var AllFields = model.AllMetadataFields

// has reports whether m carries a value for f.
func hasField(m *Metadata, f model.MetadataField) bool {
	switch f {
	case model.MetadataFieldTitle:
		return m.Title != ""
	case model.MetadataFieldAuthors:
		return len(m.Authors) > 0
	case model.MetadataFieldSeries:
		return m.Series != ""
	case model.MetadataFieldSeriesIndex:
		return m.SeriesIndex != nil
	case model.MetadataFieldDescription:
		return m.Description != ""
	case model.MetadataFieldPublisher:
		return m.Publisher != ""
	case model.MetadataFieldPublished:
		return m.Published != ""
	case model.MetadataFieldLanguage:
		return m.Language != ""
	case model.MetadataFieldIsbn:
		return m.ISBN != ""
	case model.MetadataFieldTags:
		return len(m.Tags) > 0
	case model.MetadataFieldCover:
		return len(m.Cover) > 0
	case model.MetadataFieldWorkType:
		return m.WorkType != "" && m.WorkType != model.WorkTypeUnknown
	}
	return false
}

// empty reports whether the work row has no value for f.
func empty(w *db.Work, f model.MetadataField) bool {
	switch f {
	case model.MetadataFieldTitle:
		return w.Title == ""
	case model.MetadataFieldAuthors:
		return w.Authors == "" || w.Authors == "[]"
	case model.MetadataFieldSeries:
		return w.Series == ""
	case model.MetadataFieldSeriesIndex:
		return w.SeriesIndex == nil
	case model.MetadataFieldDescription:
		return w.Description == ""
	case model.MetadataFieldPublisher:
		return w.Publisher == ""
	case model.MetadataFieldPublished:
		return w.Published == ""
	case model.MetadataFieldLanguage:
		return w.Language == ""
	case model.MetadataFieldIsbn:
		return w.Isbn == ""
	case model.MetadataFieldTags:
		return w.Tags == "" || w.Tags == "[]"
	case model.MetadataFieldCover:
		return w.CoverFile == ""
	case model.MetadataFieldWorkType:
		return w.WorkType == "" || w.WorkType == string(model.WorkTypeUnknown)
	}
	return false
}

// set copies field f from m into the work row (cover bytes are written by the caller).
func set(w *db.Work, m *Metadata, f model.MetadataField) {
	switch f {
	case model.MetadataFieldTitle:
		w.Title = m.Title
		w.NormTitle = store.NormWorkTitle(w.Title)
	case model.MetadataFieldAuthors:
		w.Authors = encodeList(m.Authors)
		w.NormAuthor = store.NormWorkAuthorsJSON(w.Authors)
	case model.MetadataFieldSeries:
		w.Series = m.Series
	case model.MetadataFieldSeriesIndex:
		w.SeriesIndex = m.SeriesIndex
	case model.MetadataFieldDescription:
		w.Description = m.Description
	case model.MetadataFieldPublisher:
		w.Publisher = m.Publisher
	case model.MetadataFieldPublished:
		w.Published = m.Published
	case model.MetadataFieldLanguage:
		w.Language = m.Language
	case model.MetadataFieldIsbn:
		w.Isbn = m.ISBN
	case model.MetadataFieldTags:
		w.Tags = encodeList(m.Tags)
	case model.MetadataFieldWorkType:
		w.WorkType = string(m.WorkType)
		if m.WorkType == model.WorkTypeWebnovel && m.Webnovel != nil {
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
	if s == "" || s == "[]" {
		return []string{}
	}
	if fast, ok := decodeJSONListFast(s); ok {
		if fast == nil {
			return []string{}
		}
		return fast
	}
	var out []string
	if json.Unmarshal([]byte(s), &out) != nil || out == nil {
		return []string{}
	}
	return out
}

func decodeCachedList(cache map[string][]string, raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	if cached, ok := cache[raw]; ok {
		return cached
	}
	var out []string
	if fast, ok := decodeJSONListFast(raw); ok {
		out = fast
	} else if json.Unmarshal([]byte(raw), &out) != nil {
		out = nil
	}
	cache[raw] = out
	return out
}

func decodeJSONListFast(s string) ([]string, bool) {
	if s == "" || s == "[]" {
		return nil, true
	}
	n := len(s)
	if n < 2 || s[0] != '[' || s[n-1] != ']' || !utf8.ValidString(s) {
		return nil, false
	}
	i := 1
	endLimit := n - 1
	skipSpace := func() {
		for i < endLimit {
			switch s[i] {
			case ' ', '\t', '\n', '\r':
				i++
			default:
				return
			}
		}
	}
	skipSpace()
	if i == endLimit {
		return nil, true
	}
	capHint := 1
	if strings.IndexByte(s[i:endLimit], ',') >= 0 {
		capHint = strings.Count(s[i:endLimit], ",") + 1
	}
	out := make([]string, 0, capHint)
	for i < endLimit {
		if s[i] != '"' {
			return nil, false
		}
		i++
		start := i
		for i < endLimit && s[i] != '"' {
			if s[i] == '\\' || s[i] < 0x20 {
				return nil, false
			}
			i++
		}
		if i >= endLimit || s[i] != '"' {
			return nil, false
		}
		out = append(out, s[start:i])
		i++
		skipSpace()
		if i == endLimit {
			return out, true
		}
		if s[i] != ',' {
			return nil, false
		}
		i++
		skipSpace()
		if i == endLimit {
			// Trailing comma is invalid JSON.
			return nil, false
		}
	}
	return nil, false
}

func decodeFields(s string) []model.MetadataField {
	var out []model.MetadataField
	if json.Unmarshal([]byte(s), &out) != nil || out == nil {
		return []model.MetadataField{}
	}
	return out
}

func encodeFields(fs []model.MetadataField) string {
	slices.Sort(fs)
	fs = slices.Compact(fs)
	b, _ := json.Marshal(fs)
	return string(b)
}

func fieldStrings(fs []model.MetadataField) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = string(f)
	}
	return out
}

// ValidField reports whether f is a known metadata field.
func ValidField(f model.MetadataField) bool { return model.IsValidMetadataField(f) }
