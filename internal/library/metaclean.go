package library

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"bookroom/internal/model"
)

var (
	reMultiDelim    = regexp.MustCompile(`[\n\r,，;；、/|·•\t]+`)
	reAuthorDelim   = regexp.MustCompile(`[\n\r,，;；、/|\t]+`)
	reFileSuffix    = regexp.MustCompile(`(?i)\.(epub|txt|pdf|mobi|azw3?|cbz|cbr|fb2|fbz|md|zip|rar|7z|html?)$`)
	reSizeToken     = regexp.MustCompile(`(?i)^\d+(?:\.\d+)?\s*(?:kb|mb|gb|tb|b|kib|mib|gib)$`)
	reDateToken     = regexp.MustCompile(`^(\d{4})[-/.](\d{1,2})[-/.](\d{1,2})(?:[T\s]\d{1,2}:\d{2}(?::\d{2})?)?$`)
	reYearToken     = regexp.MustCompile(`^(18\d{2}|19\d{2}|20\d{2}|2100)$`)
	rePagesToken    = regexp.MustCompile(`(?i)^(\d{1,6})\s*(?:页|pages?|p)$`)
	reWordCountExpr = regexp.MustCompile(`(?i)([\d,.]+)\s*(亿|万|w|k|m)?\s*字?`)
)

var placeholderAuthors = map[string]bool{
	"unknown":        true,
	"unknown author": true,
	"n/a":            true,
	"na":             true,
	"none":           true,
	"null":           true,
	"undefined":      true,
	"anonymous":      true,
	"anon":           true,
	"佚名":             true,
	"未知":             true,
	"未知作者":           true,
	"作者未知":           true,
	"无":              true,
	"暂无":             true,
	"-":              true,
	"--":             true,
	"---":            true,
}

var placeholderTitles = map[string]bool{
	"untitled":  true,
	"unknown":   true,
	"null":      true,
	"undefined": true,
	"none":      true,
	"n/a":       true,
	"未知":        true,
	"无题":        true,
}

var formatNoiseTags = map[string]bool{
	"epub": true, "txt": true, "pdf": true, "mobi": true, "azw": true, "azw3": true,
	"cbz": true, "cbr": true, "fb2": true, "fbz": true, "md": true, "zip": true,
	"rar": true, "7z": true, "djvu": true, "doc": true, "docx": true, "rtf": true,
	"null": true, "undefined": true, "none": true, "n/a": true, "na": true, "-": true,
}

// IsPlaceholderAuthor reports whether raw is empty or a known placeholder / file name.
func IsPlaceholderAuthor(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	low := strings.ToLower(s)
	if placeholderAuthors[low] {
		return true
	}
	return reFileSuffix.MatchString(low)
}

// IsPlaceholderAuthorForBook checks placeholder status plus whether author duplicates the book title or filename.
func IsPlaceholderAuthorForBook(raw, title, origFilename string) bool {
	if IsPlaceholderAuthor(raw) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(raw))
	if t := strings.ToLower(strings.TrimSpace(title)); t != "" && low == t {
		return true
	}
	if fn := strings.TrimSpace(origFilename); fn != "" {
		if strings.EqualFold(low, fn) || strings.EqualFold(low, filenameStem(fn)) {
			return true
		}
	}
	return false
}

// IsPlaceholderTitle reports whether a title is empty, a placeholder literal, or a raw file name.
func IsPlaceholderTitle(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	low := strings.ToLower(s)
	if placeholderTitles[low] {
		return true
	}
	return reFileSuffix.MatchString(low)
}

// IsPlaceholderTag reports whether raw is junk metadata (format name, size, null literal, page/date token).
func IsPlaceholderTag(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	low := strings.ToLower(s)
	if formatNoiseTags[low] || reSizeToken.MatchString(low) || reDateToken.MatchString(s) || reFileSuffix.MatchString(low) {
		return true
	}
	if rePagesToken.MatchString(low) {
		return true
	}
	allDigits := true
	for _, r := range s {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	return allDigits && len(s) <= 3
}

// NormalizeAuthors splits, trims, removes placeholders and filename echoes, and deduplicates authors.
func NormalizeAuthors(list []string, rawStr, title, origFilename string) []string {
	var parts []string
	for _, item := range list {
		for _, sub := range reAuthorDelim.Split(item, -1) {
			parts = append(parts, sub)
		}
	}
	if strings.TrimSpace(rawStr) != "" {
		for _, sub := range reAuthorDelim.Split(rawStr, -1) {
			parts = append(parts, sub)
		}
	}
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, "作者：")
		p = strings.TrimPrefix(p, "作者:")
		p = strings.TrimSpace(p)
		if IsPlaceholderAuthorForBook(p, title, origFilename) {
			continue
		}
		k := strings.ToLower(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, p)
		if len(out) >= 16 {
			break
		}
	}
	return out
}

