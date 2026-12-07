package store

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var (
	// authorNationPrefixRe strips a leading bracketed 1-4 Han nationality/dynasty tag
	// ONLY when followed by a non-empty author body (preventing `【猫腻】` or `[忘语]` from being emptied).
	authorNationPrefixRe = regexp.MustCompile(`^[\[(（【〔［]\s*([\p{Han}]{1,4})\s*[\])）】〕］]\s*(.+)$`)

	titleBlacklist = map[string]bool{
		"未命名":      true,
		"新建文本文档":   true,
		"untitled": true,
		"unknown":  true,
		"noname":   true,
		"null":     true,
		"none":     true,
	}

	authorBlacklist = map[string]bool{
		"佚名":             true,
		"未知":             true,
		"未知作者":           true,
		"匿名":             true,
		"无名氏":            true,
		"多人":             true,
		"合集":             true,
		"本书编写组":          true,
		"unknown":        true,
		"unknownauthor":  true,
		"anonymous":      true,
		"various":        true,
		"variousauthors": true,
		"na":             true,
		"none":           true,
		"null":           true,
	}

	authorRoleOnly = map[string]bool{
		"著":  true,
		"编":  true,
		"译":  true,
		"编著": true,
		"主编": true,
		"原著": true,
		"整理": true,
		"校注": true,
		"绘":  true,
		"作":  true,
	}
)

// FoldAlnumNFKC applies Unicode NFKC normalization, lowercases, and keeps only letters and numbers.
func FoldAlnumNFKC(s string) string {
	s = strings.ToLower(norm.NFKC.String(strings.TrimSpace(s)))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NormWorkTitle computes the conservative normalized title stored in works.norm_title.
// Bracketed substrings such as (上)/(下) are intentionally preserved so multi-volume works do not collide.
// Placeholder titles return "" so they never participate in automatic grouping.
func NormWorkTitle(title string) string {
	n := FoldAlnumNFKC(title)
	if n == "" || titleBlacklist[n] {
		return ""
	}
	return n
}

// NormWorkAuthor computes the conservative normalized primary author stored in works.norm_author.
// Unknown/anonymous authors return "" so they never participate in automatic grouping.
func NormWorkAuthor(firstAuthor string) string {
	s := strings.TrimSpace(firstAuthor)
	if s == "" {
		return ""
	}
	if m := authorNationPrefixRe.FindStringSubmatch(s); m != nil {
		tail := FoldAlnumNFKC(m[2])
		if tail != "" {
			if authorRoleOnly[tail] {
				s = m[1]
			} else {
				s = m[2]
			}
		}
	}
	n := FoldAlnumNFKC(s)
	if n == "" || authorBlacklist[n] {
		return ""
	}
	return n
}

// NormWorkAuthorsJSON extracts the first author from a JSON string slice and normalizes it.
func NormWorkAuthorsJSON(authorsJSON string) string {
	if authorsJSON == "" || authorsJSON == "[]" {
		return ""
	}
	var authors []string
	if err := json.Unmarshal([]byte(authorsJSON), &authors); err != nil || len(authors) == 0 {
		return ""
	}
	return NormWorkAuthor(authors[0])
}

// NormalizeShelf trims a shelf path and collapses empty segments (" a//b/ " -> "a/b").
func NormalizeShelf(p string) string {
	parts := strings.Split(p, "/")
	out := parts[:0]
	for _, seg := range parts {
		if seg = strings.TrimSpace(seg); seg != "" {
			out = append(out, seg)
		}
	}
	return strings.Join(out, "/")
}
