package css

import (
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

func filterDeepestTextMatch(root *goquery.Selection, needle string) *goquery.Selection {
	matchedNodes := collectTextMatches(root.Nodes, needle)
	if len(matchedNodes) == 0 {
		return emptySelection(root)
	}
	matchedSet := make(map[*html.Node]struct{}, len(matchedNodes))
	for _, node := range matchedNodes {
		matchedSet[node] = struct{}{}
	}
	hasDeeper := make(map[*html.Node]struct{}, len(matchedNodes))
	for _, node := range matchedNodes {
		for parent := node.Parent; parent != nil; parent = parent.Parent {
			if _, ok := matchedSet[parent]; ok {
				hasDeeper[parent] = struct{}{}
			}
		}
	}
	var out *goquery.Selection
	for _, node := range matchedNodes {
		if _, ok := hasDeeper[node]; ok {
			continue
		}
		sel := goquery.NewDocumentFromNode(node).Selection
		if out == nil {
			out = sel
		} else {
			out = out.AddSelection(sel)
		}
	}
	if out == nil {
		return emptySelection(root)
	}
	return out
}

func collectTextMatches(nodes []*html.Node, needle string) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			if child.Type != html.ElementNode {
				continue
			}
			if nodeOwnTextContains(child, needle) {
				out = append(out, child)
			}
			walk(child)
		}
	}
	for _, n := range nodes {
		if n.Type == html.DocumentNode {
			walk(n)
		}
	}
	return out
}

func nodeOwnTextContains(node *html.Node, needle string) bool {
	var parts []string
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			if text := strings.TrimSpace(child.Data); text != "" {
				parts = append(parts, text)
			}
		}
	}
	if len(parts) == 0 {
		return false
	}
	if len(parts) == 1 {
		return strings.Contains(parts[0], needle)
	}
	return strings.Contains(strings.Join(parts, " "), needle)
}

func trimLeadingAt(rule string) string {
	rule = strings.TrimSpace(rule)
	for strings.HasPrefix(rule, "@") {
		rule = strings.TrimSpace(strings.TrimPrefix(rule, "@"))
	}
	return rule
}

func trimCSSPrefix(rule string) string {
	rule = strings.TrimSpace(rule)
	if strings.HasPrefix(strings.ToLower(rule), "@css:") {
		rule = strings.TrimSpace(rule[5:])
	}
	return rule
}

func selectorTokenWithIndex(raw string, nameOffset int, asClass bool) string {
	segments := strings.Split(strings.TrimSpace(raw[nameOffset:]), ".")
	name := segments[0]
	out := name
	for _, segment := range segments[1:] {
		if !selectorIndexSegmentRe.MatchString(segment) {
			break
		}
		out += "." + segment
	}
	if asClass {
		classes := strings.Fields(name)
		if len(classes) > 1 {
			cascadiaSelector := "." + strings.Join(classes, ".")
			if out != name {
				cascadiaSelector += strings.TrimPrefix(out, name)
			}
			return cascadiaSelector
		}
		return "." + out
	}
	if idx := strings.IndexAny(name, " \t"); idx >= 0 {
		out = name[:idx] + strings.TrimPrefix(out, name)
	}
	return out
}

func normalizeSelectorToken(raw string) string {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(strings.ToLower(raw), "class."):
		return selectorTokenWithIndex(raw, 6, true)
	case strings.HasPrefix(strings.ToLower(raw), "tag."):
		return selectorTokenWithIndex(raw, 4, false)
	default:
		return raw
	}
}

func hasSelectorKeyword(rule string) bool {
	head, _, _ := strings.Cut(rule, ".")
	for _, keyword := range selectorKeywordSet {
		if strings.EqualFold(head, keyword) {
			return true
		}
	}
	return false
}

