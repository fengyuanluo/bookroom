// Package searchrank implements the unified Legado 4-bucket search ranking and
// cross-source deduplication shared by both BookRoom's built-in library source ("library")
// and multi-source SSE discovery search (ported from LegadoTeam/legado SearchModel.kt).
package searchrank

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Tier follows Legado SearchModel.kt 4-tier bucket ordering (smaller = higher priority).
type Tier int

const (
	TierNone     Tier = 0
	TierExact    Tier = 1 // name == key || author == key
	TierTag      Tier = 2 // kind/tags contains key
	TierContains Tier = 3 // name or author contains key
	TierOther    Tier = 4 // matched upstream but not precision-matched
)

// Candidate describes one book hit from any source (local "library" or external Legado source).
type Candidate struct {
	Name        string
	Author      string
	Kind        string
	Intro       string
	CoverURL    string
	WordCount   string
	LastChapter string
	SourceID    string
	SourceName  string
	BookURL     string
	InLibrary   bool
	BookHash    string
	WorkID      string
	IsSerial    bool
}

// MergedWork aggregates identical (normalized name, author) hits across multiple sources.
type MergedWork struct {
	Key         string      `json:"key"`
	Name        string      `json:"name"`
	Author      string      `json:"author,omitempty"`
	Kind        string      `json:"kind,omitempty"`
	Intro       string      `json:"intro,omitempty"`
	CoverURL    string      `json:"coverUrl,omitempty"`
	WordCount   string      `json:"wordCount,omitempty"`
	LastChapter string      `json:"lastChapter,omitempty"`
	InLibrary   bool        `json:"inLibrary"`
	BookHash    string      `json:"bookHash,omitempty"`
	WorkID      string      `json:"workId,omitempty"`
	IsSerial    bool        `json:"isSerial,omitempty"`
	Tier        Tier        `json:"tier"`
	Origins     []OriginHit `json:"origins"`
}

// OriginHit identifies one source providing a MergedWork.
type OriginHit struct {
	SourceID    string `json:"sourceId"`
	SourceName  string `json:"sourceName"`
	BookURL     string `json:"bookUrl,omitempty"`
	Kind        string `json:"kind,omitempty"`
	LastChapter string `json:"lastChapter,omitempty"`
	CoverURL    string `json:"coverUrl,omitempty"`
	InLibrary   bool   `json:"inLibrary,omitempty"`
	BookHash    string `json:"bookHash,omitempty"`
	WorkID      string `json:"workId,omitempty"`
}

// Common high-frequency Traditional -> Simplified character folds for Chinese book titles/authors.
var t2sReplacer = strings.NewReplacer(
	"書", "书", "國", "国", "學", "学", "體", "体", "劍", "剑", "龍", "龙", "鳳", "凤",
	"愛", "爱", "夢", "梦", "風", "风", "雲", "云", "飛", "飞", "無", "无", "雙", "双",
	"戰", "战", "神", "神", "傳", "传", "記", "记", "錄", "录", "詭", "诡", "秘", "秘",
	"長", "长", "開", "开", "門", "门", "關", "关", "時", "时", "間", "间", "話", "话",
	"語", "语", "說", "说", "讀", "读", "萬", "万", "億", "亿", "與", "与", "為", "为",
	"後", "后", "來", "来", "會", "会", "經", "经", "過", "过", "進", "进", "這", "这",
	"點", "点", "頭", "头", "實", "实", "對", "对", "將", "将", "當", "当", "發", "发",
	"動", "动", "機", "机", "業", "业", "華", "华", "東", "东", "義", "义", "氣", "气",
	"師", "师", "軍", "军", "聖", "圣", "靈", "灵", "魂", "魂", "魔", "魔", "修", "修",
	"仙", "仙", "俠", "侠", "紀", "纪", "元", "元", "界", "界", "域", "域", "蒼", "苍",
	"穹", "穹", "亂", "乱", "世", "世", "紅", "红", "樓", "楼", "殘", "残", "陽", "阳",
	"陰", "阴", "陽", "阳", "滅", "灭", "殺", "杀", "絕", "绝", "塵", "尘", "緣", "缘",
)

