package regex

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/dlclark/regexp2"

	"bookroom/internal/legado/rule/lru"
)

var ErrInvalidPattern = errors.New("invalid regex pattern")

const (
	patternCacheSize       = 512
	defaultRegexp2Timout   = 50 * time.Millisecond
	defaultMaxRegexMatches = 50_000
)

type Adapter struct {
	maxInputBytes int
	maxMatches    int
	ctx           context.Context
}

type compiledPattern struct {
	std *regexp.Regexp
	re2 *regexp2.Regexp
}

type compileResult struct {
	pattern compiledPattern
	err     error
}

var patternCache = lru.NewWithLimits[string, compileResult](patternCacheSize, 4<<20, func(k string, _ compileResult) int64 {
	return int64(len(k))*4 + 256
})

const (
	maxPatternBytes     = 64 << 10
	maxReplaceOutBytes  = 16 << 20
	maxReplacementBytes = 64 << 10
)

var ErrReplaceTooLarge = errors.New("regex replacement output exceeds limit")

func replaceOutputCap(inputLen int) int {
	capBytes := inputLen*4 + (64 << 10)
	if capBytes > maxReplaceOutBytes {
		capBytes = maxReplaceOutBytes
	}
	if capBytes < inputLen {
		capBytes = inputLen
	}
	return capBytes
}

func New(maxInputBytes int) *Adapter {
	return &Adapter{maxInputBytes: maxInputBytes, maxMatches: defaultMaxRegexMatches}
}

func NewWithContext(ctx context.Context, maxInputBytes int) *Adapter {
	return &Adapter{maxInputBytes: maxInputBytes, maxMatches: defaultMaxRegexMatches, ctx: ctx}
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
		matches, err := a.findAllStringSubmatch(re, current)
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
		matches, err := a.findAllStringSubmatch(re, current)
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

func (a *Adapter) findAllStringSubmatch(re compiledPattern, input string) ([][]string, error) {
	ctx := a.ctx
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	maxMatches := a.maxMatches
	if maxMatches <= 0 {
		maxMatches = defaultMaxRegexMatches
	}
	if re.std != nil {
		locs := re.std.FindAllStringSubmatchIndex(input, maxMatches)
		out := make([][]string, 0, len(locs))
		for i, loc := range locs {
			if i&63 == 0 && ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			groups := make([]string, len(loc)/2)
			for g := range groups {
				start, end := loc[2*g], loc[2*g+1]
				if start >= 0 && end >= 0 && start <= end && end <= len(input) {
					groups[g] = input[start:end]
				}
			}
			out = append(out, groups)
		}
		return out, nil
	}
	match, err := re.re2.FindStringMatch(input)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for match != nil {
		if len(out) >= maxMatches {
			break
		}
		if len(out)&63 == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		out = append(out, regexp2Groups(match))
		match, err = re.re2.FindNextMatch(match)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Replace applies regex replacement using Legado ##regex##replacement### semantics.
func Replace(input, pattern, replacement string, firstOnly bool) (string, error) {
	re, err := compilePattern(pattern)
	if err != nil {
		if firstOnly {
			return input, nil
		}
		if len(replacement) > maxReplacementBytes {
			return input, ErrReplaceTooLarge
		}
		count := strings.Count(input, pattern)
		if pattern != "" && len(input)+count*(len(replacement)-len(pattern)) > replaceOutputCap(len(input)) {
			return input, ErrReplaceTooLarge
		}
		return strings.ReplaceAll(input, pattern, replacement), nil
	}
	return re.Replace(input, replacement, firstOnly)
}

func MatchString(pattern, value string) (bool, error) {
	return MatchStringCtx(context.Background(), pattern, value)
}

func MatchStringCtx(ctx context.Context, pattern, value string) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	re, err := compilePattern(pattern)
	if err != nil {
		return false, err
	}
	if re.std != nil {
		return re.std.MatchString(value), nil
	}
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			rem := time.Until(dl)
			if rem <= 0 {
				return false, context.DeadlineExceeded
			}
			if rem < defaultRegexp2Timout {
				// Avoid mutating cached *regexp2.Regexp concurrently; compile a local instance with remaining budget.
				localRe, cerr := regexp2.Compile(pattern, regexp2.None)
				if cerr != nil {
					return false, errors.Join(ErrInvalidPattern, cerr)
				}
				localRe.MatchTimeout = rem
				return localRe.MatchString(value)
			}
		}
	}
	return re.re2.MatchString(value)
}

func normalizeGroups(groups []string) []string {
	out := make([]string, len(groups))
	copy(out, groups)
	return out
}