func sortDocumentOrder(nodes []*html.Node) []*html.Node {
	if len(nodes) <= 1 {
		return nodes
	}
	pending := make(map[*html.Node]struct{}, len(nodes))
	for _, node := range nodes {
		pending[node] = struct{}{}
	}
	out := make([]*html.Node, 0, len(pending))
	top := nodes[0]
	for top.Parent != nil {
		top = top.Parent
	}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if _, ok := pending[node]; ok {
			out = append(out, node)
			delete(pending, node)
		}
		for child := node.FirstChild; child != nil && len(pending) > 0; child = child.NextSibling {
			walk(child)
		}
	}
	walk(top)
	for _, node := range nodes {
		if _, ok := pending[node]; ok {
			out = append(out, node)
			delete(pending, node)
		}
	}
	return out
}

func expandSingleSelectorIndex(expr selectorIndexExpr, length int) []int {
	if length <= 0 {
		return nil
	}
	if expr.single != nil {
		idx := *expr.single
		if idx < 0 {
			idx += length
		}
		if idx < 0 || idx >= length {
			return nil
		}
		return []int{idx}
	}
	if expr.rng == nil {
		return nil
	}
	start := 0
	if expr.rng.start != nil {
		start = *expr.rng.start
	}
	if start < 0 {
		start += length
	}
	if start < 0 || start >= length {
		return nil
	}
	end := length - 1
	if expr.rng.end != nil {
		end = *expr.rng.end
	}
	if end < 0 {
		end += length
	}
	if end >= length {
		end = length - 1
	}
	var out []int
	for idx := start; idx <= end; idx++ {
		out = append(out, idx)
	}
	return out
}

