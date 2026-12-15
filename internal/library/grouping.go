package library

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

var (
	// Explicit CJK numbered volume: 第1卷 / 第一部 / 第02册 / 第3集 / 第十篇 ...
	cjkVolNumRe = regexp.MustCompile(`第\s*([0-9零〇一二两三四五六七八九十百千壹贰叁肆伍陆柒捌玖拾]+)\s*[卷册部篇集话季回期]`)
	// CJK positional part: （上）/ (下) / [中] / 上册 / 中部 / 下卷 / trailing " 上"/" 下"
	cjkPosBracketRe = regexp.MustCompile(`[\[(（【〔［]\s*([上中下])\s*[\])）】〕］]`)
	cjkPosUnitRe    = regexp.MustCompile(`([上中下])\s*[册卷部集篇]`)
	cjkPosTrailRe   = regexp.MustCompile(`(?:[\s\-_·:：])([上中下])$`)

	// English/Roman volume markers: Vol. 2, Volume II, Book 1, Part III, Issue 4, #12, v01
	engVolRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:vol(?:ume)?|book|part|tome|issue)\.?\s*0*([0-9]+|[ivxlcdm]+)\b`)
	vTagRe   = regexp.MustCompile(`(?i)(?:^|[\s\-_.\[(（【])v0*([0-9]{1,4})(?:$|[\s\-_.\])）】])`)
	hashNoRe = regexp.MustCompile(`#\s*0*([0-9]{1,4})\b`)

	// Known edition tags stripped ONLY for medium-confidence duplicate scan (`ed:` bucket), never during auto-ingest.
	editionStripRe = regexp.MustCompile(`(?i)[\[(（【〔［]?\s*(?:精校版|插图本|插图版|彩图版|修订本|修订版|增订本|增订版|校订本|校订版|典藏版|珍藏版|纪念版|完整版|未删减版|全本|精装版|平装版|双语版|注释本|注释版|评注本|annotated(?:\s+edition)?|illustrated(?:\s+edition)?|revised(?:\s+edition)?|deluxe(?:\s+edition)?|collector'?s(?:\s+edition)?|unabridged(?:\s+edition)?)\s*[\])）】〕］]?`)
)

func hasPotentialVolumeToken(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r == '#', r == '第', r == '上', r == '中', r == '下':
			return true
		case r == 'v', r == 'V', r == 'b', r == 'B', r == 'p', r == 'P', r == 't', r == 'T', r == 'i', r == 'I':
			return true
		case r >= '零' && r <= '九', r == '〇', r == '十', r == '百', r == '千',
			r == '卷', r == '册', r == '部', r == '篇', r == '集':
			return true
		case r >= 0x2160 && r <= 0x217F, r >= 0xFF10 && r <= 0xFF5A: // Roman numerals & full-width alnum
			return true
		}
	}
	return false
}

func mightContainEditionKeyword(s string) bool {
	if strings.ContainsRune(s, '版') || strings.ContainsRune(s, '本') {
		return true
	}
	for i := range len(s) {
		c := s[i] | 0x20
		if c >= 'a' && c <= 'z' {
			low := strings.ToLower(s)
			return strings.Contains(low, "edition") ||
				strings.Contains(low, "annotated") ||
				strings.Contains(low, "illustrated") ||
				strings.Contains(low, "revised") ||
				strings.Contains(low, "deluxe") ||
				strings.Contains(low, "collector") ||
				strings.Contains(low, "unabridged")
		}
	}
	return false
}

// ExtractExplicitVolumeMarker extracts an explicit volume/part marker (e.g. "v:1", "p:上") from a title or filename stem.
// Returns "" when no explicit volume marker is present.
func ExtractExplicitVolumeMarker(s string) string {
	if s == "" || !hasPotentialVolumeToken(s) {
		return ""
	}
	s = norm.NFKC.String(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if m := cjkVolNumRe.FindStringSubmatch(s); m != nil {
		if n, ok := parseCJKOrArabicInt(m[1]); ok {
			return fmt.Sprintf("v:%d", n)
		}
		return "v:" + strings.ToLower(m[1])
	}
	if m := cjkPosBracketRe.FindStringSubmatch(s); m != nil {
		return "p:" + m[1]
	}
	if m := cjkPosUnitRe.FindStringSubmatch(s); m != nil {
		return "p:" + m[1]
	}
	if m := cjkPosTrailRe.FindStringSubmatch(s); m != nil {
		return "p:" + m[1]
	}
	if m := engVolRe.FindStringSubmatch(s); m != nil {
		if n, ok := parseRomanOrInt(m[1]); ok {
			return fmt.Sprintf("v:%d", n)
		}
		return "v:" + strings.ToLower(m[1])
	}
	if m := vTagRe.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return fmt.Sprintf("v:%d", n)
		}
	}
	if m := hashNoRe.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return fmt.Sprintf("v:%d", n)
		}
	}
	return ""
}