// CleanKindResult separates clean genre tags from side-channel attributes packed into Legado `kind`.
type CleanKindResult struct {
	Tags           []string
	WebnovelStatus string // "ongoing" | "completed"
	LatestUpdate   string
	Language       string
	Published      string
	PageCount      *int
}

// NormalizeKind cleans a Legado `kind` string + optional extra tags, extracting status, date, language, and year.
func NormalizeKind(rawKind string, extraTags []string) CleanKindResult {
	var res CleanKindResult
	var rawTokens []string
	for _, sub := range reMultiDelim.Split(rawKind, -1) {
		rawTokens = append(rawTokens, sub)
	}
	for _, item := range extraTags {
		for _, sub := range reMultiDelim.Split(item, -1) {
			rawTokens = append(rawTokens, sub)
		}
	}
	seen := map[string]bool{}
	for _, tok := range rawTokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		// Split CJK tokens separated by ASCII spaces if multiple short tags share one line.
		subTokens := []string{tok}
		if strings.ContainsRune(tok, ' ') {
			fields := strings.Fields(tok)
			if len(fields) > 1 && allShortCJKOrWord(fields) {
				subTokens = fields
			}
		}
		for _, t := range subTokens {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			low := strings.ToLower(t)
			if status, ok := parseWebnovelStatusToken(low); ok {
				if res.WebnovelStatus == "" {
					res.WebnovelStatus = status
				}
				continue
			}
			if m := reDateToken.FindStringSubmatch(t); len(m) == 4 {
				if res.LatestUpdate == "" {
					res.LatestUpdate = t[:min(len(t), 10)]
				}
				continue
			}
			if lang := NormalizeLanguageTag(t); lang != "" && isExplicitLanguageToken(low) {
				if res.Language == "" {
					res.Language = lang
				}
				continue
			}
			if reYearToken.MatchString(t) {
				if res.Published == "" {
					res.Published = t
				}
				continue
			}
			if pm := rePagesToken.FindStringSubmatch(t); len(pm) == 2 {
				if n, err := strconv.Atoi(pm[1]); err == nil && n > 0 && res.PageCount == nil {
					res.PageCount = &n
				}
				continue
			}
			if IsPlaceholderTag(t) {
				continue
			}
			if len([]rune(t)) > 64 {
				t = string([]rune(t)[:64])
			}
			k := strings.ToLower(t)
			if seen[k] {
				continue
			}
			seen[k] = true
			res.Tags = append(res.Tags, t)
			if len(res.Tags) >= 32 {
				break
			}
		}
		if len(res.Tags) >= 32 {
			break
		}
	}
	if res.Tags == nil {
		res.Tags = []string{}
	}
	return res
}

func allShortCJKOrWord(fields []string) bool {
	if len(fields) > 8 {
		return false
	}
	hasCJK := false
	for _, f := range fields {
		rs := []rune(f)
		if len(rs) > 12 {
			return false
		}
		for _, r := range rs {
			if unicode.Is(unicode.Han, r) {
				hasCJK = true
				break
			}
		}
	}
	return hasCJK
}

func parseWebnovelStatusToken(low string) (string, bool) {
	switch low {
	case "连载", "连载中", "更新中", "連載", "連載中", "ongoing", "serializing":
		return "ongoing", true
	case "完结", "已完结", "完本", "全本", "已完本", "完結", "已完結", "completed", "finished", "ended":
		return "completed", true
	default:
		return "", false
	}
}

func isExplicitLanguageToken(low string) bool {
	switch low {
	case "zh", "zh-cn", "zh-hans", "zh-tw", "zh-hant", "zh-hk", "中文", "简体", "简体中文", "繁体", "繁體", "繁体中文",
		"en", "english", "英文", "英语", "ja", "jp", "japanese", "日文", "日语", "ko", "korean", "韩文", "韩语",
		"fr", "french", "de", "german", "es", "spanish", "ru", "russian":
		return true
	default:
		return false
	}
}

// NormalizeLanguageTag canonicalizes common language names/codes into BCP47 tags.
func NormalizeLanguageTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	switch strings.ToLower(s) {
	case "zh", "zh_cn", "zh-cn", "zh-hans", "chs", "cn", "中文", "简体", "简体中文", "汉语":
		return "zh-CN"
	case "zh_tw", "zh-tw", "zh-hant", "cht", "繁体", "繁體", "繁体中文":
		return "zh-TW"
	case "zh_hk", "zh-hk":
		return "zh-HK"
	case "en", "en-us", "en-gb", "en_us", "en_gb", "eng", "english", "英文", "英语":
		return "en"
	case "ja", "jp", "jpn", "japanese", "日文", "日语":
		return "ja"
	case "ko", "kor", "korean", "韩文", "韩语":
		return "ko"
	case "fr", "fra", "fre", "french", "法语", "法文":
		return "fr"
	case "de", "deu", "ger", "german", "德语", "德文":
		return "de"
	case "es", "spa", "spanish", "西班牙语":
		return "es"
	case "ru", "rus", "russian", "俄语", "俄文":
		return "ru"
	default:
		if len(s) <= 16 && !strings.ContainsAny(s, " \t\n\r/\\") {
			return s
		}
		return ""
	}
}

