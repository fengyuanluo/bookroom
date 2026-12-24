package legado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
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

func compileReplacePatternMode(pattern string, forceRegexp2 bool, timeout time.Duration) compiledReplace {
	if timeout <= 0 || timeout > 500*time.Millisecond {
		timeout = 50 * time.Millisecond
	}
	if !forceRegexp2 {
		// Try linear-time RE2 first (cached by pattern alone; timeout is governed by ctx).
		// Only fall back to regexp2 if RE2 cannot compile the pattern.
		cached := replaceCompileCache.GetOrCompute(pattern, func() compiledReplace {
			if re, err := regexp.Compile("(?m)" + pattern); err == nil {
				return compiledReplace{std: re}
			}
			re2, err := regexp2.Compile(pattern, regexp2.Multiline)
			if err != nil {
				return compiledReplace{err: err}
			}
			re2.MatchTimeout = 50 * time.Millisecond
			return compiledReplace{re2: re2}
		})
		if cached.std != nil || cached.err != nil || timeout == 50*time.Millisecond {
			return cached
		}
	}
	// Distinct cache key for explicit regexp2 mode or non-default rule MatchTimeout.
	// MatchTimeout is immutable after compile so cached *regexp2.Regexp instances
	// can be safely shared across concurrent chapter worker goroutines.
	key := fmt.Sprintf("\x00re2:%d\x00%s", timeout.Milliseconds(), pattern)
	return replaceCompileCache.GetOrCompute(key, func() compiledReplace {
		re2, err := regexp2.Compile(pattern, regexp2.Multiline)
		if err != nil {
			return compiledReplace{err: err}
		}
		re2.MatchTimeout = timeout
		return compiledReplace{re2: re2}
	})
}

type compiledReplaceStep struct {
	isRegex     bool
	pattern     string
	replacement string
	std         *regexp.Regexp
	re2         *regexp2.Regexp
}

// ReplacePlan is an immutable, pre-filtered and pre-compiled sequence of Legado
// ReplaceRules ready to be applied concurrently across chapters of a book with
// zero per-chapter URL parsing, unescaping, or cache locking.
type ReplacePlan struct {
	steps []compiledReplaceStep
}

// Empty reports whether the plan contains no applicable rules.
func (p *ReplacePlan) Empty() bool {
	return p == nil || len(p.steps) == 0
}