// splitFoldedTrailingNumber splits an already-folded alphanumeric string into (prefixWithLetter, numberValue, ok)
// without regex backtracking. Pure numbers (such as title "1984") have no letter in prefix and return ok = false.
func splitFoldedTrailingNumber(folded string) (stem string, num int, ok bool) {
	end := len(folded)
	if end == 0 || folded[end-1] < '0' || folded[end-1] > '9' {
		return "", 0, false
	}
	i := end
	for i > 0 && folded[i-1] >= '0' && folded[i-1] <= '9' {
		i--
	}
	digits := folded[i:end]
	trimmedDigits := strings.TrimLeft(digits, "0")
	if len(trimmedDigits) > 4 {
		return "", 0, false
	}
	prefix := folded[:i]
	hasLetter := false
	for _, r := range prefix {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return "", 0, false
	}
	if trimmedDigits == "" {
		return prefix, 0, true
	}
	n, err := strconv.Atoi(trimmedDigits)
	if err != nil {
		return "", 0, false
	}
	return prefix, n, true
}

// splitStemTrailingNumber splits a raw string into (normalizedLetterPrefix, numberValue, hasTrailingNum).
func splitStemTrailingNumber(s string) (stem string, num int, ok bool) {
	return splitFoldedTrailingNumber(store.FoldAlnumNFKC(s))
}

func filenameStem(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return strings.TrimSpace(base)
}

// ExtractVolumeBucketKey produces the canonical `|<vol>` discriminator used by `ScanDuplicates` ([R2-2])
// so multi-volume sets sharing an ISBN or series title land in per-volume O(N) hash buckets without truncation.
func ExtractVolumeBucketKey(title, normTitle string, seriesIndex *float64) string {
	if v := ExtractExplicitVolumeMarker(title); v != "" {
		return v
	}
	if seriesIndex != nil && !math.IsNaN(*seriesIndex) && !math.IsInf(*seriesIndex, 0) {
		return strconv.FormatFloat(*seriesIndex, 'g', -1, 64)
	}
	folded := normTitle
	if folded == "" {
		folded = store.FoldAlnumNFKC(title)
	}
	if stem, n, ok := splitFoldedTrailingNumber(folded); ok && stem != "" {
		return "t:" + strconv.Itoa(n)
	}
	return ""
}

// CleanEditionTitle strips known edition suffixes ("精校版", "插图版", "Revised Edition", ...) before normalizing.
func CleanEditionTitle(title string) string {
	if !mightContainEditionKeyword(title) {
		return store.NormWorkTitle(title)
	}
	cleaned := editionStripRe.ReplaceAllString(norm.NFKC.String(title), " ")
	return store.NormWorkTitle(cleaned)
}

func stripExplicitVolumeStem(s string) string {
	s = norm.NFKC.String(strings.TrimSpace(s))
	for _, re := range []*regexp.Regexp{cjkVolNumRe, cjkPosBracketRe, cjkPosUnitRe, cjkPosTrailRe, engVolRe, vTagRe, hashNoRe} {
		s = re.ReplaceAllString(s, " ")
	}
	return store.FoldAlnumNFKC(s)
}

// volumesCompatible enforces dual-source (title + original_filename) volume & box-set anti-swallowing guards ([R1-5]).
func volumesCompatible(candTitle, candFilename, workTitle string, workFiles []db.LibraryBook) bool {
	// 1. Compare explicit volume markers on titles.
	vtA := ExtractExplicitVolumeMarker(candTitle)
	vtB := ExtractExplicitVolumeMarker(workTitle)
	if vtA != vtB {
		return false
	}

	// 2. Compare shared-stem trailing numbers on titles (e.g. "火影忍者01" vs "火影忍者02", "三体1" vs "三体2").
	tStemA, tNumA, tHasA := splitStemTrailingNumber(candTitle)
	tStemB, tNumB, tHasB := splitStemTrailingNumber(workTitle)
	if tHasA && tHasB && tStemA == tStemB && tNumA != tNumB {
		return false
	}
	if tHasA != tHasB {
		baseOnly := store.FoldAlnumNFKC(candTitle)
		otherStem := tStemB
		if tHasA {
			baseOnly = store.FoldAlnumNFKC(workTitle)
			otherStem = tStemA
		}
		if baseOnly != "" && baseOnly == otherStem {
			return false
		}
	}

	// 3. Dual-source filename check against work title and every existing file of the candidate work.
	candStem := filenameStem(candFilename)
	vfCand := ExtractExplicitVolumeMarker(candStem)
	candBase := stripExplicitVolumeStem(candStem)
	fStemCand, fNumCand, fHasCand := splitStemTrailingNumber(candStem)
	normWorkTitle := store.NormWorkTitle(workTitle)

	if vfCand != "" && vtB != "" && vfCand != vtB {
		return false
	}

	for i := range workFiles {
		exStem := filenameStem(workFiles[i].OriginalFilename)
		vfEx := ExtractExplicitVolumeMarker(exStem)
		// Both filenames carry explicit volume markers that disagree (e.g. "OnePiece_v01" vs "OnePiece_v02", or "vol1" vs "vol2").
		if vfCand != "" && vfEx != "" && vfCand != vfEx {
			return false
		}
		// One filename carries an explicit volume marker on a non-empty book-name stem matching the other filename or work title
		// (e.g. "OnePiece.cbz" vs "OnePiece_v02.cbz").
		if (vfCand == "") != (vfEx == "") {
			exBase := stripExplicitVolumeStem(exStem)
			if vfCand != "" && candBase != "" && (candBase == exBase || candBase == normWorkTitle) {
				return false
			}
			if vfEx != "" && exBase != "" && (exBase == candBase || exBase == normWorkTitle) {
				return false
			}
		}
		fStemEx, fNumEx, fHasEx := splitStemTrailingNumber(exStem)
		if fHasCand && fHasEx && fStemCand != "" && fStemCand == fStemEx && fNumCand != fNumEx {
			return false
		}
	}
	return true
}

