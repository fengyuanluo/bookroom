package rule

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"bookroom/internal/legado/rule/lru"
)

type sourceRule struct {
	rule            string
	mode            Mode
	replaceRegex    string
	replacement     string
	replaceFirst    bool
	putMap          []putEntry
	raw             string
	hasEval         bool
	literal         bool
	expanded        bool
	secondarySource bool
}

type putEntry struct {
	Key   string
	Value string
}

var (
	putPrefix       = []byte{'@', 'p', 'u', 't', ':'}
	getRulePattern  = regexp.MustCompile(`(?i)@get:\{([^}]+?)\}`)
	evalRulePattern = regexp.MustCompile(`(?is)@get:\{[^}]+?\}|\{\{[\w\W]*?\}\}`)
	jsonTplPattern  = regexp.MustCompile(`(?s)\{\$(\.[^{}]+?)\}`)
)

const sourceRuleCacheSize = 1024

var sourceRuleCache = lru.NewWithLimits[sourceRuleCacheKey, []sourceRule](sourceRuleCacheSize, 4<<20, func(k sourceRuleCacheKey, v []sourceRule) int64 {
	return int64(len(k.rule))*2 + int64(len(v))*256
})

type sourceRuleCacheKey struct {
	rule string
}

func splitSourceRules(rule string) []sourceRule {
	if len(rule) > 64<<10 {
		return parseSourceRules(rule) // oversized rules are never retained
	}
	return sourceRuleCache.GetOrCompute(sourceRuleCacheKey{rule: rule}, func() []sourceRule {
		return parseSourceRules(rule)
	})
}

func parseSourceRules(rule string) []sourceRule {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	mode := ModeDefault
	if strings.HasPrefix(rule, ":") {
		mode = ModeRegex
		rule = strings.TrimPrefix(rule, ":")
	}
	return splitEmbeddedJSRules(rule, mode)
}

