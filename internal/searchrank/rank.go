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

	"bookroom/internal/model"
)

// Bucket ranks search relevance uniformly across both BookRoom's local library
// and SSE multi-source discovery search (higher = stronger match):
//   - 4 (BucketExact):    exact title, non-junk author, or ISBN match
//   - 3 (BucketTag):      non-derivative title prefix match or exact tag/kind match
//   - 2 (BucketContains): title/author/tag substring or multi-token match (derivatives demoted)
//   - 1 (BucketOther):    metadata/description match or unmatched upstream hit when precision=false
//   - 0 (BucketNone):     no match (filtered when precision=true)
type Bucket int

// Tier is an alias for Bucket so discovery and library search share one direction and semantic.
type Tier = Bucket

const (
	BucketNone     Bucket = 0
	BucketOther    Bucket = 1
	BucketContains Bucket = 2
	BucketTag      Bucket = 3 // non-derivative title prefix match or exact tag/kind match
	BucketExact    Bucket = 4 // exact title, non-junk author, or ISBN match

	TierNone     Tier = BucketNone
	TierOther    Tier = BucketOther
	TierContains Tier = BucketContains
	TierTag      Tier = BucketTag
	TierExact    Tier = BucketExact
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
	SourceType  int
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
	SourceType  int         `json:"sourceType"`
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
	SourceType  int    `json:"sourceType"`
	BookURL     string `json:"bookUrl,omitempty"`
	Name        string `json:"name,omitempty"`
	Author      string `json:"author,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Intro       string `json:"intro,omitempty"`
	WordCount   string `json:"wordCount,omitempty"`
	LastChapter string `json:"lastChapter,omitempty"`
	CoverURL    string `json:"coverUrl,omitempty"`
	InLibrary   bool   `json:"inLibrary,omitempty"`
	BookHash    string `json:"bookHash,omitempty"`
	WorkID      string `json:"workId,omitempty"`
}

// Common high-frequency Traditional -> Simplified character folds for Chinese book titles/authors.
var t2sFold = map[rune]rune{
	'書': '书',
	'國': '国',
	'學': '学',
	'體': '体',
	'劍': '剑',
	'龍': '龙',
	'鳳': '凤',
	'愛': '爱',
	'夢': '梦',
	'風': '风',
	'雲': '云',
	'飛': '飞',
	'無': '无',
	'雙': '双',
	'戰': '战',
	'傳': '传',
	'記': '记',
	'錄': '录',
	'詭': '诡',
	'長': '长',
	'開': '开',
	'門': '门',
	'關': '关',
	'時': '时',
	'間': '间',
	'話': '话',
	'語': '语',
	'說': '说',
	'讀': '读',
	'萬': '万',
	'億': '亿',
	'與': '与',
	'為': '为',
	'後': '后',
	'來': '来',
	'會': '会',
	'經': '经',
	'過': '过',
	'進': '进',
	'這': '这',
	'點': '点',
	'頭': '头',
	'實': '实',
	'對': '对',
	'將': '将',
	'當': '当',
	'發': '发',
	'動': '动',
	'機': '机',
	'業': '业',
	'華': '华',
	'東': '东',
	'義': '义',
	'氣': '气',
	'師': '师',
	'軍': '军',
	'聖': '圣',
	'靈': '灵',
	'俠': '侠',
	'紀': '纪',
	'蒼': '苍',
	'亂': '乱',
	'紅': '红',
	'樓': '楼',
	'殘': '残',
	'陽': '阳',
	'陰': '阴',
	'滅': '灭',
	'殺': '杀',
	'絕': '绝',
	'塵': '尘',
	'緣': '缘',
	'劉': '刘',
	'張': '张',
	'陳': '陈',
	'趙': '赵',
	'楊': '杨',
	'黃': '黄',
	'吳': '吴',
	'鄭': '郑',
	'孫': '孙',
	'馬': '马',
	'許': '许',
	'鄧': '邓',
	'葉': '叶',
	'蘇': '苏',
	'盧': '卢',
	'蔣': '蒋',
	'賈': '贾',
	'蕭': '萧',
	'韓': '韩',
	'馮': '冯',
	'謝': '谢',
	'羅': '罗',
	'錢': '钱',
	'設': '设',
	'評': '评',
	'導': '导',
	'解': '解',
	'歸': '归',
}

// Fold normalizes text via NFKC, lowercase, punctuation stripping, whitespace collapsing, and CJK T2S folding.
// F-16: single pass with a no-change fast path (already-folded authors/tags return the input
// string with zero allocations) instead of NFKC+ToLower+Replacer+Builder (up to 4 copies).
func Fold(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if !norm.NFKC.IsNormalString(s) {
		s = norm.NFKC.String(s)
		s = strings.TrimSpace(s)
		if s == "" {
			return ""
		}
	}
	changed := false
	prevSpace := false
	for _, r := range s {
		switch {
		case r == ' ':
			if prevSpace {
				changed = true
			}
			prevSpace = true
		case unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r):
			changed = true
			prevSpace = true
		default:
			prevSpace = false
			if unicode.ToLower(r) != r {
				changed = true
			} else if _, ok := t2sFold[r]; ok {
				changed = true
			}
		}
		if changed {
			break
		}
	}
	if !changed {
		return s
	}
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
		r = unicode.ToLower(r)
		if v, ok := t2sFold[r]; ok {
			r = v
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// WorkKey returns the canonical deduplication key for a (name, author) pair.
func WorkKey(name, author string) string {
	return workKeyFromFolded(Fold(name), Fold(author))
}

// WorkKeyForMedia returns the canonical deduplication key isolating audio sources (sourceType=1)
// in the "audio:" namespace from text/file sources.
func WorkKeyForMedia(name, author string, sourceType int) string {
	key := workKeyFromFolded(Fold(name), Fold(author))
	if sourceType == 1 {
		return "audio:" + key
	}
	return key
}

func workKeyFromFolded(foldedName, foldedAuthor string) string {
	if foldedAuthor == "" {
		return foldedName
	}
	return foldedName + "|" + foldedAuthor
}

// Classify assigns a unified 4-bucket relevance Tier (higher = stronger match:
// 4=Exact, 3=PrefixOrTag, 2=Contains, 1=Other, 0=None) by delegating directly to
// ScorePrepared shared by both BookRoom's local library and SSE discovery search.
func Classify(query, name, author, kind string, precision bool) Tier {
	return classifyPrepared(PrepareQuery(query), name, author, kind, precision)
}

func classifyPrepared(pq PreparedQuery, name, author, kind string, precision bool) Tier {
	return classifyPreparedFolded(pq, name, "", author, kind, precision)
}

func classifyPreparedFolded(pq PreparedQuery, name, foldedName, author, kind string, precision bool) Tier {
	if pq.Folded == "" && !pq.HasISBN {
		if precision {
			return TierNone
		}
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
		Title:       name,
		FoldedTitle: foldedName,
		Authors:     authors,
		Tags:        tags,
	})
	if res.Bucket == BucketNone {
		if precision {
			return TierNone
		}
		return TierOther
	}
	return res.Bucket
}

// MergeAndRank deduplicates candidates by WorkKey and ranks them using the unified 4-bucket
// hierarchy (higher Tier first: TierExact(4) > TierTag(3) > TierContains(2) > TierOther(1),
// dropping TierNone(0) when precision=true); within each tier, local library hits come first,
// followed by higher origin counts.
func MergeAndRank(query string, precision bool, candidates []Candidate) []MergedWork {
	byKey := make(map[string]*MergedWork, len(candidates))
	seenOrigins := make(map[string]bool, len(candidates))
	order := make([]string, 0, len(candidates))
	pq := PrepareQuery(query)

	for _, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		foldedName, foldedAuthor := Fold(c.Name), Fold(c.Author)
		tier := classifyPreparedFolded(pq, c.Name, foldedName, c.Author, c.Kind, precision)
		if tier == TierNone {
			continue
		}
		key := workKeyFromFolded(foldedName, foldedAuthor)
		if c.SourceType == 1 {
			key = "audio:" + key
		}
		if foldedAuthor == "" || isJunkAuthor(foldedAuthor) {
			sum := sha256.Sum256([]byte(foldedName + "\x00" + c.SourceID + "\x00" + c.BookURL))
			key = key + "::" + hex.EncodeToString(sum[:8])
		}
		origin := OriginHit{
			SourceID:    c.SourceID,
			SourceName:  c.SourceName,
			SourceType:  c.SourceType,
			BookURL:     c.BookURL,
			Name:        c.Name,
			Author:      c.Author,
			Kind:        c.Kind,
			Intro:       c.Intro,
			WordCount:   c.WordCount,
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
				SourceType:  c.SourceType,
				InLibrary:   c.InLibrary,
				BookHash:    c.BookHash,
				WorkID:      c.WorkID,
				Format:      c.Format,
				IsSerial:    c.IsSerial,
				Tier:        tier,
				Origins:     []OriginHit{origin},
			}
			byKey[key] = mw
			seenOrigins[key+"\x00"+origin.SourceID+"\x00"+origin.BookURL] = true
			order = append(order, key)
			continue
		}
		if tier > existing.Tier {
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
		if existing.Author == "" && c.Author != "" && !isJunkAuthor(Fold(c.Author)) {
			existing.Author = c.Author
		}
		if existing.Kind == "" && c.Kind != "" {
			existing.Kind = c.Kind
		}
		if existing.WordCount == "" && c.WordCount != "" {
			existing.WordCount = c.WordCount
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
		originKey := key + "\x00" + origin.SourceID + "\x00" + origin.BookURL
		if !seenOrigins[originKey] {
			seenOrigins[originKey] = true
			existing.Origins = append(existing.Origins, origin)
		}
	}

	out := make([]MergedWork, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	slices.SortStableFunc(out, func(a, b MergedWork) int {
		if a.Tier != b.Tier {
			if a.Tier > b.Tier {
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

// ScoreCandidate carries normalized metadata fields for library relevance scoring.
type ScoreCandidate struct {
	Title string
	// FoldedTitle, when set, is Fold(Title) precomputed by the caller (avoids re-folding).
	FoldedTitle string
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
	return model.NormalizeISBN(strings.TrimSpace(raw))
}

// PrepareQuery normalizes raw once before scoring candidate works.
func PrepareQuery(raw string) PreparedQuery {
	folded := Fold(raw)
	isbn, hasISBN := NormalizeISBN(raw)
	fields := strings.Fields(raw)
	tokens := make([]string, 0, len(fields))
	if len(fields) == 1 {
		if folded != "" {
			tokens = append(tokens, folded)
		}
	} else {
		for _, f := range fields {
			if ft := Fold(f); ft != "" {
				tokens = append(tokens, ft)
			}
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
	fn := c.FoldedTitle
	if fn == "" {
		fn = Fold(c.Title)
	}
	var authorBuf [8]string
	validAuthors := authorBuf[:0]
	for _, a := range c.Authors {
		fa := Fold(a)
		if !isJunkAuthor(fa) {
			validAuthors = append(validAuthors, fa)
		}
	}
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
			haystack := fn + " " + strings.Join(validAuthors, " ") + " " + Fold(strings.Join(c.Tags, " ")) + " " + Fold(c.Description)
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
	SourceType  int
	WorkType    string
}

// ComputeWorkKey computes a deterministic canonical work key for library works.
func ComputeWorkKey(in WorkKeyInput) string {
	title := NormalizeTitleForMatch(in.Title)
	author := NormalizeAuthorForMatch(in.Authors)
	prefix := "work:"
	if in.SourceType == 1 || in.WorkType == "audiobook" {
		prefix = "work:audio:"
	}
	if title != "" && author != "" {
		base := prefix + title + "::" + author
		if in.SeriesIndex != nil {
			return base + "::idx:" + strconv.FormatFloat(*in.SeriesIndex, 'f', -1, 64)
		}
		if vh := strings.TrimSpace(in.VolumeHint); vh != "" {
			return base + "::" + Fold(vh)
		}
		return base
	}
	if isbn, ok := NormalizeISBN(in.ISBN); ok {
		if in.SourceType == 1 || in.WorkType == "audiobook" {
			return "audio:isbn:" + isbn
		}
		return "isbn:" + isbn
	}
	if id := strings.TrimSpace(in.FallbackID); id != "" {
		return "anon:" + id
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s", title, author, strings.TrimSpace(in.VolumeHint))))
	return "anon:" + hex.EncodeToString(sum[:8])
}