func workTypesCompatible(wtA, isbnA, wtB, isbnB string) bool {
	aWeb := wtA == string(model.WorkTypeWebnovel)
	bWeb := wtB == string(model.WorkTypeWebnovel)
	aPub := wtA == string(model.WorkTypePublished) || isbnA != ""
	bPub := wtB == string(model.WorkTypePublished) || isbnB != ""
	if (aWeb && bPub) || (bWeb && aPub) {
		return false
	}
	return true
}

// seriesCompatible enforces `[R1-5]` series_index & same-format guards.
func seriesCompatible(candFormat, candTitle, candSeries string, candIdx *float64, w *db.Work, wFiles []db.LibraryBook) bool {
	if candIdx != nil && w.SeriesIndex != nil {
		return *candIdx == *w.SeriesIndex
	}
	if (candIdx == nil) != (w.SeriesIndex == nil) {
		// Same-format files where one has series_index and the other does not (e.g. ComicInfo <Number>1</Number>
		// vs <Number>第2卷</Number>) MUST NEVER auto-merge!
		for i := range wFiles {
			if strings.EqualFold(wFiles[i].Format, candFormat) {
				return false
			}
		}
		// Cross-format: forbid when title equals series name (no per-volume distinction in title) or carries volume marker.
		if candIdx != nil {
			if candSeries != "" && store.NormWorkTitle(candTitle) == store.NormWorkTitle(candSeries) {
				return false
			}
		} else {
			if w.Series != "" && store.NormWorkTitle(w.Title) == store.NormWorkTitle(w.Series) {
				return false
			}
		}
		if ExtractExplicitVolumeMarker(candTitle) != "" || ExtractExplicitVolumeMarker(w.Title) != "" {
			return false
		}
	}
	return true
}

type ingestCandidate struct {
	format           string
	originalFilename string
	title            string
	normTitle        string
	normAuthor       string
	series           string
	seriesIndex      *float64
	isbn             string
	workType         string
}

