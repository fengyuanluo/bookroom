package regex

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/dlclark/regexp2"

	"bookroom/internal/legado/rule/lru"
)

var ErrInvalidPattern = errors.New("invalid regex pattern")

const (
	patternCacheSize     = 512
	defaultRegexp2Timout = 50 * time.Millisecond
)

type Adapter struct {
	maxInputBytes int
}

type compiledPattern struct {
	std *regexp.Regexp
	re2 *regexp2.Regexp
}

type compileResult struct {
	pattern compiledPattern
	err     error
}

var patternCache = lru.New[string, compileResult](patternCacheSize)

func New(maxInputBytes int) *Adapter {
	return &Adapter{maxInputBytes: maxInputBytes}
}

func (a *Adapter) Element(input string, patterns ...string) ([]string, error) {
	if a.maxInputBytes > 0 && len(input) > a.maxInputBytes {
		input = input[:a.maxInputBytes]
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	current := input
	for i, pattern := range patterns {
		re, err := compilePattern(pattern)
		if err != nil {
			return nil, err
		}
		matches, err := re.FindAllStringSubmatch(current)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, nil
		}
		if i == len(patterns)-1 {
			return normalizeGroups(matches[0]), nil
		}
		var b strings.Builder
		for _, match := range matches {
			b.WriteString(match[0])
		}
		current = b.String()
	}
	return nil, nil
}

func (a *Adapter) Elements(input string, patterns ...string) ([][]string, error) {
	if a.maxInputBytes > 0 && len(input) > a.maxInputBytes {
		input = input[:a.maxInputBytes]
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	current := input
	for i, pattern := range patterns {
		re, err := compilePattern(pattern)
		if err != nil {
			return nil, err
		}
		matches, err := re.FindAllStringSubmatch(current)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return [][]string{}, nil
		}
		if i == len(patterns)-1 {
			out := make([][]string, 0, len(matches))
			for _, match := range matches {
				out = append(out, normalizeGroups(match))
			}
			return out, nil
		}
		var b strings.Builder
		for _, match := range matches {
			b.WriteString(match[0])
		}
		current = b.String()
	}
	return [][]string{}, nil
}

// Replace applies regex replacement using Legado ##regex##replacement### semantics.
func Replace(input, pattern, replacement string, firstOnly bool) (string, error) {
	re, err := compilePattern(pattern)
	if err != nil {
		if firstOnly {
			return replacement, nil
		}
		return strings.ReplaceAll(input, pattern, replacement), nil
	}
	return re.Replace(input, replacement, firstOnly)
}

func MatchString(pattern, value string) (bool, error) {
	re, err := compilePattern(pattern)
	if err != nil {
		return false, err
	}
	if re.std != nil {
		return re.std.MatchString(value), nil
	}
	return re.re2.MatchString(value)
}

func normalizeGroups(groups []string) []string {
	out := make([]string, len(groups))
	copy(out, groups)
	return out
}

func compilePattern(pattern string) (compiledPattern, error) {
	result := patternCache.GetOrCompute(pattern, func() compileResult {
		if re, err := regexp.Compile(pattern); err == nil {
			return compileResult{pattern: compiledPattern{std: re}}
		}
		re, err := regexp2.Compile(pattern, regexp2.None)
		if err != nil {
			return compileResult{err: errors.Join(ErrInvalidPattern, err)}
		}
		re.MatchTimeout = defaultRegexp2Timout
		return compileResult{pattern: compiledPattern{re2: re}}
	})
	return result.pattern, result.err
}

func (p compiledPattern) FindAllStringSubmatch(input string) ([][]string, error) {
	if p.std != nil {
		return p.std.FindAllStringSubmatch(input, -1), nil
	}
	match, err := p.re2.FindStringMatch(input)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for match != nil {
		out = append(out, regexp2Groups(match))
		match, err = p.re2.FindNextMatch(match)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p compiledPattern) Replace(input, replacement string, firstOnly bool) (string, error) {
	if p.std != nil {
		if !firstOnly {
			return p.std.ReplaceAllString(input, escapeLiteralDollar(replacement)), nil
		}
		loc := p.std.FindStringIndex(input)
		if loc == nil {
			return "", nil
		}
		return p.replaceFirstStd(input[loc[0]:loc[1]], replacement), nil
	}
	if !firstOnly {
		return p.re2.Replace(input, replacement, 0, -1)
	}
	match, err := p.re2.FindStringMatch(input)
	if err != nil {
		return "", err
	}
	if match == nil {
		return "", nil
	}
	return p.re2.Replace(match.String(), replacement, 0, 1)
}

func (p compiledPattern) replaceFirstStd(text, replacement string) string {
	loc := p.std.FindStringSubmatchIndex(text)
	if loc == nil {
		return text
	}
	expanded := p.std.ExpandString(nil, escapeLiteralDollar(replacement), text, loc)
	return text[:loc[0]] + string(expanded) + text[loc[1]:]
}

func escapeLiteralDollar(replacement string) string {
	if !strings.Contains(replacement, "$") {
		return replacement
	}
	var b strings.Builder
	b.Grow(len(replacement) + 4)
	for i := 0; i < len(replacement); i++ {
		if replacement[i] != '$' {
			b.WriteByte(replacement[i])
			continue
		}
		rest := replacement[i+1:]
		if strings.HasPrefix(rest, "$") ||
			(len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9') ||
			(len(rest) > 0 && (rest[0] == '_' || rest[0] >= 'a' && rest[0] <= 'z' || rest[0] >= 'A' && rest[0] <= 'Z')) ||
			strings.HasPrefix(rest, "{") {
			b.WriteByte('$')
			continue
		}
		b.WriteString("$$")
	}
	return b.String()
}

func regexp2Groups(match *regexp2.Match) []string {
	groups := make([]string, 0, match.GroupCount())
	for i := range match.GroupCount() {
		group := match.GroupByNumber(i)
		if group == nil {
			groups = append(groups, "")
			continue
		}
		groups = append(groups, group.String())
	}
	return groups
}