func hasPrefixIgnoreCase(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := range prefix {
		a := s[i]
		b := prefix[i]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

func hasSuffixIgnoreCase(s, suffix string) bool {
	if len(s) < len(suffix) {
		return false
	}
	offset := len(s) - len(suffix)
	for i := range suffix {
		a := s[offset+i]
		b := suffix[i]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

func parseSourceRule(raw string, mode Mode, forceDefault bool) sourceRule {
	rule := strings.TrimSpace(raw)
	switch {
	case mode == ModeRegex:
	case hasPrefixIgnoreCase(rule, "@js:"):
		mode = ModeJS
		rule = strings.TrimSpace(rule[4:])
	case hasPrefixIgnoreCase(rule, "<js>") && hasSuffixIgnoreCase(rule, "</js>"):
		mode = ModeJS
		rule = strings.TrimSpace(rule[4 : len(rule)-5])
	case hasPrefixIgnoreCase(rule, "@xpath:"):
		mode = ModeXPath
		rule = strings.TrimSpace(rule[7:])
	case hasPrefixIgnoreCase(rule, "@css:"):
		rule = strings.TrimSpace(rule[5:])
	case hasPrefixIgnoreCase(rule, "@json:"):
		mode = ModeJSON
		rule = strings.TrimSpace(rule[6:])
	case strings.HasPrefix(rule, "@$.") || strings.HasPrefix(rule, "@$["):
		mode = ModeJSON
		rule = strings.TrimSpace(rule[1:])
	case strings.HasPrefix(rule, "$.") || strings.HasPrefix(rule, "$["):
		mode = ModeJSON
	case !forceDefault && isImplicitXPathRule(rule):
		mode = ModeXPath
	case strings.HasPrefix(rule, "@@"):
		rule = strings.TrimPrefix(rule, "@@")
	}
	putMap := parsePutRules(rule)
	rule = removePutBlocks(rule)
	step := sourceRule{mode: mode, putMap: putMap, raw: rule}
	if loc := evalRulePattern.FindStringIndex(rule); loc != nil {
		step.hasEval = true
		step.literal = loc[0] == 0 || !strings.Contains(rule[:loc[0]], "##")
	}
	step.splitReplace(rule)
	return step
}

func (s *sourceRule) splitReplace(rule string) {
	parts := strings.Split(rule, "##")
	s.rule = strings.TrimSpace(parts[0])
	s.replaceRegex, s.replacement, s.replaceFirst = "", "", false
	if len(parts) > 1 {
		s.replaceRegex = parts[1]
	}
	if len(parts) > 2 {
		s.replacement = parts[2]
	}
	if len(parts) > 3 {
		s.replaceFirst = true
	}
}

func indexIgnoreCaseASCII(s, sub string) int {
	if len(sub) == 0 {
		return 0
	}
	if len(sub) > len(s) {
		return -1
	}
	limit := len(s) - len(sub)
	for i := 0; i <= limit; i++ {
		if hasPrefixIgnoreCase(s[i:], sub) {
			return i
		}
	}
	return -1
}

func splitEmbeddedJSRules(rule string, mode Mode) []sourceRule {
	var out []sourceRule
	start := 0
	for {
		jsStart := indexIgnoreCaseASCII(rule[start:], "<js>")
		atJSStart := indexIgnoreCaseASCII(rule[start:], "@js:")
		if jsStart < 0 && atJSStart < 0 {
			break
		}
		useAtJS := false
		relStart := jsStart
		if relStart < 0 || (atJSStart >= 0 && atJSStart < relStart) {
			relStart = atJSStart
			useAtJS = true
		}
		absStart := start + relStart
		if absStart > start {
			if raw := strings.TrimSpace(rule[start:absStart]); raw != "" {
				appendSecondarySourceRules(&out, raw, mode)
			}
		}
		if useAtJS {
			scriptText := strings.TrimSpace(rule[absStart+4:])
			if scriptText != "" {
				out = append(out, parseSourceRule("@js:"+scriptText, mode, false))
			}
			return out
		}
		bodyStart := absStart + len("<js>")
		endRel := indexIgnoreCaseASCII(rule[bodyStart:], "</js>")
		if endRel < 0 {
			if raw := strings.TrimSpace(rule[absStart:]); raw != "" {
				appendSecondarySourceRules(&out, raw, mode)
			}
			return out
		}
		bodyEnd := bodyStart + endRel
		scriptText := strings.TrimSpace(rule[bodyStart:bodyEnd])
		if scriptText != "" {
			out = append(out, parseSourceRule("<js>"+scriptText+"</js>", mode, false))
		}
		start = bodyEnd + len("</js>")
	}
	if raw := strings.TrimSpace(rule[start:]); raw != "" {
		appendSecondarySourceRules(&out, raw, mode)
	}
	return out
}

func appendSecondarySourceRules(out *[]sourceRule, raw string, mode Mode) {
	if mode != ModeDefault {
		*out = append(*out, parseSourceRule(raw, mode, false))
		return
	}
	parts, forceFirstDefault := splitSecondaryRules(raw)
	for i, part := range parts {
		step := parseSourceRule(part, mode, i == 0 && forceFirstDefault)
		if i < len(parts)-1 {
			step.secondarySource = true
		}
		*out = append(*out, step)
	}
}

func parsePutRules(rule string) []putEntry {
	blocks := scanPutBlocks(rule)
	if len(blocks) == 0 {
		return nil
	}
	out := make([]putEntry, 0, len(blocks))
	for _, block := range blocks {
		for _, entry := range parseRuleObjectOrdered(block) {
			replaced := false
			for i := range out {
				if out[i].Key == entry.Key {
					out[i].Value = entry.Value
					replaced = true
					break
				}
			}
			if !replaced {
				out = append(out, entry)
			}
		}
	}
	return out
}

func scanPutBlocks(rule string) []string {
	var blocks []string
	for i := 0; i < len(rule); {
		if !hasPutPrefix(rule[i:]) {
			i++
			continue
		}
		start := i + len(putPrefix)
		for start < len(rule) && (rule[start] == ' ' || rule[start] == '\t') {
			start++
		}
		if start >= len(rule) || rule[start] != '{' {
			i = start
			continue
		}
		content, next := consumeBalancedBraces(rule, start+1)
		blocks = append(blocks, content)
		i = next
	}
	return blocks
}

func hasPutPrefix(s string) bool {
	return len(s) >= len(putPrefix) &&
		s[0] == '@' &&
		(s[1] == 'p' || s[1] == 'P') &&
		(s[2] == 'u' || s[2] == 'U') &&
		(s[3] == 't' || s[3] == 'T') &&
		s[4] == ':'
}

func consumeBalancedBraces(rule string, pos int) (string, int) {
	start := pos
	depth := 1
	for pos < len(rule) {
		r, width := utf8.DecodeRuneInString(rule[pos:])
		if r == utf8.RuneError && width == 0 {
			width = 1
		}
		pos += width
		switch r {
		case '\\':
			if pos < len(rule) {
				_, w := utf8.DecodeRuneInString(rule[pos:])
				if w == 0 {
					w = 1
				}
				pos += w
			}
		case '\'', '"':
			for pos < len(rule) {
				q, qw := utf8.DecodeRuneInString(rule[pos:])
				if q == utf8.RuneError && qw == 0 {
					qw = 1
				}
				pos += qw
				if q == r {
					break
				}
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return rule[start : pos-1], pos
			}
		}
	}
	return rule[start:], pos
}

func parseRuleObjectOrdered(raw string) []putEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	strict := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &strict); err == nil {
		out := make([]putEntry, 0, len(strict))
		for _, key := range objectKeyOrder(raw) {
			if value, ok := strict[key]; ok {
				out = append(out, putEntry{Key: key, Value: value})
			}
		}
		return out
	}
	if strings.HasPrefix(raw, "{") {
		if content, ok := balancedOuterBraces(raw); ok {
			raw = content
		}
	}
	var out []putEntry
	for _, part := range splitLooseObjectParts(raw) {
		key, value, ok := cutLooseKeyValue(part)
		if !ok {
			continue
		}
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if key != "" {
			out = append(out, putEntry{Key: key, Value: value})
		}
	}
	return out
}

func balancedOuterBraces(raw string) (string, bool) {
	content, next := consumeBalancedBraces(raw, 1)
	if next != len(raw) {
		return "", false
	}
	return content, true
}

func cutLooseKeyValue(part string) (string, string, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := range part {
		c := part[i]
		if escaped {
			escaped = false
			continue
		}
		switch {
		case c == '\\' && inString:
			escaped = true
		case c == '"' || c == '\'':
			if c == '"' || !inString {
				inString = !inString
			}
		case c == '{':
			depth++
		case c == '}':
			depth--
		case c == ':' && depth == 0 && !inString:
			return part[:i], part[i+1:], true
		}
	}
	return "", "", false
}

func objectKeyOrder(raw string) []string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "{") || !strings.HasSuffix(raw, "}") {
		return nil
	}
	raw = raw[1 : len(raw)-1]
	var keys []string
	inString := false
	escaped := false
	partStart := 0
	for i := range raw {
		c := raw[i]
		if escaped {
			escaped = false
			continue
		}
		switch {
		case c == '\\' && inString:
			escaped = true
		case c == '"':
			inString = !inString
		case c == ',' && !inString:
			if key := decodeJSONKey(raw[partStart:i]); key != "" {
				keys = append(keys, key)
			}
			partStart = i + 1
		}
	}
	if key := decodeJSONKey(raw[partStart:]); key != "" {
		keys = append(keys, key)
	}
	return keys
}

