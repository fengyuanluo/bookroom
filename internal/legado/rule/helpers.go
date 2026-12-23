package rule

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"bookroom/internal/legado/rule/css"
	"bookroom/internal/legado/rule/jsonpath"
	"bookroom/internal/legado/rule/regex"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/legado/rule/xpath"
)

type parsedInput struct {
	raw       string
	json      any
	jsonOK    bool
	jsonErr   error
	css       *css.Adapter
	cssErr    error
	cssDone   bool
	xpath     *xpath.Adapter
	xpathErr  error
	xpathDone bool
}

func newParsedInput(raw string) *parsedInput {
	return &parsedInput{raw: raw}
}

func unwrapParsedInput(input any) any {
	if parsed, ok := input.(*parsedInput); ok {
		return parsed.raw
	}
	return input
}

func (p *parsedInput) jsonAdapter() (*jsonpath.Adapter, error) {
	if !p.jsonOK {
		var data any
		p.jsonErr = json.Unmarshal([]byte(p.raw), &data)
		p.json = data
		p.jsonOK = true
	}
	if p.jsonErr != nil {
		return nil, p.jsonErr
	}
	return jsonpath.NewFromData(p.json), nil
}

func (p *parsedInput) cssAdapter() (*css.Adapter, error) {
	if !p.cssDone {
		p.css, p.cssErr = css.New(p.raw)
		p.cssDone = true
	}
	return p.css, p.cssErr
}

func (p *parsedInput) xpathAdapter() (*xpath.Adapter, error) {
	if !p.xpathDone {
		p.xpath, p.xpathErr = xpath.New(p.raw)
		p.xpathDone = true
	}
	return p.xpath, p.xpathErr
}

func newCSSAdapter(input any) (*css.Adapter, error) {
	if selection, ok := input.(*goquery.Selection); ok {
		return css.NewFromSelection(selection), nil
	}
	if node, ok := input.(*html.Node); ok && node != nil {
		return css.NewFromSelection(goquery.NewDocumentFromNode(node).Selection), nil
	}
	if items, ok := input.([]any); ok {
		if sel := selectionFromAnySlice(items); sel != nil {
			return css.NewFromSelection(sel), nil
		}
	}
	if raw, ok := input.(map[string]any); ok {
		if selection, ok := raw["__selection"].(*goquery.Selection); ok {
			return css.NewFromSelection(selection), nil
		}
		if token, ok := raw["__selection"].(string); ok {
			if selection := SelectionFromToken(token); selection != nil {
				return css.NewFromSelection(selection), nil
			}
		}
	}
	if parsed, ok := input.(*parsedInput); ok {
		return parsed.cssAdapter()
	}
	return css.New(asString(input))
}

func selectionFromAnySlice(items []any) *goquery.Selection {
	var out *goquery.Selection
	for _, it := range items {
		var sel *goquery.Selection
		switch v := it.(type) {
		case *goquery.Selection:
			sel = v
		case *html.Node:
			if v != nil {
				sel = goquery.NewDocumentFromNode(v).Selection
			}
		case map[string]any:
			sel, _ = v["__selection"].(*goquery.Selection)
			if sel == nil {
				if token, ok := v["__selection"].(string); ok {
					sel = SelectionFromToken(token)
				}
			}
		}
		if sel == nil || sel.Length() == 0 {
			continue
		}
		if out == nil {
			out = sel
		} else {
			out = out.AddSelection(sel)
		}
	}
	return out
}

func parsedJSONAdapter(input any) (*jsonpath.Adapter, error) {
	switch value := input.(type) {
	case *parsedInput:
		return value.jsonAdapter()
	case map[string]any, []any, []map[string]any:
		return jsonpath.NewFromData(value), nil
	}
	return jsonpath.New(asString(input))
}

func parsedXPathAdapter(input any) (*xpath.Adapter, error) {
	if node, ok := input.(*html.Node); ok && node != nil {
		return xpath.NewFromNode(node), nil
	}
	if sel, ok := input.(*goquery.Selection); ok && sel != nil && len(sel.Nodes) > 0 {
		if len(sel.Nodes) == 1 {
			return xpath.NewFromNode(sel.Nodes[0]), nil
		}
		root := &html.Node{Type: html.DocumentNode}
		for _, n := range sel.Nodes {
			if n != nil {
				root.AppendChild(cloneHTMLNode(n))
			}
		}
		return xpath.NewFromNode(root), nil
	}
	if items, ok := input.([]any); ok {
		if sel := selectionFromAnySlice(items); sel != nil && len(sel.Nodes) > 0 {
			if len(sel.Nodes) == 1 {
				return xpath.NewFromNode(sel.Nodes[0]), nil
			}
			root := &html.Node{Type: html.DocumentNode}
			for _, n := range sel.Nodes {
				if n != nil {
					root.AppendChild(cloneHTMLNode(n))
				}
			}
			return xpath.NewFromNode(root), nil
		}
	}
	if parsed, ok := input.(*parsedInput); ok {
		return parsed.xpathAdapter()
	}
	return xpath.New(asString(input))
}