// CompileReplacePlan filters and compiles rules once for a given (isTitle, sourceScope).
// The returned plan is safe for concurrent ApplyContext calls from multiple goroutines.
func CompileReplacePlan(rules []ReplaceRule, isTitle bool, sourceScope string) *ReplacePlan {
	if len(rules) == 0 {
		return &ReplacePlan{}
	}
	steps := make([]compiledReplaceStep, 0, min(len(rules), maxReplaceRules))
	applied := 0
	for _, r := range rules {
		if applied >= maxReplaceRules {
			break
		}
		if !r.IsEnabled || r.Pattern == "" {
			continue
		}
		if isScriptReplacement(r.Replacement) {
			// Replace rules run in the main process outside the JS worker sandbox;
			// skip @js:/<js> replacement rules rather than injecting raw JS source into chapters (S6-02/E1-01).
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
		if !r.IsRegex {
			steps = append(steps, compiledReplaceStep{
				isRegex:     false,
				pattern:     r.Pattern,
				replacement: r.Replacement,
			})
			continue
		}
		timeout := 50 * time.Millisecond
		if r.TimeoutMs > 0 && r.TimeoutMs <= 500 {
			timeout = time.Duration(r.TimeoutMs) * time.Millisecond
		}
		repl := unescapeRegexReplacement(r.Replacement)
		needsBackrefs := strings.Contains(repl, "$")
		compiled := compileReplacePatternMode(r.Pattern, needsBackrefs, timeout)
		if compiled.err != nil {
			continue
		}
		if compiled.std != nil && !needsBackrefs {
			steps = append(steps, compiledReplaceStep{
				isRegex:     true,
				replacement: repl,
				std:         compiled.std,
			})
			continue
		}
		if compiled.re2 == nil {
			continue
		}
		steps = append(steps, compiledReplaceStep{
			isRegex:     true,
			replacement: repl,
			re2:         compiled.re2,
		})
	}
	return &ReplacePlan{steps: steps}
}

// ApplyContext applies the pre-compiled ReplacePlan to text under ctx cancellation
// and the per-chapter replaceRulesTotalBudget cap. Safe for concurrent calls.
func (p *ReplacePlan) ApplyContext(ctx context.Context, text string) string {
	if p == nil || len(p.steps) == 0 || text == "" {
		return text
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, replaceRulesTotalBudget)
	defer cancel()
	if len(text) > maxReplaceInputBytes {
		text = text[:maxReplaceInputBytes]
	}
	out := text
	for i := range p.steps {
		if ctx.Err() != nil {
			break
		}
		step := &p.steps[i]
		outCap := replaceOutputCap(len(out))
		if !step.isRegex {
			if replaced, ok := boundedLiteralReplace(out, step.pattern, step.replacement, outCap); ok {
				out = replaced
			}
			continue
		}
		if step.std != nil {
			if replaced, ok := boundedStdReplace(ctx, step.std, out, step.replacement, outCap); ok {
				out = replaced
			}
			continue
		}
		if step.re2 != nil {
			if replaced, ok := boundedRegexp2Replace(ctx, step.re2, out, step.replacement, outCap); ok {
				out = replaced
			}
		}
	}
	return out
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
	return CompileReplacePlan(rules, isTitle, sourceScope).ApplyContext(ctx, text)
}

func isScriptReplacement(repl string) bool {
	trimmed := strings.TrimSpace(repl)
	if len(trimmed) < 4 {
		return false
	}
	lower := strings.ToLower(trimmed[:4])
	return lower == "@js:" || lower == "<js>"
}

// unescapeRegexReplacement interprets standard escape sequences (\n, \r, \t, \\)
// in regex replacement strings while preserving unknown escapes and $ backreferences.
func unescapeRegexReplacement(repl string) string {
	if !strings.Contains(repl, `\`) {
		return repl
	}
	var b strings.Builder
	b.Grow(len(repl))
	for i := 0; i < len(repl); i++ {
		if repl[i] != '\\' || i+1 >= len(repl) {
			b.WriteByte(repl[i])
			continue
		}
		switch repl[i+1] {
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		case '\\':
			b.WriteByte('\\')
			i++
		default:
			b.WriteByte(repl[i])
		}
	}
	return b.String()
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
// re2.MatchTimeout (immutable after compile, <=500ms) bounds each
// individual match attempt without recompiling the regex when the
// remaining chapter deadline shrinks below 50ms.
func boundedRegexp2Replace(ctx context.Context, re2 *regexp2.Regexp, text, replacement string, outCap int) (out string, ok bool) {
	if ctx.Err() != nil {
		return text, false
	}
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline && !time.Now().Before(deadline) {
		return text, false
	}

	estimated := len(text)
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
		if ctx.Err() != nil || (hasDeadline && time.Now().After(deadline)) {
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
	sourceScope = strings.TrimSpace(sourceScope)
	sc := strings.TrimSpace(r.Scope)
	ex := strings.TrimSpace(r.ExcludeScope)
	if sc == "" && ex == "" {
		return true
	}
	candidates, hosts := parseScopeCandidates(sourceScope)
	if ex != "" && sourceScope != "" {
		for _, tok := range splitScopeTokens(ex) {
			if scopeTokenMatches(tok, candidates, hosts) {
				return false
			}
		}
	}
	if sc == "" {
		return true
	}
	if sourceScope == "" {
		return false
	}
	for _, tok := range splitScopeTokens(sc) {
		if scopeTokenMatches(tok, candidates, hosts) {
			return true
		}
	}
	return false
}

func splitScopeTokens(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseScopeCandidates(sourceScope string) (candidates []string, hosts []string) {
	if sourceScope == "" {
		return nil, nil
	}
	addCand := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			candidates = append(candidates, s)
		}
	}
	addHost := func(h string) {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	addCand(sourceScope)
	for _, part := range splitScopeTokens(sourceScope) {
		addCand(part)
		if u, err := url.Parse(part); err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
			addHost(u.Hostname())
			addCand(strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host))
		} else if !strings.ContainsAny(part, " /\\") && strings.Contains(part, ".") {
			addHost(part)
		}
	}
	return candidates, hosts
}

func scopeTokenMatches(tok string, candidates, hosts []string) bool {
	tokLower := strings.ToLower(strings.TrimSpace(tok))
	if tokLower == "" {
		return false
	}
	for _, c := range candidates {
		if c == tokLower {
			return true
		}
	}
	if u, err := url.Parse(tokLower); err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") {
		origin := u.Scheme + "://" + u.Host
		tokHost := strings.TrimSuffix(u.Hostname(), ".")
		for _, c := range candidates {
			if c == origin || strings.HasPrefix(c, tokLower+"/") || strings.HasPrefix(c, tokLower+"?") {
				return true
			}
		}
		for _, h := range hosts {
			if h == tokHost {
				return true
			}
		}
		return false
	}
	if !strings.ContainsAny(tokLower, " /\\") && strings.Contains(tokLower, ".") {
		dom := strings.TrimPrefix(strings.TrimSuffix(tokLower, "."), ".")
		for _, h := range hosts {
			if h == dom || strings.HasSuffix(h, "."+dom) {
				return true
			}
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