func compilePattern(pattern string) (compiledPattern, error) {
	if len(pattern) > maxPatternBytes {
		return compiledPattern{}, ErrInvalidPattern
	}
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

func (p compiledPattern) Replace(input, replacement string, firstOnly bool) (string, error) {
	if len(replacement) > maxReplacementBytes {
		return input, ErrReplaceTooLarge
	}
	outCap := replaceOutputCap(len(input))
	if p.std != nil {
		hasBackref := strings.Contains(replacement, "$")
		if firstOnly {
			loc := p.std.FindStringSubmatchIndex(input)
			if loc == nil {
				return input, nil
			}
			expanded := replacement
			if hasBackref {
				expanded = expandStdReplacement(p.std, input, loc, replacement)
			}
			if len(input)-(loc[1]-loc[0])+len(expanded) > outCap {
				return input, ErrReplaceTooLarge
			}
			return input[:loc[0]] + expanded + input[loc[1]:], nil
		}
		if hasBackref {
			locs := p.std.FindAllStringSubmatchIndex(input, -1)
			if len(locs) == 0 {
				return input, nil
			}
			var b strings.Builder
			b.Grow(min(len(input), outCap))
			last := 0
			for _, loc := range locs {
				b.WriteString(input[last:loc[0]])
				expanded := expandStdReplacement(p.std, input, loc, replacement)
				if b.Len()+len(expanded)+(len(input)-loc[1]) > outCap {
					return input, ErrReplaceTooLarge
				}
				b.WriteString(expanded)
				last = loc[1]
			}
			b.WriteString(input[last:])
			return b.String(), nil
		}
		var tooLarge bool
		var out string
		outLen := len(input)
		func() {
			defer func() {
				if r := recover(); r != nil {
					if r == ErrReplaceTooLarge {
						tooLarge = true
						return
					}
					panic(r)
				}
			}()
			out = p.std.ReplaceAllStringFunc(input, func(match string) string {
				outLen += len(replacement) - len(match)
				if outLen < 0 || outLen > outCap {
					panic(ErrReplaceTooLarge)
				}
				return replacement
			})
		}()
		if tooLarge {
			return input, ErrReplaceTooLarge
		}
		return out, nil
	}
	estimated := len(input)
	count := -1
	if firstOnly {
		count = 1
	}
	var panicErr error
	out, err := func() (out string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == ErrReplaceTooLarge {
					panicErr = ErrReplaceTooLarge
					return
				}
				panic(recovered)
			}
		}()
		return p.re2.ReplaceFunc(input, func(match regexp2.Match) string {
			// regexp2 expands $refs itself only in Replace; in
			// ReplaceFunc we must expand. Reuse the same $-expansion
			// the std path gets via ExpandString semantics for $1/${1}.
			expanded := expandReplacement(match, replacement)
			estimated += len(expanded) - len(match.String())
			if estimated > outCap {
				panic(ErrReplaceTooLarge)
			}
			return expanded
		}, 0, count)
	}()
	if panicErr != nil {
		return input, panicErr
	}
	if err != nil {
		return input, err
	}
	if len(out) > outCap {
		return input, ErrReplaceTooLarge
	}
	return out, nil
}

func expandStdReplacement(re *regexp.Regexp, input string, loc []int, replacement string) string {
	if !strings.Contains(replacement, "$") {
		return replacement
	}
	groupCount := len(loc) / 2
	groupVal := func(idx int) string {
		if idx < 0 || idx >= groupCount {
			return ""
		}
		s, e := loc[2*idx], loc[2*idx+1]
		if s < 0 || e < 0 || s > e || e > len(input) {
			return ""
		}
		return input[s:e]
	}
	var b strings.Builder
	b.Grow(len(replacement))
	for i := 0; i < len(replacement); i++ {
		if replacement[i] != '$' || i+1 >= len(replacement) {
			b.WriteByte(replacement[i])
			continue
		}
		next := replacement[i+1]
		switch {
		case next == '$':
			b.WriteByte('$')
			i++
		case next == '&':
			b.WriteString(groupVal(0))
			i++
		case next >= '0' && next <= '9':
			num, j := 0, i+1
			for j < len(replacement) && replacement[j] >= '0' && replacement[j] <= '9' {
				num = num*10 + int(replacement[j]-'0')
				j++
			}
			b.WriteString(groupVal(num))
			i = j - 1
		case next == '{':
			end := strings.IndexByte(replacement[i+2:], '}')
			if end < 0 {
				b.WriteByte('$')
				continue
			}
			name := replacement[i+2 : i+2+end]
			if idx := re.SubexpIndex(name); idx >= 0 {
				b.WriteString(groupVal(idx))
			} else if n, ok := parseAllDigits(name); ok {
				b.WriteString(groupVal(n))
			}
			i = i + 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

func parseAllDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func expandReplacement(match regexp2.Match, replacement string) string {
	if !strings.Contains(replacement, "$") {
		return replacement
	}
	var b strings.Builder
	for i := 0; i < len(replacement); i++ {
		if replacement[i] != '$' || i+1 >= len(replacement) {
			b.WriteByte(replacement[i])
			continue
		}
		next := replacement[i+1]
		switch {
		case next == '$':
			b.WriteByte('$')
			i++
		case next == '&':
			b.WriteString(match.String())
			i++
		case next >= '0' && next <= '9':
			num, j := 0, i+1
			for j < len(replacement) && replacement[j] >= '0' && replacement[j] <= '9' {
				num = num*10 + int(replacement[j]-'0')
				j++
			}
			if group := match.GroupByNumber(num); group != nil {
				b.WriteString(group.String())
			}
			i = j - 1
		case next == '{':
			end := strings.IndexByte(replacement[i+2:], '}')
			if end < 0 {
				b.WriteByte('$')
				continue
			}
			name := replacement[i+2 : i+2+end]
			if group := match.GroupByName(name); group != nil {
				b.WriteString(group.String())
			}
			i = i + 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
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
