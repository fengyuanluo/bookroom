// Package searchrank implements the unified Legado 4-bucket search ranking and
// cross-source deduplication shared by both BookRoom's built-in library source ("library")
// and multi-source SSE discovery search (ported from LegadoTeam/legado SearchModel.kt).
package searchrank

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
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
	Format      string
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
	Format      string      `json:"format,omitempty"`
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
	"戰", "战", "傳", "传", "記", "记", "錄", "录", "詭", "诡",
	"長", "长", "開", "开", "門", "门", "關", "关", "時", "时", "間", "间", "話", "话",
	"語", "语", "說", "说", "讀", "读", "萬", "万", "億", "亿", "與", "与", "為", "为",
	"後", "后", "來", "来", "會", "会", "經", "经", "過", "过", "進", "进", "這", "这",
	"點", "点", "頭", "头", "實", "实", "對", "对", "將", "将", "當", "当", "發", "发",
	"動", "动", "機", "机", "業", "业", "華", "华", "東", "东", "義", "义", "氣", "气",
	"師", "师", "軍", "军", "聖", "圣", "靈", "灵", "俠", "侠", "紀", "纪",
	"蒼", "苍", "亂", "乱", "紅", "红", "樓", "楼", "殘", "残", "陽", "阳",
	"陰", "阴", "滅", "灭", "殺", "杀", "絕", "绝", "塵", "尘", "緣", "缘",
	"劉", "刘", "張", "张", "陳", "陈", "趙", "赵", "楊", "杨", "黃", "黄", "吳", "吴",
	"鄭", "郑", "孫", "孙", "馬", "马", "許", "许", "鄧", "邓", "葉", "叶", "蘇", "苏",
	"盧", "卢", "蔣", "蒋", "賈", "贾", "蕭", "萧", "韓", "韩", "馮", "冯", "謝", "谢",
	"羅", "罗", "錢", "钱", "設", "设", "評", "评", "導", "导", "解", "解", "歸", "归",
)

// Fold normalizes text via NFKC, lowercase, punctuation stripping, whitespace collapsing, and CJK T2S folding.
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
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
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

// BucketToTier maps the unified 4-bucket relevance classification into Legado SearchModel.kt Tier ordering.
func BucketToTier(b Bucket, precision bool) Tier {
	switch b {
	case BucketExact:
		return TierExact
	case BucketTag:
		return TierTag
	case BucketContains:
		return TierContains
	case BucketOther:
		if precision {
			return TierNone
		}
		return TierOther
	default:
		if precision {
			return TierNone
		}
		return TierOther
	}
}

