package scrape

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"bookroom/internal/library"
)

var (
	wikiLanguageRe = regexp.MustCompile(`\A[a-z]{2,12}(-[a-z0-9]{1,8})*\z`)
	// iso3166Alpha2 is the set of officially assigned lowercase ISO 3166-1 alpha-2 country codes.
	iso3166Alpha2 = map[string]struct{}{
		"ad": {}, "ae": {}, "af": {}, "ag": {}, "ai": {}, "al": {}, "am": {}, "ao": {},
		"aq": {}, "ar": {}, "as": {}, "at": {}, "au": {}, "aw": {}, "ax": {}, "az": {},
		"ba": {}, "bb": {}, "bd": {}, "be": {}, "bf": {}, "bg": {}, "bh": {}, "bi": {},
		"bj": {}, "bl": {}, "bm": {}, "bn": {}, "bo": {}, "bq": {}, "br": {}, "bs": {},
		"bt": {}, "bv": {}, "bw": {}, "by": {}, "bz": {}, "ca": {}, "cc": {}, "cd": {},
		"cf": {}, "cg": {}, "ch": {}, "ci": {}, "ck": {}, "cl": {}, "cm": {}, "cn": {},
		"co": {}, "cr": {}, "cu": {}, "cv": {}, "cw": {}, "cx": {}, "cy": {}, "cz": {},
		"de": {}, "dj": {}, "dk": {}, "dm": {}, "do": {}, "dz": {}, "ec": {}, "ee": {},
		"eg": {}, "eh": {}, "er": {}, "es": {}, "et": {}, "fi": {}, "fj": {}, "fk": {},
		"fm": {}, "fo": {}, "fr": {}, "ga": {}, "gb": {}, "gd": {}, "ge": {}, "gf": {},
		"gg": {}, "gh": {}, "gi": {}, "gl": {}, "gm": {}, "gn": {}, "gp": {}, "gq": {},
		"gr": {}, "gs": {}, "gt": {}, "gu": {}, "gw": {}, "gy": {}, "hk": {}, "hm": {},
		"hn": {}, "hr": {}, "ht": {}, "hu": {}, "id": {}, "ie": {}, "il": {}, "im": {},
		"in": {}, "io": {}, "iq": {}, "ir": {}, "is": {}, "it": {}, "je": {}, "jm": {},
		"jo": {}, "jp": {}, "ke": {}, "kg": {}, "kh": {}, "ki": {}, "km": {}, "kn": {},
		"kp": {}, "kr": {}, "kw": {}, "ky": {}, "kz": {}, "la": {}, "lb": {}, "lc": {},
		"li": {}, "lk": {}, "lr": {}, "ls": {}, "lt": {}, "lu": {}, "lv": {}, "ly": {},
		"ma": {}, "mc": {}, "md": {}, "me": {}, "mf": {}, "mg": {}, "mh": {}, "mk": {},
		"ml": {}, "mm": {}, "mn": {}, "mo": {}, "mp": {}, "mq": {}, "mr": {}, "ms": {},
		"mt": {}, "mu": {}, "mv": {}, "mw": {}, "mx": {}, "my": {}, "mz": {}, "na": {},
		"nc": {}, "ne": {}, "nf": {}, "ng": {}, "ni": {}, "nl": {}, "no": {}, "np": {},
		"nr": {}, "nu": {}, "nz": {}, "om": {}, "pa": {}, "pe": {}, "pf": {}, "pg": {},
		"ph": {}, "pk": {}, "pl": {}, "pm": {}, "pn": {}, "pr": {}, "ps": {}, "pt": {},
		"pw": {}, "py": {}, "qa": {}, "re": {}, "ro": {}, "rs": {}, "ru": {}, "rw": {},
		"sa": {}, "sb": {}, "sc": {}, "sd": {}, "se": {}, "sg": {}, "sh": {}, "si": {},
		"sj": {}, "sk": {}, "sl": {}, "sm": {}, "sn": {}, "so": {}, "sr": {}, "ss": {},
		"st": {}, "sv": {}, "sx": {}, "sy": {}, "sz": {}, "tc": {}, "td": {}, "tf": {},
		"tg": {}, "th": {}, "tj": {}, "tk": {}, "tl": {}, "tm": {}, "tn": {}, "to": {},
		"tr": {}, "tt": {}, "tv": {}, "tw": {}, "tz": {}, "ua": {}, "ug": {}, "um": {},
		"us": {}, "uy": {}, "uz": {}, "va": {}, "vc": {}, "ve": {}, "vg": {}, "vi": {},
		"vn": {}, "vu": {}, "wf": {}, "ws": {}, "ye": {}, "yt": {}, "za": {}, "zm": {},
		"zw": {},
	}
)