// findAutoGroupWorkTx implements the conservative 5-gate auto-grouping algorithm inside the write transaction:
//  1. ISBN-13 exact match (non-webnovel, seriesCompatible, volumesCompatible, unique candidate == 1);
//  2. Normalized (norm_title, norm_author) exact match (both non-empty/non-blacklisted, non-conflicting ISBN &
//     workType, seriesCompatible, volumesCompatible, unique candidate == 1).
//
// Returns nil when no unique safe match exists so the caller creates a fresh work.
func findAutoGroupWorkTx(ctx context.Context, q *db.Queries, cand ingestCandidate) (*db.Work, []db.LibraryBook, error) {
	if cand.isbn != "" && cand.workType != string(model.WorkTypeWebnovel) {
		byISBN, err := q.GetWorksByISBN(ctx, cand.isbn)
		if err != nil {
			return nil, nil, err
		}
		filesByWork, err := loadLibraryFilesByWorksTx(ctx, q, byISBN)
		if err != nil {
			return nil, nil, err
		}
		var matched []db.Work
		var matchedFiles []db.LibraryBook
		for i := range byISBN {
			w := &byISBN[i]
			if w.WorkType == string(model.WorkTypeWebnovel) {
				continue
			}
			wFiles := filesByWork[w.ID]
			if !seriesCompatible(cand.format, cand.title, cand.series, cand.seriesIndex, w, wFiles) {
				continue
			}
			if !volumesCompatible(cand.title, cand.originalFilename, w.Title, wFiles) {
				continue
			}
			matched = append(matched, *w)
			if len(matched) == 1 {
				matchedFiles = wFiles
			}
		}
		if len(matched) == 1 {
			return &matched[0], matchedFiles, nil
		}
		if len(matched) > 1 {
			// Ambiguous multiple ISBN matches -> never guess, create a new work.
			return nil, nil, nil
		}
		// If len(byISBN) > 0 and all were rejected (e.g. box-set volumes sharing the same ISBN), do NOT fall through
		// unless norm_title/norm_author also passes every volume guard (which it won't if volumes conflict).
	}

	if cand.normTitle == "" || cand.normAuthor == "" {
		return nil, nil, nil
	}
	byNorm, err := q.GetWorksByNormTitleAuthor(ctx, db.GetWorksByNormTitleAuthorParams{
		NormTitle:  cand.normTitle,
		NormAuthor: cand.normAuthor,
	})
	if err != nil {
		return nil, nil, err
	}
	filesByWork, err := loadLibraryFilesByWorksTx(ctx, q, byNorm)
	if err != nil {
		return nil, nil, err
	}
	var matched []db.Work
	var matchedFiles []db.LibraryBook
	for i := range byNorm {
		w := &byNorm[i]
		// Two different non-empty ISBNs (e.g. 2nd ed vs 3rd ed) never auto-merge on ingest.
		if cand.isbn != "" && w.Isbn != "" && cand.isbn != w.Isbn {
			continue
		}
		if !workTypesCompatible(cand.workType, cand.isbn, w.WorkType, w.Isbn) {
			continue
		}
		wFiles := filesByWork[w.ID]
		if !seriesCompatible(cand.format, cand.title, cand.series, cand.seriesIndex, w, wFiles) {
			continue
		}
		if !volumesCompatible(cand.title, cand.originalFilename, w.Title, wFiles) {
			continue
		}
		matched = append(matched, *w)
		if len(matched) == 1 {
			matchedFiles = wFiles
		}
	}
	if len(matched) == 1 {
		return &matched[0], matchedFiles, nil
	}
	return nil, nil, nil
}

func loadLibraryFilesByWorksTx(ctx context.Context, q *db.Queries, works []db.Work) (map[string][]db.LibraryBook, error) {
	out := make(map[string][]db.LibraryBook, len(works))
	if len(works) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(works))
	for i := range works {
		ids = append(ids, works[i].ID)
	}
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		rows, err := q.ListLibraryBooksByWorks(ctx, ids[start:min(start+batch, len(ids))])
		if err != nil {
			return nil, err
		}
		for i := range rows {
			out[rows[i].WorkID] = append(out[rows[i].WorkID], rows[i])
		}
	}
	return out, nil
}

func parseRomanOrInt(s string) (int, bool) {
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return 0, false
	}
	val := map[rune]int{'I': 1, 'V': 5, 'X': 10, 'L': 50, 'C': 100, 'D': 500, 'M': 1000}
	total, prev := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		v, ok := val[rune(s[i])]
		if !ok {
			return 0, false
		}
		if v < prev {
			total -= v
		} else {
			total += v
			prev = v
		}
	}
	return total, total > 0
}

func parseCJKOrArabicInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	digits := map[rune]int{
		'零': 0, '〇': 0,
		'一': 1, '壹': 1,
		'二': 2, '两': 2, '贰': 2,
		'三': 3, '叁': 3,
		'四': 4, '肆': 4,
		'五': 5, '伍': 5,
		'六': 6, '陆': 6,
		'七': 7, '柒': 7,
		'八': 8, '捌': 8,
		'九': 9, '玖': 9,
	}
	units := map[rune]int{
		'十': 10, '拾': 10,
		'百': 100,
		'千': 1000,
	}
	// Pure digit-by-digit sequence like "一二" (12) vs unit-based "十二" (12)
	hasUnit := false
	for _, r := range s {
		if _, ok := units[r]; ok {
			hasUnit = true
			break
		}
	}
	if !hasUnit {
		val := 0
		count := 0
		for _, r := range s {
			d, ok := digits[r]
			if !ok {
				if unicode.IsDigit(r) {
					d = int(r - '0')
				} else {
					return 0, false
				}
			}
			val = val*10 + d
			count++
		}
		return val, count > 0
	}
	total, cur := 0, 0
	for _, r := range s {
		if d, ok := digits[r]; ok {
			cur = d
			continue
		}
		if u, ok := units[r]; ok {
			if cur == 0 {
				cur = 1
			}
			total += cur * u
			cur = 0
			continue
		}
		return 0, false
	}
	total += cur
	return total, total > 0
}
