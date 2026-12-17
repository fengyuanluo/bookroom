package legado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dlclark/regexp2"

	"bookroom/internal/legado/rule/lru"
)

// Replace-rule bounds (F-11). These run in the MAIN process (serial
// service), outside worker isolation, so every dimension is capped:
// rule count, pattern/replacement size, cumulative time, and output
// expansion. Compiled patterns are cached byte-weighted instead of being
// recompiled per chapter.
const (
	maxReplaceRules          = 200
	maxReplacePatternBytes   = 8 << 10
	maxReplaceReplBytes      = 64 << 10
	maxReplaceInputBytes     = 16 << 20
	maxReplaceOutputBytes    = 16 << 20
	replaceRulesTotalBudget  = 2 * time.Second
	replaceCompileCacheBytes = 4 << 20
)

type compiledReplace struct {
	std *regexp.Regexp
	re2 *regexp2.Regexp
	err error
}

var replaceCompileCache = lru.NewWithLimits[string, compiledReplace](
	512, replaceCompileCacheBytes,
	func(pattern string, _ compiledReplace) int64 { return int64(len(pattern))*4 + 256 },
)

func compileReplacePattern(pattern string) compiledReplace {
	return compileReplacePatternMode(pattern, false)
}

func compileReplacePatternMode(pattern string, forceRegexp2 bool) compiledReplace {
	key := pattern
	if forceRegexp2 {
		key = "\x00re2\x00" + pattern
	}
	return replaceCompileCache.GetOrCompute(key, func() compiledReplace {
		if !forceRegexp2 {
			if re, err := regexp.Compile("(?m)" + pattern); err == nil {
				return compiledReplace{std: re}
			}
		}
		re2, err := regexp2.Compile(pattern, regexp2.Multiline)
		if err != nil {
			return compiledReplace{err: err}
		}
		re2.MatchTimeout = 50 * time.Millisecond
		return compiledReplace{re2: re2}
	})
}

var errReplaceBudget = errors.New("replace rules budget exceeded")

// ApplyReplaceRules purifies chapter text or title using enabled Legado
// ReplaceRules, with a hard cumulative budget. Prefer
// ApplyReplaceRulesContext so HTTP cancellation stops the work.
func ApplyReplaceRules(text string, rules []ReplaceRule, isTitle bool, sourceScope string) string {
	return ApplyReplaceRulesContext(context.Background(), text, rules, isTitle, sourceScope)
}

// ApplyReplaceRulesContext is ApplyReplaceRules with ctx cancellation and
// a cumulative deadline across the whole rule set (previously each rule
// got its own per-match timeout and the set could burn minutes in the
// main process, uncancellable). On budget exhaustion the text processed
// so far is returned; a rule that would expand output beyond the cap is
// skipped rather than allocating unboundedly.
func ApplyReplaceRulesContext(ctx context.Context, text string, rules []ReplaceRule, isTitle bool, sourceScope string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, replaceRulesTotalBudget)
	defer cancel()
	if len(text) > maxReplaceInputBytes {
		text = text[:maxReplaceInputBytes]
	}
	out := text
	applied := 0
	for _, r := range rules {
		if applied >= maxReplaceRules {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if !r.IsEnabled || r.Pattern == "" {
			continue
		}
		if len(r.Pattern) > maxReplacePatternBytes || len(r.Replacement) > maxReplaceReplBytes {
			continue
		}
		if isTitle && !r.ScopeTitle {
			continue
		}
		if !isTitle && !r.ScopeContent {
			continue
		}
		if !ruleMatchesScope(r, sourceScope) {
			continue
		}
		applied++
		outCap := replaceOutputCap(len(out))
		if !r.IsRegex {
			if replaced, ok := boundedLiteralReplace(out, r.Pattern, r.Replacement, outCap); ok {
				out = replaced
			}
			continue
		}
		compiled := compileReplacePattern(r.Pattern)
		if compiled.err != nil {
			continue
		}
		// RE2 fast path only when replacement has no backrefs (existing
		// semantics); otherwise regexp2 expands $1 etc.
		if compiled.std != nil && !strings.ContainsAny(r.Replacement, `$\\`) {
			if replaced, ok := boundedStdReplace(ctx, compiled.std, out, r.Replacement, outCap); ok {
				out = replaced
			}
			continue
		}
		re2 := compiled.re2
		if re2 == nil {
			// Pattern is RE2-valid but replacement needs backrefs:
			// compile the regexp2 form (cached under a distinct key).
			re2 = compileReplacePatternMode(r.Pattern, true).re2
			if re2 == nil {
				continue
			}
		}
		timeout := 50 * time.Millisecond
		if r.TimeoutMs > 0 && r.TimeoutMs <= 500 {
			timeout = time.Duration(r.TimeoutMs) * time.Millisecond
		}
		if replaced, ok := boundedRegexp2Replace(ctx, re2, out, r.Replacement, timeout, outCap); ok {
			out = replaced
		}
	}
	return out
}

func replaceOutputCap(inputLen int) int {
	capBytes := inputLen*4 + (64 << 10)
	if capBytes > maxReplaceOutputBytes {
		capBytes = maxReplaceOutputBytes
	}
	if capBytes < inputLen {
		capBytes = inputLen
	}
	return capBytes
}