// Classify assigns a Legado SearchModel.kt 4-tier match bucket by delegating directly to the
// unified ScorePrepared classifier shared by both BookRoom's local library and SSE discovery search.
func Classify(query, name, author, kind string, precision bool) Tier {
	pq := PrepareQuery(query)
	if pq.Folded == "" && !pq.HasISBN {
		return TierOther
	}
	var authors []string
	if strings.TrimSpace(author) != "" {
		authors = []string{author}
	}
	var tags []string
	for _, tok := range strings.FieldsFunc(kind, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；' || r == '/' || r == '|'
	}) {
		if t := strings.TrimSpace(tok); t != "" {
			tags = append(tags, t)
		}
	}
	res := ScorePrepared(pq, ScoreCandidate{
		Title:   name,
		Authors: authors,
		Tags:    tags,
	})
	return BucketToTier(res.Bucket, precision)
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
				Format:      c.Format,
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
			if c.Format != "" {
				existing.Format = c.Format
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

// Bucket ranks library search relevance (higher = stronger match; 0 = no match).
type Bucket int

const (
	BucketNone     Bucket = 0
	BucketOther    Bucket = 1
	BucketContains Bucket = 2
	BucketTag      Bucket = 3
	BucketExact    Bucket = 4
)

// ScoreCandidate carries normalized metadata fields for library relevance scoring.
type ScoreCandidate struct {
	Title       string
	Authors     []string
	ISBN        string
	Description string
	Tags        []string
	HasCover    bool
}

// ScoreBreakdown holds the bucket tier and tie-break score for a scored library work.
type ScoreBreakdown struct {
	Bucket Bucket
	Score  float64
}

// PreparedQuery holds pre-folded query tokens for fast repeated scoring across 20k+ works.
type PreparedQuery struct {
	Raw     string
	Folded  string
	Tokens  []string
	ISBN    string
	HasISBN bool
}

// NormalizeTitleForMatch folds a title/query for matching (NFKC + T2S + lowercase + alnum/CJK).
func NormalizeTitleForMatch(s string) string {
	return Fold(s)
}

// NormalizeAuthorForMatch folds author names for matching.
func NormalizeAuthorForMatch(authors []string) string {
	return Fold(strings.Join(authors, " "))
}

// NormalizeISBN strips separators and validates 10- or 13-digit ISBNs (converting ISBN-10 to ISBN-13).
func NormalizeISBN(raw string) (string, bool) {
	var buf strings.Builder
	buf.Grow(13)
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= '0' && r <= '9':
			buf.WriteRune(r)
		case (r == 'x' || r == 'X') && buf.Len() == 9:
			buf.WriteByte('X')
		case r == '-' || r == ' ' || r == '\t':
			continue
		default:
			return "", false
		}
	}
	s := buf.String()
	if len(s) == 13 && (strings.HasPrefix(s, "978") || strings.HasPrefix(s, "979")) {
		sum := 0
		for i := range 12 {
			d := int(s[i] - '0')
			if i%2 == 1 {
				sum += d * 3
			} else {
				sum += d
			}
		}
		check := (10 - (sum % 10)) % 10
		if int(s[12]-'0') == check {
			return s, true
		}
		return "", false
	}
	if len(s) == 10 {
		sum := 0
		for i := range 10 {
			var d int
			if s[i] == 'X' {
				d = 10
			} else {
				d = int(s[i] - '0')
			}
			sum += d * (10 - i)
		}
		if sum%11 != 0 {
			return "", false
		}
		core12 := "978" + s[:9]
		s13 := 0
		for i := range 12 {
			d := int(core12[i] - '0')
			if i%2 == 1 {
				s13 += d * 3
			} else {
				s13 += d
			}
		}
		check := (10 - (s13 % 10)) % 10
		return core12 + string(rune('0'+check)), true
	}
	return "", false
}

// PrepareQuery normalizes raw once before scoring candidate works.
func PrepareQuery(raw string) PreparedQuery {
	folded := Fold(raw)
	isbn, hasISBN := NormalizeISBN(raw)
	fields := strings.Fields(raw)
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		if ft := Fold(f); ft != "" {
			tokens = append(tokens, ft)
		}
	}
	return PreparedQuery{
		Raw:     raw,
		Folded:  folded,
		Tokens:  tokens,
		ISBN:    isbn,
		HasISBN: hasISBN,
	}
}

var junkAuthors = map[string]bool{
	"未知": true, "未知作者": true, "佚名": true, "无名": true, "无名氏": true,
	"unknown": true, "anonymous": true, "none": true, "admin": true, "网络": true,
}

var derivativeMarkers = []string{
	"同人", "解读", "深度解读", "导读", "书评", "设定集", "番外", "指南", "攻略",
	"study guide", "studyguide", "summary", "companion", "analysis", "handbook", "fanfic",
}

func isDerivativeTitle(foldedTitle, foldedQuery string) bool {
	for _, m := range derivativeMarkers {
		if strings.Contains(foldedTitle, m) && !strings.Contains(foldedQuery, m) {
			return true
		}
	}
	return false
}

