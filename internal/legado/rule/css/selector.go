package css

import (
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"bookroom/internal/legado/rule/parser"
	"bookroom/internal/legado/rule/regex"
)

func extractPseudoIndexes(selector string) (string, []selectorIndexExpr, bool) {
	if !strings.Contains(selector, ":") {
		return selector, nil, false
	}
	var exprs []selectorIndexExpr
	cleaned := pseudoClassPattern.ReplaceAllStringFunc(selector, func(token string) string {
		match := pseudoClassPattern.FindStringSubmatch(token)
		if len(match) != 3 {
			return token
		}
		n, err := strconv.Atoi(match[2])
		if err != nil {
			return token
		}
		switch match[1] {
		case "eq":
			exprs = append(exprs, selectorIndexExpr{single: &n})
		case "gt":
			start := n + 1
			exprs = append(exprs, selectorIndexExpr{rng: &selectorRange{start: &start}})
		case "lt":
			end := n - 1
			exprs = append(exprs, selectorIndexExpr{rng: &selectorRange{end: &end}})
		}
		return ""
	})
	if len(exprs) == 0 {
		return selector, nil, false
	}
	return strings.TrimSpace(cleaned), exprs, true
}

func findSelection(root *goquery.Selection, selector string) (*goquery.Selection, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return emptySelection(root), nil
	}
	pseudo, exprs, hasPseudo := extractPseudoIndexes(selector)
	if hasPseudo && pseudo == "" {
		pseudo = selector
	}
	parsed := parseSelector(pseudo)
	selected, err := selectRule(root, parsed.beforeRule)
	if err != nil {
		return nil, err
	}
	if selected.Length() == 0 {
		return selected, nil
	}
	if hasPseudo {
		for _, expr := range exprs {
			indexes := expandSingleSelectorIndex(expr, selected.Length())
			if len(indexes) == 0 {
				return emptySelection(selected), nil
			}
			var out *goquery.Selection
			for _, idx := range indexes {
				item := selected.Eq(idx)
				if out == nil {
					out = item
				} else {
					out = out.AddSelection(item)
				}
			}
			selected = out
		}
	}
	return applySelectorIndexes(selected, parsed), nil
}

func selectRule(root *goquery.Selection, rule string) (*goquery.Selection, error) {
	rule = strings.TrimSpace(rule)
	if hasSelectorKeyword(rule) {
		return selectBase(root, rule)
	}
	parts, err := parser.Split(rule, ",")
	if err != nil || len(parts.Steps) <= 1 {
		return selectBase(root, rule)
	}
	var nodes []*html.Node
	for _, step := range parts.Steps {
		part := strings.TrimSpace(step.Raw)
		if part == "" {
			continue
		}
		selected, err := findSelection(root, part)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, selected.Nodes...)
	}
	return emptySelection(root).AddNodes(sortDocumentOrder(nodes)...), nil
}

func selectBase(root *goquery.Selection, rule string) (*goquery.Selection, error) {
	rule = strings.TrimSpace(rule)
	if head, _, _ := strings.Cut(rule, "."); rule == "" || strings.EqualFold(head, "children") {
		return root.ChildrenMatcher(matchAnyElement), nil
	}
	if parsed := parseRegexAttrSelectors(rule); parsed.ok {
		broad, err := compileMatcher(parsed.broadRule)
		if err != nil {
			return nil, err
		}
		selected := root.FindMatcher(broad)
		return withSelfMatches(root, filterSelectionByRegexAttrs(selected, parsed.filters), parsed.broadRule)
	}
	var selected *goquery.Selection
	switch {
	case strings.HasPrefix(strings.ToLower(rule), "class."):
		m, err := compileMatcher(selectorTokenWithIndex(rule, 6, true))
		if err != nil {
			return nil, err
		}
		selected = root.FindMatcher(m)
	case strings.HasPrefix(strings.ToLower(rule), "tag."):
		m, err := compileMatcher(selectorTokenWithIndex(rule, 4, false))
		if err != nil {
			return nil, err
		}
		selected = root.FindMatcher(m)
	case strings.HasPrefix(strings.ToLower(rule), "id."):
		m, err := compileMatcher("#" + strings.TrimSpace(rule[3:]))
		if err != nil {
			return nil, err
		}
		selected = root.FindMatcher(m)
	case strings.HasPrefix(strings.ToLower(rule), "text."):
		return filterDeepestTextMatch(root, strings.TrimSpace(rule[5:])), nil
	default:
		m, err := compileMatcher(rule)
		if err != nil {
			return nil, err
		}
		selected = root.FindMatcher(m)
	}
	return withSelfMatches(root, selected, rule)
}

func withSelfMatches(root, selected *goquery.Selection, rule string) (*goquery.Selection, error) {
	if selected != nil && selected.Length() > 0 {
		return selected, nil
	}
	m, err := compileMatcher(rule)
	if err != nil {
		return nil, err
	}
	self := root.FilterMatcher(m)
	if self.Length() > 0 {
		return self, nil
	}
	return selected, nil
}