func boundedLiteralReplace(text, pattern, replacement string, outCap int) (string, bool) {
	if pattern == "" {
		return text, true
	}
	count := strings.Count(text, pattern)
	if count == 0 {
		return text, true
	}
	outLen := len(text) + count*(len(replacement)-len(pattern))
	if outLen < 0 || outLen > outCap {
		return text, false
	}
	return strings.ReplaceAll(text, pattern, replacement), true
}

func boundedStdReplace(ctx context.Context, re *regexp.Regexp, text, replacement string, outCap int) (out string, ok bool) {
	if ctx.Err() != nil {
		return text, false
	}
	// Use stdlib's incremental ReplaceAllStringFunc (no upfront
	// FindAllStringIndex slice) and enforce outCap/ctx inside the callback.
	// Track the exact final output length: len(text) plus per-replacement delta.
	outLen := len(text)
	defer func() {
		if r := recover(); r != nil {
			if r == errReplaceBudget {
				out, ok = text, false
				return
			}
			panic(r)
		}
	}()
	out = re.ReplaceAllStringFunc(text, func(match string) string {
		if ctx.Err() != nil {
			panic(errReplaceBudget)
		}
		outLen += len(replacement) - len(match)
		if outLen < 0 || outLen > outCap {
			panic(errReplaceBudget)
		}
		return replacement
	})
	if ctx.Err() != nil {
		return text, false
	}
	return out, true
}

// boundedRegexp2Replace runs regexp2 replacement match-by-match via
// ReplaceFunc so cumulative deadline and output size are checked during
// the replacement, not just per match. The evaluator panics with a
// sentinel to abort before an oversized expansion is materialized;
// MatchTimeout still bounds each individual match attempt. Cached
// patterns carry the default 50ms MatchTimeout; a rule asking for a
// different timeout gets a fresh compile so the shared cached Regexp is
// never mutated concurrently.
func boundedRegexp2Replace(ctx context.Context, re2 *regexp2.Regexp, text, replacement string, timeout time.Duration, outCap int) (out string, ok bool) {
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		return text, false
	}
	if timeout != 50*time.Millisecond {
		fresh, err := regexp2.Compile(re2.String(), regexp2.Multiline)
		if err != nil {
			return text, false
		}
		fresh.MatchTimeout = timeout
		re2 = fresh
	}

	estimated := len(text)
	matches := 0
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered == errReplaceBudget {
				out, ok = text, false
				return
			}
			panic(recovered)
		}
	}()
	replaced, err := re2.ReplaceFunc(text, func(match regexp2.Match) string {
		matches++
		if matches&63 == 0 && ctx.Err() != nil {
			panic(errReplaceBudget)
		}
		expanded := expandRegexp2Replacement(match, replacement)
		estimated += len(expanded) - len(match.String())
		if estimated > outCap {
			panic(errReplaceBudget)
		}
		return expanded
	}, -1, -1)
	if err != nil {
		return text, false
	}
	if len(replaced) > outCap {
		return text, false
	}
	return replaced, true
}

// expandRegexp2Replacement expands $1/${name}/$$ in replacement for one
// match, mirroring regexp2 replacement semantics for the common forms.
func expandRegexp2Replacement(match regexp2.Match, replacement string) string {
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
			num := 0
			j := i + 1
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
			} else if num, err := parseSmallInt(name); err == nil {
				if group := match.GroupByNumber(num); group != nil {
					b.WriteString(group.String())
				}
			}
			i = i + 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

func parseSmallInt(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, nil
}

func ruleMatchesScope(r ReplaceRule, sourceScope string) bool {
	if ex := strings.TrimSpace(r.ExcludeScope); ex != "" && sourceScope != "" {
		for _, tok := range strings.Split(ex, ",") {
			if t := strings.TrimSpace(tok); t != "" && strings.Contains(sourceScope, t) {
				return false
			}
		}
	}
	sc := strings.TrimSpace(r.Scope)
	if sc == "" || sourceScope == "" {
		return true
	}
	for _, tok := range strings.Split(sc, ",") {
		if t := strings.TrimSpace(tok); t != "" && strings.Contains(sourceScope, t) {
			return true
		}
	}
	return false
}

// ParseReplaceRulesJSON imports either a single Legado ReplaceRule JSON
// object or array, enforcing count/size bounds (F-11).
func ParseReplaceRulesJSON(raw []byte) ([]ReplaceRule, error) {
	trimmed := strings.TrimSpace(string(raw))
	var list []ReplaceRule
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, err
		}
	} else {
		var single ReplaceRule
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil, err
		}
		list = []ReplaceRule{single}
	}
	if len(list) > 1000 {
		return nil, fmt.Errorf("replace rules count %d exceeds limit 1000", len(list))
	}
	for i, r := range list {
		if len(r.Pattern) > maxReplacePatternBytes {
			return nil, fmt.Errorf("replace rule %d pattern exceeds %d bytes", i, maxReplacePatternBytes)
		}
		if len(r.Replacement) > maxReplaceReplBytes {
			return nil, fmt.Errorf("replace rule %d replacement exceeds %d bytes", i, maxReplaceReplBytes)
		}
	}
	return list, nil
}