func decodeJSONKey(part string) string {
	part = strings.TrimSpace(part)
	key, _, ok := strings.Cut(part, ":")
	if !ok {
		key = part
	}
	key = strings.TrimSpace(key)
	var decoded string
	if err := json.Unmarshal([]byte(key), &decoded); err != nil {
		return strings.Trim(key, `"'`)
	}
	return decoded
}

func splitLooseObjectParts(raw string) []string {
	var parts []string
	depth := 0
	inString := false
	escaped := false
	partStart := 0
	for i := range raw {
		c := raw[i]
		if escaped {
			escaped = false
			continue
		}
		switch {
		case c == '\\' && inString:
			escaped = true
		case c == '"' || c == '\'':
			if c == '"' || !inString {
				inString = !inString
			}
		case c == '{':
			depth++
		case c == '}':
			depth--
		case c == ',' && depth == 0 && !inString:
			parts = append(parts, raw[partStart:i])
			partStart = i + 1
		}
	}
	return append(parts, raw[partStart:])
}

func removePutBlocks(rule string) string {
	for {
		start, end := findPutBlock(rule)
		if end == 0 {
			return rule
		}
		rule = rule[:start] + rule[end:]
	}
}

func findPutBlock(rule string) (start, end int) {
	for i := range rule {
		if !hasPutPrefix(rule[i:]) {
			continue
		}
		bodyStart := i + len(putPrefix)
		for bodyStart < len(rule) && (rule[bodyStart] == ' ' || rule[bodyStart] == '\t') {
			bodyStart++
		}
		if bodyStart >= len(rule) || rule[bodyStart] != '{' {
			continue
		}
		_, next := consumeBalancedBraces(rule, bodyStart+1)
		return i, next
	}
	return 0, 0
}