var langToISO6391 = map[string]string{
	"chi": "zh", "zho": "zh", "zh": "zh", "chinese": "zh",
	"eng": "en", "en": "en", "english": "en", "angielski": "en",
	"jpn": "ja", "ja": "ja", "japanese": "ja",
	"deu": "de", "ger": "de", "de": "de", "german": "de", "niemiecki": "de",
	"fre": "fr", "fra": "fr", "fr": "fr", "french": "fr", "francuski": "fr",
	"rus": "ru", "ru": "ru", "russian": "ru", "rosyjski": "ru",
	"pol": "pl", "pl": "pl", "polish": "pl", "polski": "pl",
	"spa": "es", "es": "es", "spanish": "es",
	"ita": "it", "it": "it", "italian": "it",
	"por": "pt", "pt": "pt", "portuguese": "pt",
	"kor": "ko", "ko": "ko", "korean": "ko",
	"ara": "ar", "ar": "ar", "arabic": "ar",
	"dut": "nl", "nld": "nl", "nl": "nl", "dutch": "nl",
	"swe": "sv", "sv": "sv", "swedish": "sv",
	"nor": "no", "nob": "no", "nno": "no", "no": "no", "norwegian": "no",
	"dan": "da", "da": "da", "danish": "da",
	"fin": "fi", "fi": "fi", "finnish": "fi",
	"tur": "tr", "tr": "tr", "turkish": "tr",
	"vie": "vi", "vi": "vi", "vietnamese": "vi",
	"tha": "th", "th": "th", "thai": "th",
	"ind": "id", "id": "id", "indonesian": "id",
	"ukr": "uk", "uk": "uk", "ukrainian": "uk",
	"ces": "cs", "cze": "cs", "cs": "cs", "czech": "cs",
	"hun": "hu", "hu": "hu", "hungarian": "hu",
	"ron": "ro", "rum": "ro", "ro": "ro", "romanian": "ro",
	"ell": "el", "gre": "el", "el": "el", "greek": "el",
	"heb": "he", "he": "he", "hebrew": "he",
	"hin": "hi", "hi": "hi", "hindi": "hi",
	"lat": "la", "la": "la", "latin": "la",
}

// SafePathSegment validates id as a single safe URL path segment (rejecting empty, ".", "..",
// path separators, query/fragment delimiters, whitespace, and control characters) and returns its escaped form.
func SafePathSegment(id string) (string, error) {
	if id == "" || id == "." || id == ".." {
		return "", errors.New("scrape: invalid path segment")
	}
	for _, r := range id {
		if r == '/' || r == '\\' || r == '?' || r == '#' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("scrape: invalid path segment")
		}
	}
	return url.PathEscape(id), nil
}

// SafeDOIPath validates and escapes a slash-separated DOI path segment by segment while rejecting
// empty/dot segments, query/fragment delimiters, backslashes, whitespace, and control characters.
func SafeDOIPath(doi string) (string, error) {
	if doi == "" {
		return "", errors.New("scrape: empty DOI path")
	}
	for _, r := range doi {
		if r == '?' || r == '#' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("scrape: invalid DOI path")
		}
	}
	segs := strings.Split(doi, "/")
	escaped := make([]string, len(segs))
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("scrape: invalid DOI path segment")
		}
		escaped[i] = url.PathEscape(seg)
	}
	return strings.Join(escaped, "/"), nil
}

// NormalizeLang maps ISO-639-2 codes, language names, and BCP-47 tags to ISO-639-1 lowercase codes.
func NormalizeLang(code string) string {
	s := strings.TrimSpace(strings.ToLower(code))
	s = strings.TrimPrefix(s, "/languages/")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if mapped, ok := langToISO6391[s]; ok {
		return mapped
	}
	if idx := strings.IndexAny(s, "-_"); idx > 0 {
		base := s[:idx]
		if mapped, ok := langToISO6391[base]; ok {
			return mapped
		}
		if len(base) == 2 {
			return base
		}
	}
	return s
}

// PickISBN validates and normalizes candidate ISBNs, returning preferred when present or the first valid ISBN.
func PickISBN(isbns []string, preferred string) string {
	if preferred != "" {
		if normPref, ok := library.NormalizeISBN(preferred); ok {
			preferred = normPref
		}
	}
	first := ""
	for _, raw := range isbns {
		n, ok := library.NormalizeISBN(raw)
		if !ok {
			continue
		}
		if preferred != "" && n == preferred {
			return n
		}
		if first == "" {
			first = n
		}
	}
	return first
}

// DedupStrings trims, drops empty values, and deduplicates in while preserving order.
func DedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidCountryCode reports whether s is a lowercase two-letter ISO-3166-1 country code.
func ValidCountryCode(s string) bool {
	_, ok := iso3166Alpha2[s]
	return ok
}

// ValidWikiLanguage reports whether s is a safe Wikisource subdomain language tag.
func ValidWikiLanguage(s string) bool {
	return wikiLanguageRe.MatchString(s)
}

// normalizeErrorSummary collapses runs of whitespace/newlines to single spaces and truncates to <= maxLen runes.
func normalizeErrorSummary(s string, maxLen int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if maxLen <= 0 || collapsed == "" {
		return ""
	}
	if utf8.RuneCountInString(collapsed) <= maxLen {
		return collapsed
	}
	runes := []rune(collapsed)
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}