func cloneHTMLNode(n *html.Node) *html.Node {
	cp := &html.Node{
		Type:      n.Type,
		DataAtom:  n.DataAtom,
		Data:      n.Data,
		Namespace: n.Namespace,
		Attr:      append([]html.Attribute(nil), n.Attr...),
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		cp.AppendChild(cloneHTMLNode(c))
	}
	return cp
}

func isJSONInput(input any) bool {
	switch value := input.(type) {
	case map[string]any, []any, []map[string]any:
		return true
	case *parsedInput:
		return isJSONInputText(value.raw)
	default:
		return isJSONInputText(asString(input))
	}
}

func isJSONInputText(text string) bool {
	text = strings.TrimSpace(text)
	return (strings.HasPrefix(text, "{") && strings.HasSuffix(text, "}")) ||
		(strings.HasPrefix(text, "[") && strings.HasSuffix(text, "]"))
}

func isExplicitJSONPathRule(rule string) bool {
	trimmed := strings.TrimSpace(rule)
	if hasPrefixIgnoreCase(trimmed, "@json:") {
		trimmed = strings.TrimSpace(trimmed[6:])
	} else if strings.HasPrefix(trimmed, "@$") {
		trimmed = strings.TrimSpace(trimmed[1:])
	}
	return strings.HasPrefix(trimmed, "$")
}

func normalizeJSONRule(rule string) string {
	trimmed := strings.TrimSpace(rule)
	if hasPrefixIgnoreCase(trimmed, "@json:") {
		trimmed = strings.TrimSpace(trimmed[6:])
	} else if strings.HasPrefix(trimmed, "@$") {
		trimmed = strings.TrimSpace(trimmed[1:])
	}
	if trimmed == "" || strings.HasPrefix(trimmed, "$") || strings.HasPrefix(trimmed, "@") {
		if strings.HasPrefix(trimmed, "$.[") {
			return "$" + strings.TrimPrefix(trimmed, "$.")
		}
		return trimmed
	}
	if strings.HasPrefix(trimmed, "[") {
		return "$" + trimmed
	}
	if strings.HasPrefix(trimmed, ".[") {
		return "$" + strings.TrimPrefix(trimmed, ".")
	}
	if strings.HasPrefix(trimmed, ".") {
		return "$" + trimmed
	}
	return "$." + trimmed
}

func hasNonEmpty(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func splitTopLevelChain(rule string) ([]string, string, bool) {
	sep := ""
	for _, candidate := range []string{"||", "%%"} {
		if containsTopLevelSeparator(rule, candidate) {
			sep = candidate
			break
		}
	}
	if sep == "" || containsTopLevelSeparator(rule, "&&") {
		return nil, "", false
	}
	var parts []string
	depth := 0
	inString := false
	escaped := false
	partStart := 0
	for i := 0; i < len(rule); i++ {
		c := rule[i]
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
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case depth == 0 && !inString && partStart <= i && strings.HasPrefix(rule[i:], sep):
			parts = append(parts, rule[partStart:i])
			partStart = i + len(sep)
			i += len(sep) - 1
		}
	}
	parts = append(parts, rule[partStart:])
	if len(parts) <= 1 {
		return nil, "", false
	}
	return parts, sep, true
}

func containsTopLevelSeparator(rule, sep string) bool {
	depth := 0
	inString := false
	escaped := false
	for i := range rule {
		c := rule[i]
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
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case depth == 0 && !inString && strings.HasPrefix(rule[i:], sep):
			return true
		}
	}
	return false
}

func shouldShortCircuitTemplateRule(rule string) bool {
	lower := strings.ToLower(rule)
	return strings.Contains(rule, "{{") &&
		!strings.Contains(lower, "@get:{") &&
		!strings.Contains(lower, "@put:{") &&
		!strings.Contains(rule, "@@") &&
		!containsScriptRule(rule) &&
		!strings.Contains(rule, "##")
}