func parseSelector(rule string) parsedSelector {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return parsedSelector{beforeRule: rule, mode: ' '}
	}
	return parsedCache.GetOrCompute(rule, func() parsedSelector {
		if rule[len(rule)-1] == ']' {
			if out, ok := parseBracketSelector(rule); ok {
				return out
			}
		}
		if out, ok := parseLegacySelector(rule); ok {
			return out
		}
		return parsedSelector{beforeRule: rule, mode: ' '}
	})
}

func parseRegexAttrSelectors(rule string) regexAttrSelectors {
	return regexAttrCache.GetOrCompute(rule, func() regexAttrSelectors {
		if !regexAttrSelectorPattern.MatchString(rule) {
			return regexAttrSelectors{broadRule: rule}
		}
		var filters []regexAttrFilter
		replaced := regexAttrSelectorPattern.ReplaceAllStringFunc(rule, func(token string) string {
			match := regexAttrSelectorPattern.FindStringSubmatch(token)
			if len(match) != 3 {
				return token
			}
			attr := strings.TrimSpace(match[1])
			pattern := strings.Trim(strings.TrimSpace(match[2]), `"'`)
			filters = append(filters, regexAttrFilter{attr: attr, pattern: pattern})
			return "[" + attr + "]"
		})
		return regexAttrSelectors{filters: filters, broadRule: replaced, ok: true}
	})
}

func filterSelectionByRegexAttrs(selection *goquery.Selection, filters []regexAttrFilter) *goquery.Selection {
	if selection == nil || len(filters) == 0 {
		return selection
	}
	var out *goquery.Selection
	selection.Each(func(_ int, item *goquery.Selection) {
		for _, filter := range filters {
			value, ok := item.Attr(filter.attr)
			if !ok {
				return
			}
			matched, err := regex.MatchString(filter.pattern, value)
			if err != nil || !matched {
				return
			}
		}
		if out == nil {
			out = item
		} else {
			out = out.AddSelection(item)
		}
	})
	if out == nil {
		return emptySelection(selection)
	}
	return out
}

func parseBracketSelector(rule string) (parsedSelector, bool) {
	parsed := parsedSelector{beforeRule: rule, mode: ' '}
	rus := strings.TrimSpace(rule)
	length := len(rus) - 1
	digits := ""
	curMinus := false
	var curRange []*int
	for length--; length >= 0; length-- {
		ch := rus[length]
		if ch == ' ' {
			continue
		}
		if ch >= '0' && ch <= '9' {
			digits = string(ch) + digits
			continue
		}
		if ch == '-' {
			curMinus = true
			continue
		}
		curInt := parseOptionalIndex(digits, curMinus)
		switch ch {
		case ':':
			curRange = append(curRange, curInt)
		default:
			if len(curRange) == 0 {
				if curInt == nil {
					return parsedSelector{beforeRule: rule, mode: ' '}, false
				}
				value := *curInt
				parsed.indexes = append(parsed.indexes, selectorIndexExpr{single: &value})
			} else {
				step := 1
				if len(curRange) == 2 && curRange[0] != nil {
					step = *curRange[0]
				}
				parsed.indexes = append(parsed.indexes, selectorIndexExpr{rng: &selectorRange{
					start: curInt,
					end:   curRange[len(curRange)-1],
					step:  step,
				}})
				curRange = nil
			}
			if ch == '!' {
				parsed.mode = '!'
				for length > 0 {
					length--
					if rus[length] != ' ' {
						ch = rus[length]
						break
					}
				}
			} else {
				parsed.mode = '.'
			}
			if ch == '[' {
				parsed.beforeRule = strings.TrimSpace(rus[:length])
				parsed.hasIndex = true
				return parsed, true
			}
			if ch != ',' {
				return parsedSelector{beforeRule: rule, mode: ' '}, false
			}
		}
		digits = ""
		curMinus = false
	}
	return parsedSelector{beforeRule: rule, mode: ' '}, false
}

func parseLegacySelector(rule string) (parsedSelector, bool) {
	parsed := parsedSelector{beforeRule: rule, mode: ' '}
	rus := strings.TrimSpace(rule)
	digits := ""
	curMinus := false
	for length := len(rus) - 1; length >= 0; length-- {
		ch := rus[length]
		if ch == ' ' {
			continue
		}
		if ch >= '0' && ch <= '9' {
			digits = string(ch) + digits
			continue
		}
		if ch == '-' {
			curMinus = true
			continue
		}
		if ch != '!' && ch != '.' && ch != ':' {
			return parsedSelector{beforeRule: rule, mode: ' '}, false
		}
		if digits == "" {
			return parsedSelector{beforeRule: rule, mode: ' '}, false
		}
		value := parseOptionalIndex(digits, curMinus)
		if value == nil {
			return parsedSelector{beforeRule: rule, mode: ' '}, false
		}
		parsed.defaultIndexes = append(parsed.defaultIndexes, *value)
		if ch != ':' {
			parsed.mode = rune(ch)
			parsed.beforeRule = strings.TrimSpace(rus[:length])
			parsed.hasIndex = true
			return parsed, true
		}
		digits = ""
		curMinus = false
	}
	return parsedSelector{beforeRule: rule, mode: ' '}, false
}