// Fold normalizes text via NFKC, lowercase, punctuation/whitespace trimming, and CJK T2S folding.
func Fold(s string) string {
	s = norm.NFKC.String(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	s = t2sReplacer.Replace(strings.ToLower(s))
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// WorkKey returns the canonical deduplication key for a (name, author) pair.
func WorkKey(name, author string) string {
	n := Fold(name)
	a := Fold(author)
	if a == "" {
		return n
	}
	return n + "|" + a
}

// Classify assigns a Legado SearchModel.kt 4-tier match bucket for query against (name, author, kind).
func Classify(query, name, author, kind string, precision bool) Tier {
	q := Fold(query)
	if q == "" {
		return TierOther
	}
	n := Fold(name)
	a := Fold(author)
	k := Fold(kind)

	if n == q || (a != "" && a == q) {
		return TierExact
	}
	if k != "" && strings.Contains(k, q) {
		return TierTag
	}
	if strings.Contains(n, q) || (a != "" && strings.Contains(a, q)) {
		return TierContains
	}
	if precision {
		return TierNone
	}
	return TierOther
}

// MatchScore returns a deterministic descending numeric score derived from Tier (for sorting API compat).
func MatchScore(tier Tier, originCount int, inLibrary bool) float64 {
	base := 0.0
	switch tier {
	case TierExact:
		base = 1000
	case TierTag:
		base = 700
	case TierContains:
		base = 400
	case TierOther:
		base = 100
	default:
		return 0
	}
	if inLibrary {
		base += 50
	}
	return base + float64(originCount)*10
}

// MergeAndRank deduplicates candidates by WorkKey and ranks them using Legado's 4-bucket algorithm:
// TierExact > TierTag > TierContains > TierOther (dropped when precision=true); within each bucket,
// local library hits come first, followed by higher origin counts.
func MergeAndRank(query string, precision bool, candidates []Candidate) []MergedWork {
	byKey := make(map[string]*MergedWork, len(candidates))
	order := make([]string, 0, len(candidates))

	for _, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		tier := Classify(query, c.Name, c.Author, c.Kind, precision)
		if tier == TierNone {
			continue
		}
		key := WorkKey(c.Name, c.Author)
		origin := OriginHit{
			SourceID:    c.SourceID,
			SourceName:  c.SourceName,
			BookURL:     c.BookURL,
			Kind:        c.Kind,
			LastChapter: c.LastChapter,
			CoverURL:    c.CoverURL,
			InLibrary:   c.InLibrary,
			BookHash:    c.BookHash,
			WorkID:      c.WorkID,
		}
		existing, ok := byKey[key]
		if !ok {
			mw := &MergedWork{
				Key:         key,
				Name:        c.Name,
				Author:      c.Author,
				Kind:        c.Kind,
				Intro:       c.Intro,
				CoverURL:    c.CoverURL,
				WordCount:   c.WordCount,
				LastChapter: c.LastChapter,
				InLibrary:   c.InLibrary,
				BookHash:    c.BookHash,
				WorkID:      c.WorkID,
				IsSerial:    c.IsSerial,
				Tier:        tier,
				Origins:     []OriginHit{origin},
			}
			byKey[key] = mw
			order = append(order, key)
			continue
		}
		if tier < existing.Tier {
			existing.Tier = tier
		}
		if c.InLibrary {
			existing.InLibrary = true
			if c.BookHash != "" {
				existing.BookHash = c.BookHash
			}
			if c.WorkID != "" {
				existing.WorkID = c.WorkID
			}
			if c.IsSerial {
				existing.IsSerial = true
			}
		}
		if existing.CoverURL == "" && c.CoverURL != "" {
			existing.CoverURL = c.CoverURL
		}
		if existing.Intro == "" && c.Intro != "" {
			existing.Intro = c.Intro
		}
		if existing.LastChapter == "" && c.LastChapter != "" {
			existing.LastChapter = c.LastChapter
		}
		dupOrigin := false
		for _, o := range existing.Origins {
			if o.SourceID == origin.SourceID && o.BookURL == origin.BookURL {
				dupOrigin = true
				break
			}
		}
		if !dupOrigin {
			existing.Origins = append(existing.Origins, origin)
		}
	}

	out := make([]MergedWork, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	slices.SortStableFunc(out, func(a, b MergedWork) int {
		if a.Tier != b.Tier {
			if a.Tier < b.Tier {
				return -1
			}
			return 1
		}
		if a.InLibrary != b.InLibrary {
			if a.InLibrary {
				return -1
			}
			return 1
		}
		if len(a.Origins) != len(b.Origins) {
			if len(a.Origins) > len(b.Origins) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}