func isShortASCII(s string) bool {
	if len(s) >= 3 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isJunkAuthor(folded string) bool {
	return folded == "" || junkAuthors[folded]
}

// ScorePrepared scores a library work against pq using the unified 4-bucket hierarchy:
// BucketExact (4) > BucketTag/Prefix (3) > BucketContains (2, derivatives demoted) > BucketOther (1) > BucketNone (0).
func ScorePrepared(pq PreparedQuery, c ScoreCandidate) ScoreBreakdown {
	if pq.Folded == "" && !pq.HasISBN {
		return ScoreBreakdown{Bucket: BucketNone}
	}
	if pq.HasISBN && c.ISBN != "" {
		if cisbn, ok := NormalizeISBN(c.ISBN); ok && cisbn == pq.ISBN {
			return ScoreBreakdown{Bucket: BucketExact, Score: 100.0}
		}
	}
	fn := Fold(c.Title)
	var validAuthors []string
	for _, a := range c.Authors {
		fa := Fold(a)
		if !isJunkAuthor(fa) {
			validAuthors = append(validAuthors, fa)
		}
	}
	faJoined := strings.Join(validAuthors, " ")
	deriv := isDerivativeTitle(fn, pq.Folded)
	shortASCII := isShortASCII(pq.Folded)

	if pq.Folded != "" {
		// 1. Exact title or exact non-junk author match -> BucketExact (4)
		if fn == pq.Folded {
			score := 99.0
			if c.HasCover {
				score += 0.5
			}
			return ScoreBreakdown{Bucket: BucketExact, Score: score}
		}
		for _, a := range validAuthors {
			if a == pq.Folded {
				return ScoreBreakdown{Bucket: BucketExact, Score: 95.0}
			}
		}

		// 2. Strong non-derivative prefix match -> BucketTag (3)
		if strings.HasPrefix(fn, pq.Folded) && !deriv {
			score := 88.0
			if c.HasCover {
				score += 0.5
			}
			return ScoreBreakdown{Bucket: BucketTag, Score: score}
		}

		// 3. Title contains match -> BucketContains (2); derivatives demoted below non-derivatives
		if strings.Contains(fn, pq.Folded) {
			score := 75.0
			if deriv {
				score = 50.0
			} else if c.HasCover {
				score += 0.5
			}
			return ScoreBreakdown{Bucket: BucketContains, Score: score}
		}

		// 4. Non-junk author contains match -> BucketContains (2)
		if !shortASCII {
			for _, a := range validAuthors {
				if strings.Contains(a, pq.Folded) {
					return ScoreBreakdown{Bucket: BucketContains, Score: 65.0}
				}
			}
		}

		// 5. Tag match -> BucketTag (3) for exact tag, BucketContains (2) for non-short-ASCII substring
		for _, tg := range c.Tags {
			ft := Fold(tg)
			if ft == "" {
				continue
			}
			if ft == pq.Folded {
				return ScoreBreakdown{Bucket: BucketTag, Score: 80.0}
			}
			if !shortASCII && strings.Contains(ft, pq.Folded) {
				return ScoreBreakdown{Bucket: BucketContains, Score: 62.0}
			}
		}

		// 6. Multi-token conjunction across title + valid authors + tags + description/series
		if len(pq.Tokens) > 1 {
			haystack := fn + " " + faJoined + " " + Fold(strings.Join(c.Tags, " ")) + " " + Fold(c.Description)
			matchedAll := true
			for _, tok := range pq.Tokens {
				if !strings.Contains(haystack, tok) {
					matchedAll = false
					break
				}
			}
			if matchedAll {
				return ScoreBreakdown{Bucket: BucketContains, Score: 60.0}
			}
		}

		// 7. Series / description metadata match -> BucketOther (1)
		if !shortASCII {
			if fd := Fold(c.Description); fd != "" && strings.Contains(fd, pq.Folded) {
				return ScoreBreakdown{Bucket: BucketOther, Score: 40.0}
			}
		}
	}
	return ScoreBreakdown{Bucket: BucketNone}
}

// WorkKeyInput describes identifying metadata for computing a stable work key.
type WorkKeyInput struct {
	Title       string
	Authors     []string
	ISBN        string
	SeriesIndex *float64
	VolumeHint  string
	FallbackID  string
}

// ComputeWorkKey computes a deterministic canonical work key for library works.
func ComputeWorkKey(in WorkKeyInput) string {
	title := NormalizeTitleForMatch(in.Title)
	author := NormalizeAuthorForMatch(in.Authors)
	if title != "" && author != "" {
		base := "work:" + title + "::" + author
		if in.SeriesIndex != nil {
			return base + "::idx:" + strconv.FormatFloat(*in.SeriesIndex, 'f', -1, 64)
		}
		if vh := strings.TrimSpace(in.VolumeHint); vh != "" {
			return base + "::" + Fold(vh)
		}
		return base
	}
	if isbn, ok := NormalizeISBN(in.ISBN); ok {
		return "isbn:" + isbn
	}
	if id := strings.TrimSpace(in.FallbackID); id != "" {
		return "anon:" + id
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s", title, author, strings.TrimSpace(in.VolumeHint))))
	return "anon:" + hex.EncodeToString(sum[:8])
}