func containsScriptRule(rule string) bool {
	lower := strings.ToLower(rule)
	return strings.Contains(lower, "<js>") || strings.Contains(lower, "@js:")
}

func splitRegexChain(rule string) []string {
	parts := strings.Split(rule, "&&")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseJavaTimeFormatExpr(expr string) (string, bool) {
	expr = strings.TrimSpace(expr)
	if !strings.HasPrefix(expr, "java.timeFormat(") || !strings.HasSuffix(expr, ")") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "java.timeFormat("), ")")), true
}

func parseSingleQuotedCall(expr, name string) (string, bool) {
	expr = strings.TrimSpace(expr)
	prefix := name + "("
	if !strings.HasPrefix(expr, prefix) || !strings.HasSuffix(expr, ")") {
		return "", false
	}
	arg := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, prefix), ")"))
	if len(arg) >= 2 && ((arg[0] == '\'' && arg[len(arg)-1] == '\'') || (arg[0] == '"' && arg[len(arg)-1] == '"')) {
		return arg[1 : len(arg)-1], true
	}
	return "", false
}

func isRuleExpression(expr string) bool {
	return strings.HasPrefix(expr, "@") ||
		strings.HasPrefix(expr, "$.") ||
		strings.HasPrefix(expr, "$[") ||
		strings.HasPrefix(expr, "$..") ||
		isImplicitXPathRule(expr)
}

func scriptTemplateString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprint(v)
	default:
		return fmt.Sprint(v)
	}
}

func applyReplace(input any, step sourceRule) (any, error) {
	switch value := input.(type) {
	case []string:
		out := make([]string, 0, len(value))
		for _, item := range value {
			replaced, err := regex.Replace(item, step.replaceRegex, step.replacement, step.replaceFirst)
			if err != nil {
				return nil, err
			}
			out = append(out, replaced)
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(value))
		for _, item := range value {
			replaced, err := regex.Replace(asString(item), step.replaceRegex, step.replacement, step.replaceFirst)
			if err != nil {
				return nil, err
			}
			out = append(out, replaced)
		}
		return out, nil
	case string:
		return regex.Replace(value, step.replaceRegex, step.replacement, step.replaceFirst)
	default:
		return regex.Replace(asString(value), step.replaceRegex, step.replacement, step.replaceFirst)
	}
}

func asString(input any) string {
	switch value := input.(type) {
	case nil:
		return ""
	case *parsedInput:
		return value.raw
	case string:
		return value
	case []byte:
		return string(value)
	case []string:
		return strings.Join(value, "\n")
	case map[string]any, []any, map[string]string, []map[string]any:
		if raw, err := json.Marshal(value); err == nil {
			return string(raw)
		}
		return fmt.Sprint(value)
	default:
		return fmt.Sprint(value)
	}
}

func collapseScalarResult(input any) any {
	switch value := input.(type) {
	case []string:
		if len(value) == 1 {
			return value[0]
		}
		return strings.Join(value, "\n")
	case []any:
		if len(value) == 1 {
			return collapseScalarResult(value[0])
		}
		return strings.Join(stringList(value, true), "\n")
	default:
		return input
	}
}

func stringList(input any, normalizeCustomURL bool) []string {
	switch value := input.(type) {
	case nil:
		return nil
	case []string:
		return value
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil
		}
		if normalizeCustomURL {
			if parsed, ok := urlrule.ParseSingleCustom(trimmed); ok {
				return []string{parsed.String()}
			}
			lines := strings.Split(value, "\n")
			for i, line := range lines {
				if parsed, ok := urlrule.ParseSingleCustom(line); ok {
					lines[i] = parsed.String()
				}
			}
			return lines
		}
		return strings.Split(value, "\n")
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			s := asString(item)
			if normalizeCustomURL {
				if parsed, ok := urlrule.ParseSingleCustom(s); ok {
					s = parsed.String()
				}
			}
			out = append(out, s)
		}
		return out
	default:
		return []string{asString(value)}
	}
}

func groupsToAny(groups [][]string) []any {
	out := make([]any, 0, len(groups))
	for _, group := range groups {
		out = append(out, group)
	}
	return out
}

func nodesToAny[T any](nodes []T) []any {
	out := make([]any, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, node)
	}
	return out
}

func selectionToAny(selection *goquery.Selection) []any {
	var out []any
	selection.Each(func(_ int, item *goquery.Selection) {
		out = append(out, item)
	})
	return out
}
