package legado

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/dlclark/regexp2"
)

// ApplyReplaceRules purifies chapter text or title using enabled Legado ReplaceRules.
// Uses Go RE2 fast-path for standard patterns and falls back to regexp2 with a 50ms timeout.
func ApplyReplaceRules(text string, rules []ReplaceRule, isTitle bool, sourceScope string) string {
	out := text
	for _, r := range rules {
		if !r.IsEnabled || r.Pattern == "" {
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
		if !r.IsRegex {
			out = strings.ReplaceAll(out, r.Pattern, r.Replacement)
			continue
		}
		// Fast path: RE2 when pattern compiles cleanly and replacement has no backrefs.
		if !strings.ContainsAny(r.Replacement, `$\\`) {
			if re, err := regexp.Compile("(?m)" + r.Pattern); err == nil {
				out = re.ReplaceAllString(out, r.Replacement)
				continue
			}
		}
		// Fallback: regexp2 with strict timeout.
		re2, err := regexp2.Compile(r.Pattern, regexp2.Multiline)
		if err != nil {
			continue
		}
		timeout := 50 * time.Millisecond
		if r.TimeoutMs > 0 && r.TimeoutMs <= 500 {
			timeout = time.Duration(r.TimeoutMs) * time.Millisecond
		}
		re2.MatchTimeout = timeout
		if replaced, err := re2.Replace(out, r.Replacement, -1, -1); err == nil {
			out = replaced
		}
	}
	return out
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

// ParseReplaceRulesJSON imports either a single Legado ReplaceRule JSON object or array.
func ParseReplaceRulesJSON(raw []byte) ([]ReplaceRule, error) {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var list []ReplaceRule
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var single ReplaceRule
	if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
		return nil, err
	}
	return []ReplaceRule{single}, nil
}