func applySelectorIndexes(selection *goquery.Selection, parsed parsedSelector) *goquery.Selection {
	if !parsed.hasIndex || parsed.mode == ' ' {
		return selection
	}
	indexes := expandSelectorIndexes(parsed, selection.Length())
	if len(indexes) == 0 {
		return emptySelection(selection)
	}
	if parsed.mode == '!' {
		excluded := make(map[int]struct{}, len(indexes))
		for _, idx := range indexes {
			excluded[idx] = struct{}{}
		}
		var out *goquery.Selection
		selection.Each(func(i int, item *goquery.Selection) {
			if _, ok := excluded[i]; ok {
				return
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
	var out *goquery.Selection
	for _, idx := range indexes {
		item := selection.Eq(idx)
		if out == nil {
			out = item
		} else {
			out = out.AddSelection(item)
		}
	}
	if out == nil {
		return emptySelection(selection)
	}
	return out
}

func expandSelectorIndexes(parsed parsedSelector, length int) []int {
	if length <= 0 {
		return nil
	}
	var ordered []int
	seen := map[int]struct{}{}
	appendIndex := func(idx int) {
		if idx < 0 {
			idx += length
		}
		if idx < 0 || idx >= length {
			return
		}
		if _, ok := seen[idx]; ok {
			return
		}
		seen[idx] = struct{}{}
		ordered = append(ordered, idx)
	}
	if len(parsed.indexes) == 0 {
		for i := len(parsed.defaultIndexes) - 1; i >= 0; i-- {
			appendIndex(parsed.defaultIndexes[i])
		}
		return ordered
	}
	for i := len(parsed.indexes) - 1; i >= 0; i-- {
		expr := parsed.indexes[i]
		if expr.single != nil {
			appendIndex(*expr.single)
			continue
		}
		if expr.rng == nil {
			continue
		}
		start := 0
		if expr.rng.start != nil {
			start = *expr.rng.start
		}
		if start < 0 {
			start += length
		}
		end := length - 1
		if expr.rng.end != nil {
			end = *expr.rng.end
		}
		if end < 0 {
			end += length
		}
		if (start < 0 && end < 0) || (start >= length && end >= length) {
			continue
		}
		start = min(max(start, 0), length-1)
		end = min(max(end, 0), length-1)
		stepX := expr.rng.step
		if start == end || stepX >= length {
			appendIndex(start)
			continue
		}
		step := 1
		if stepX > 0 {
			step = stepX
		} else if -stepX < length {
			step = stepX + length
		}
		if end > start {
			for idx := start; idx <= end; idx += step {
				appendIndex(idx)
			}
		} else {
			for idx := start; idx >= end; idx -= step {
				appendIndex(idx)
			}
		}
	}
	return ordered
}

func parseOptionalIndex(digits string, negative bool) *int {
	if digits == "" {
		return nil
	}
	value, err := strconv.Atoi(digits)
	if err != nil {
		return nil
	}
	if negative {
		value = -value
	}
	return &value
}

func extractFromSelection(selection *goquery.Selection, extractor string) []string {
	var out []string
	seenAttr := map[string]struct{}{}
	selection.Each(func(_ int, item *goquery.Selection) {
		var value string
		switch extractor {
		case "text":
			value = strings.TrimSpace(item.Text())
		case "textNodes":
			var nodes []string
			for _, node := range item.Nodes {
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					if child.Type != html.TextNode {
						continue
					}
					if text := strings.TrimSpace(child.Data); text != "" {
						nodes = append(nodes, text)
					}
				}
			}
			// Fallback to descendant text nodes (excluding script/style/noscript) when paragraphs
			// are wrapped in nested elements like <div id="content"><p>...</p></div>.
			if len(nodes) == 0 {
				var walk func(*html.Node)
				walk = func(n *html.Node) {
					if n.Type == html.ElementNode {
						switch strings.ToLower(n.Data) {
						case "script", "style", "noscript":
							return
						}
					}
					if n.Type == html.TextNode {
						if text := strings.TrimSpace(n.Data); text != "" {
							nodes = append(nodes, text)
						}
					}
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						walk(c)
					}
				}
				for _, node := range item.Nodes {
					walk(node)
				}
			}
			value = strings.Join(nodes, "\n")
		case "ownText":
			value = strings.TrimSpace(ownText(item))
		case "html":
			clone := item.Clone()
			if sm, err := compileMatcher("script,style"); err == nil {
				clone.FindMatcher(sm).Remove()
			}
			value, _ = goquery.OuterHtml(clone)
			value = strings.TrimSpace(value)
		case "all":
			value, _ = goquery.OuterHtml(item)
			value = strings.TrimSpace(value)
		default:
			value, _ = item.Attr(extractor)
			value = strings.TrimSpace(value)
			if _, ok := seenAttr[value]; ok {
				return
			}
			seenAttr[value] = struct{}{}
		}
		if value != "" {
			out = append(out, value)
		}
	})
	return out
}

func ownText(selection *goquery.Selection) string {
	if len(selection.Nodes) == 0 {
		return ""
	}
	var parts []string
	for child := selection.Nodes[0].FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			if text := strings.TrimSpace(child.Data); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, " ")
}

func fallbackExtractorSelection(selection *goquery.Selection) *goquery.Selection {
	if selection == nil || len(selection.Nodes) == 0 || selection.Length() != 1 {
		return nil
	}
	if selection.Nodes[0].Type != html.DocumentNode {
		return nil
	}
	if bodyMatcher, err := compileMatcher("body"); err == nil {
		body := selection.FindMatcher(bodyMatcher).First()
		if body.Length() == 1 {
			children := body.ChildrenMatcher(matchAnyElement)
			if children.Length() == 1 {
				return children.First()
			}
		}
	}
	children := selection.ChildrenMatcher(matchAnyElement)
	if children.Length() == 1 {
		return children.First()
	}
	return nil
}

func isExtractor(rule string) bool {
	switch rule {
	case "text", "textNodes", "ownText", "html", "all":
		return true
	default:
		return !strings.ContainsAny(rule, " >+~#.[():")
	}
}

func interleave(results [][]string) []string {
	if len(results) == 0 {
		return nil
	}
	var out []string
	for i := range results[0] {
		for _, values := range results {
			if i < len(values) {
				out = append(out, values[i])
			}
		}
	}
	return out
}
