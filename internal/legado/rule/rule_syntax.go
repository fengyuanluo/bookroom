package rule

import "strings"

var xpathFunctionPrefixes = []string{
	"string(",
	"count(",
	"normalize-space(",
	"contains(",
	"starts-with(",
	"concat(",
	"substring(",
	"substring-before(",
	"substring-after(",
	"string-length(",
	"translate(",
	"not(",
	"boolean(",
	"number(",
	"sum(",
	"floor(",
	"ceiling(",
	"round(",
}

func isImplicitXPathRule(rule string) bool {
	trimmed := strings.TrimSpace(rule)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "./") {
		return true
	}
	if strings.HasPrefix(trimmed, "(") && strings.Contains(trimmed, "/") {
		return true
	}
	for _, fn := range xpathFunctionPrefixes {
		if strings.HasPrefix(trimmed, fn) {
			return true
		}
	}
	return false
}

func splitSecondaryRules(raw string) (steps []string, leadingForceDefault bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	if strings.HasPrefix(trimmed, "@@") {
		leadingForceDefault = true
		trimmed = strings.TrimSpace(trimmed[2:])
		if trimmed == "" {
			return []string{""}, true
		}
	}
	var out []string
	depth := 0
	inString := byte(0)
	escaped := false
	partStart := 0
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if escaped {
			escaped = false
			continue
		}
		if inString != 0 {
			if c == '\\' {
				escaped = true
			} else if c == inString {
				inString = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inString = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '#':
			if depth == 0 && i+1 < len(trimmed) && trimmed[i+1] == '#' {
				out = append(out, strings.TrimSpace(trimmed[partStart:]))
				return out, leadingForceDefault
			}
		case '@':
			if depth == 0 && i+1 < len(trimmed) && trimmed[i+1] == '@' {
				out = append(out, strings.TrimSpace(trimmed[partStart:i]))
				i++
				partStart = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(trimmed[partStart:]))
	return out, leadingForceDefault
}

func hasExplicitCSSExtractor(rule string) bool {
	body := strings.TrimSpace(rule)
	if idx := strings.Index(body, "##"); idx >= 0 {
		body = strings.TrimSpace(body[:idx])
	}
	if at := strings.LastIndex(body, "@"); at >= 0 {
		last := strings.TrimSpace(body[at+1:])
		switch last {
		case "text", "textNodes", "ownText", "html", "all":
			return true
		}
	}
	return false
}

func expandBalancedTemplates(
	input string,
	onGet func(key string) string,
	onExpr func(expr string) (string, error),
) (string, error) {
	if !strings.Contains(input, "{{") && !strings.Contains(strings.ToLower(input), "@get:{") {
		return input, nil
	}
	var b strings.Builder
	b.Grow(len(input))
	for i := 0; i < len(input); {
		if strings.HasPrefix(input[i:], "{{") {
			expr, next, closed := scanBalancedTemplateExpr(input, i+2)
			if !closed {
				b.WriteString(input[i:])
				return b.String(), nil
			}
			trimmed := strings.TrimSpace(expr)
			if match := getRulePattern.FindStringSubmatch(trimmed); len(match) == 2 && match[0] == trimmed {
				b.WriteString(onGet(strings.TrimSpace(match[1])))
				i = next
				continue
			}
			resolved := resolveGetTokens(trimmed, onGet)
			val, err := onExpr(resolved)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i = next
			continue
		}
		if hasPrefixIgnoreCase(input[i:], "@get:{") {
			if end := strings.IndexByte(input[i+6:], '}'); end >= 0 {
				key := strings.TrimSpace(input[i+6 : i+6+end])
				b.WriteString(onGet(key))
				i = i + 6 + end + 1
				continue
			}
		}
		b.WriteByte(input[i])
		i++
	}
	return b.String(), nil
}

func resolveGetTokens(text string, onGet func(key string) string) string {
	if !strings.Contains(strings.ToLower(text), "@get:{") {
		return text
	}
	return getRulePattern.ReplaceAllStringFunc(text, func(token string) string {
		match := getRulePattern.FindStringSubmatch(token)
		if len(match) != 2 || match[0] != token {
			return token
		}
		return onGet(strings.TrimSpace(match[1]))
	})
}

func scanBalancedTemplateExpr(input string, start int) (expr string, next int, closed bool) {
	braceDepth := 0
	inQuote := byte(0)
	escaped := false
	for i := start; i < len(input); i++ {
		c := input[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote != 0 {
			if c == '\\' {
				escaped = true
			} else if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inQuote = c
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
				continue
			}
			if i+1 < len(input) && input[i+1] == '}' {
				return input[start:i], i + 2, true
			}
		}
	}
	return "", len(input), false
}