// CleanDescription strips markup and caps rune count cleanly.
func CleanDescription(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 20000
	}
	s := strings.TrimSpace(model.StripHTML(raw))
	if s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) > maxRunes {
		s = strings.TrimSpace(string(rs[:maxRunes]))
	}
	return s
}

// ParseWordCount parses expressions such as "123万字", "50k", "1,234,567" into a positive word count.
func ParseWordCount(raw string) *int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	m := reWordCountExpr.FindStringSubmatch(s)
	if len(m) < 2 {
		return nil
	}
	numStr := strings.ReplaceAll(m[1], ",", "")
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || val <= 0 {
		return nil
	}
	mult := 1.0
	if len(m) >= 3 {
		switch strings.ToLower(m[2]) {
		case "亿":
			mult = 1e8
		case "万", "w":
			mult = 1e4
		case "k":
			mult = 1e3
		case "m":
			mult = 1e6
		}
	}
	total := int64(val * mult)
	if total <= 0 {
		return nil
	}
	return &total
}

// DiscoverMetaInput collects normalized or raw fields from BookInfo / DiscoverMetadataHint.
type DiscoverMetaInput struct {
	Name        string
	Author      string
	Authors     []string
	Intro       string
	Kind        string
	Tags        []string
	WordCount   string
	LastChapter string
	Language    string
	Published   string
	ISBN        string
	Publisher   string
	WorkType    model.WorkType
	SourceURL   string
}

// NormalizeDiscoverMeta converts raw Legado / client metadata into cleaned domain Metadata.
func NormalizeDiscoverMeta(in DiscoverMetaInput) *Metadata {
	title := strings.TrimSpace(model.StripHTML(in.Name))
	if len([]rune(title)) > 512 {
		title = string([]rune(title)[:512])
	}
	if IsPlaceholderTitle(title) {
		title = ""
	}
	authors := NormalizeAuthors(in.Authors, in.Author, title, "")
	kr := NormalizeKind(in.Kind, in.Tags)
	desc := CleanDescription(in.Intro, 20000)

	lang := NormalizeLanguageTag(in.Language)
	if lang == "" {
		lang = kr.Language
	}
	pubd := strings.TrimSpace(in.Published)
	if pubd == "" {
		pubd = kr.Published
	}
	isbn := ""
	if normISBN, ok := NormalizeISBN(in.ISBN); ok {
		isbn = normISBN
	}
	publisher := strings.TrimSpace(model.StripHTML(in.Publisher))
	if len([]rune(publisher)) > 256 {
		publisher = string([]rune(publisher)[:256])
	}
	wc := ParseWordCount(in.WordCount)
	lastCh := strings.TrimSpace(model.StripHTML(in.LastChapter))
	if len([]rune(lastCh)) > 256 {
		lastCh = string([]rune(lastCh)[:256])
	}

	var wn *model.WebnovelInfo
	if in.WorkType == model.WorkTypeWebnovel || wc != nil || lastCh != "" || kr.WebnovelStatus != "" || kr.LatestUpdate != "" {
		wn = &model.WebnovelInfo{
			WordCount: wc,
		}
		if kr.WebnovelStatus != "" {
			st := model.WebnovelInfoStatus(kr.WebnovelStatus)
			wn.Status = &st
		}
		if lastCh != "" {
			wn.LatestChapter = new(lastCh)
		}
		if kr.LatestUpdate != "" {
			wn.LatestUpdate = new(kr.LatestUpdate)
		}
		if srcURL := strings.TrimSpace(in.SourceURL); srcURL != "" {
			wn.SourceUrl = new(srcURL)
		}
	}

	wt := in.WorkType
	if wt == "" {
		if isbn != "" {
			wt = model.WorkTypePublished
		} else {
			wt = model.WorkTypeUnknown
		}
	}

	m := &Metadata{
		Title:       title,
		Authors:     authors,
		Description: desc,
		Publisher:   publisher,
		Published:   pubd,
		Language:    lang,
		ISBN:        isbn,
		Tags:        kr.Tags,
		PageCount:   kr.PageCount,
		WorkType:    wt,
		Webnovel:    wn,
	}
	return m
}
