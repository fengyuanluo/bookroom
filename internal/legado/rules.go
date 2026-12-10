package legado

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PaesslerAG/jsonpath"
	"github.com/PuerkitoBio/goquery"
	"github.com/antchfx/htmlquery"
	"github.com/dlclark/regexp2"
	"golang.org/x/net/html"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

var (
	metaCharsetRe = regexp.MustCompile(`(?i)charset\s*=\s*["']?([a-z0-9_\-]+)`)
	putDirectiveRe = regexp.MustCompile(`@put:\s*(\{[^}]+\})`)
	getDirectiveRe = regexp.MustCompile(`@get:\s*\{([^}]+)\}`)
)

// decodeBodyCharset converts GBK/GB18030/Big5 HTML/text responses to UTF-8 based on
// explicit Legado URL charset option, Content-Type header, or <meta charset>.
func decodeBodyCharset(raw []byte, contentType, explicitCharset string) []byte {
	if len(raw) == 0 {
		return raw
	}
	cs := strings.ToLower(strings.TrimSpace(explicitCharset))
	if cs == "" {
		if m := metaCharsetRe.FindStringSubmatch(contentType); len(m) == 2 {
			cs = strings.ToLower(strings.TrimSpace(m[1]))
		}
	}
	if cs == "" && !utf8.Valid(raw) {
		head := raw[:min(len(raw), 2048)]
		if m := metaCharsetRe.FindSubmatch(head); len(m) == 2 {
			cs = strings.ToLower(strings.TrimSpace(string(m[1])))
		}
	}
	switch cs {
	case "gbk", "gb2312", "gb18030", "cp936":
		if dec, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil {
			return dec
		}
	case "big5", "cp950":
		if dec, _, err := transform.Bytes(traditionalchinese.Big5.NewDecoder(), raw); err == nil {
			return dec
		}
	}
	if !utf8.Valid(raw) {
		if dec, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil && utf8.Valid(dec) {
			return dec
		}
	}
	return raw
}

// evalRuleList evaluates a Legado list rule with || / && / %% combinators, @css:, classic selectors,
// @XPath:/ //, @json:/$., and trailing @js:/<js>.
func (e *Engine) evalRuleList(ctx context.Context, src *BookSource, raw []byte, rule string, vars map[string]string) [][]byte {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	// Strip leading reverse flag "-" (Legado reverses chapter list when prefixed with "-")
	reverse := false
	if strings.HasPrefix(rule, "-") && !strings.HasPrefix(rule, "--") {
		reverse = true
		rule = strings.TrimSpace(rule[1:])
	}
	baseRule, jsPost := splitTrailingJS(rule)
	var items [][]byte

	switch {
	case strings.Contains(baseRule, "||"):
		for _, part := range strings.Split(baseRule, "||") {
			if got := e.evalSingleList(raw, strings.TrimSpace(part)); len(got) > 0 {
				items = got
				break
			}
		}
	case strings.Contains(baseRule, "&&"):
		for _, part := range strings.Split(baseRule, "&&") {
			items = append(items, e.evalSingleList(raw, strings.TrimSpace(part))...)
		}
	case strings.Contains(baseRule, "%%"):
		var groups [][][]byte
		maxLen := 0
		for _, part := range strings.Split(baseRule, "%%") {
			g := e.evalSingleList(raw, strings.TrimSpace(part))
			groups = append(groups, g)
			if len(g) > maxLen {
				maxLen = len(g)
			}
		}
		for i := 0; i < maxLen; i++ {
			for _, g := range groups {
				if i < len(g) {
					items = append(items, g[i])
				}
			}
		}
	default:
		items = e.evalSingleList(raw, baseRule)
	}

	if jsPost != "" {
		res, err := e.evalSourceJS(ctx, src, jsPost, map[string]any{
			"result": string(raw),
		}, vars)
		if err == nil && strings.TrimSpace(res) != "" {
			var arr []json.RawMessage
			if json.Unmarshal([]byte(res), &arr) == nil {
				items = make([][]byte, 0, len(arr))
				for _, a := range arr {
					items = append(items, a)
				}
			}
		}
	}
	if reverse && len(items) > 1 {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	return items
}

func (e *Engine) evalSingleList(raw []byte, rule string) [][]byte {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	// JSONPath
	if strings.HasPrefix(rule, "$.") || strings.HasPrefix(rule, "$[") || strings.HasPrefix(rule, "@json:") {
		expr := strings.TrimPrefix(rule, "@json:")
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		v, err := jsonpath.Get(expr, doc)
		if err != nil || v == nil {
			return nil
		}
		if arr, ok := v.([]any); ok {
			out := make([][]byte, 0, len(arr))
			for _, elem := range arr {
				if b, err := json.Marshal(elem); err == nil {
					out = append(out, b)
				}
			}
			return out
		}
		if b, err := json.Marshal(v); err == nil {
			return [][]byte{b}
		}
		return nil
	}
	// XPath
	if strings.HasPrefix(strings.ToLower(rule), "@xpath:") || strings.HasPrefix(rule, "//") {
		expr := rule
		if strings.HasPrefix(strings.ToLower(expr), "@xpath:") {
			expr = strings.TrimSpace(expr[7:])
		}
		doc, err := htmlquery.Parse(bytes.NewReader(raw))
		if err != nil {
			return nil
		}
		nodes, err := htmlquery.QueryAll(doc, expr)
		if err != nil {
			return nil
		}
		out := make([][]byte, 0, len(nodes))
		for _, n := range nodes {
			var buf bytes.Buffer
			if html.Render(&buf, n) == nil {
				out = append(out, buf.Bytes())
			}
		}
		return out
	}
	// CSS / Classic Legado selector chain (e.g. "class.item@tag.a" or "@css:div.book")
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	sels := selectClassicChain(doc.Selection, rule)
	out := make([][]byte, 0, len(sels))
	for _, s := range sels {
		if h, herr := goquery.OuterHtml(s); herr == nil {
			out = append(out, []byte(h))
		}
	}
	return out
}

// evalRuleField evaluates a single-string Legado field rule supporting @put/@get, ||/&&,
// ##regex##repl(###), @css:, classic selectors, @XPath:, @json:, and @js:/<js>.
func (e *Engine) evalRuleField(ctx context.Context, src *BookSource, raw []byte, rule string, vars map[string]string) string {
	list := e.evalRuleFieldList(ctx, src, raw, rule, vars)
	if len(list) == 0 {
		return ""
	}
	return strings.TrimSpace(list[0])
}

func (e *Engine) evalRuleFieldList(ctx context.Context, src *BookSource, raw []byte, rule string, vars map[string]string) []string {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	// Extract any @put:{key:subRule} directives and populate vars.
	if strings.Contains(rule, "@put:") {
		rule = putDirectiveRe.ReplaceAllStringFunc(rule, func(m string) string {
			sub := putDirectiveRe.FindStringSubmatch(m)
			if len(sub) == 2 && vars != nil {
				var kv map[string]string
				if json.Unmarshal([]byte(sub[1]), &kv) == nil {
					for k, r := range kv {
						vars[k] = e.evalRuleField(ctx, src, raw, r, vars)
					}
				}
			}
			return ""
		})
		rule = strings.TrimSpace(rule)
	}
	// Substitute @get:{key}
	if strings.Contains(rule, "@get:") {
		rule = getDirectiveRe.ReplaceAllStringFunc(rule, func(m string) string {
			sub := getDirectiveRe.FindStringSubmatch(m)
			if len(sub) == 2 && vars != nil {
				return vars[strings.TrimSpace(sub[1])]
			}
			return ""
		})
		if !strings.ContainsAny(rule, "@$.#/\\") {
			if rule == "" {
				return nil
			}
			return []string{rule}
		}
	}

	baseRule, jsPost := splitTrailingJS(rule)
	baseRule, rePat, reRepl, firstOnly := splitRegexSuffix(baseRule)

	var vals []string
	if baseRule != "" {
		switch {
		case strings.Contains(baseRule, "||"):
			for _, part := range strings.Split(baseRule, "||") {
				if got := evalSingleField(raw, strings.TrimSpace(part)); len(got) > 0 {
					vals = got
					break
				}
			}
		case strings.Contains(baseRule, "&&"):
			var joined []string
			for _, part := range strings.Split(baseRule, "&&") {
				joined = append(joined, evalSingleField(raw, strings.TrimSpace(part))...)
			}
			if len(joined) > 0 {
				vals = []string{strings.Join(joined, "\n")}
			}
		default:
			vals = evalSingleField(raw, baseRule)
		}
	} else {
		vals = []string{string(raw)}
	}

	if rePat != "" {
		for i, v := range vals {
			vals[i] = applyInlineRegex(v, rePat, reRepl, firstOnly)
		}
	}

	if jsPost != "" {
		inVal := ""
		if len(vals) > 0 {
			inVal = vals[0]
		}
		res, err := e.evalSourceJS(ctx, src, jsPost, map[string]any{"result": inVal}, vars)
		if err == nil {
			res = strings.TrimSpace(res)
			if res == "" {
				return nil
			}
			return []string{res}
		}
	}
	return vals
}

func evalSingleField(raw []byte, rule string) []string {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil
	}
	// JSONPath
	if strings.HasPrefix(rule, "$.") || strings.HasPrefix(rule, "$[") || strings.HasPrefix(rule, "@json:") {
		expr := strings.TrimPrefix(rule, "@json:")
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		v, err := jsonpath.Get(expr, doc)
		if err != nil || v == nil {
			return nil
		}
		switch t := v.(type) {
		case []any:
			out := make([]string, 0, len(t))
			for _, elem := range t {
				if s := strings.TrimSpace(fmt.Sprint(elem)); s != "" && s != "<nil>" {
					out = append(out, s)
				}
			}
			return out
		default:
			s := strings.TrimSpace(fmt.Sprint(t))
			if s == "" || s == "<nil>" {
				return nil
			}
			return []string{s}
		}
	}
	// XPath
	if strings.HasPrefix(strings.ToLower(rule), "@xpath:") || strings.HasPrefix(rule, "//") {
		expr := rule
		if strings.HasPrefix(strings.ToLower(expr), "@xpath:") {
			expr = strings.TrimSpace(expr[7:])
		}
		doc, err := htmlquery.Parse(bytes.NewReader(raw))
		if err != nil {
			return nil
		}
		nodes, err := htmlquery.QueryAll(doc, expr)
		if err != nil {
			return nil
		}
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			if s := strings.TrimSpace(htmlquery.InnerText(n)); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	// CSS / Classic Legado selector chain + attribute extraction
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	chainPart, attr := splitSelectorAndAttr(rule)
	sels := selectClassicChain(doc.Selection, chainPart)
	var out []string
	for _, s := range sels {
		val := extractAttr(s, attr)
		if val != "" {
			out = append(out, val)
		}
	}
	return out
}

func splitSelectorAndAttr(rule string) (chain string, attr string) {
	rule = strings.TrimSpace(rule)
	if strings.HasPrefix(strings.ToLower(rule), "@css:") {
		rest := strings.TrimSpace(rule[5:])
		if idx := strings.LastIndex(rest, "@"); idx > 0 {
			return "@css:" + strings.TrimSpace(rest[:idx]), strings.TrimSpace(rest[idx+1:])
		}
		return "@css:" + rest, "text"
	}
	parts := strings.Split(rule, "@")
	if len(parts) == 1 {
		return rule, "text"
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	// If the last segment looks like a selector step (class./tag./id.), default attr is text.
	if strings.HasPrefix(last, "class.") || strings.HasPrefix(last, "tag.") || strings.HasPrefix(last, "id.") || strings.HasPrefix(last, "children") {
		return rule, "text"
	}
	return strings.Join(parts[:len(parts)-1], "@"), last
}

func selectClassicChain(root *goquery.Selection, chain string) []*goquery.Selection {
	chain = strings.TrimSpace(chain)
	if chain == "" {
		return []*goquery.Selection{root}
	}
	if strings.HasPrefix(strings.ToLower(chain), "@css:") {
		sel := strings.TrimSpace(chain[5:])
		var out []*goquery.Selection
		root.Find(sel).Each(func(_ int, s *goquery.Selection) { out = append(out, s) })
		return out
	}
	cur := []*goquery.Selection{root}
	for _, step := range strings.Split(chain, "@") {
		step = strings.TrimSpace(step)
		if step == "" {
			continue
		}
		var next []*goquery.Selection
		cssSel, idxFilter := parseClassicStep(step)
		for _, node := range cur {
			var matched []*goquery.Selection
			if cssSel == "" {
				node.Children().Each(func(_ int, s *goquery.Selection) { matched = append(matched, s) })
			} else {
				node.Find(cssSel).Each(func(_ int, s *goquery.Selection) { matched = append(matched, s) })
				// Also include self if node itself matches when root was an extracted fragment
				if len(matched) == 0 && node.Is(cssSel) {
					matched = append(matched, node)
				}
			}
			next = append(next, applyIndexFilter(matched, idxFilter)...)
		}
		cur = next
		if len(cur) == 0 {
			break
		}
	}
	return cur
}

func parseClassicStep(step string) (cssSel string, idxFilter string) {
	// Support Legado classic steps: class.foo.0, tag.a.-1, id.main, children.0, or raw CSS selector.
	switch {
	case strings.HasPrefix(step, "class."):
		rest := strings.TrimPrefix(step, "class.")
		parts := strings.Split(rest, ".")
		cls := strings.TrimSpace(parts[0])
		if len(parts) > 1 {
			idxFilter = parts[len(parts)-1]
		}
		// Multiple classes space-separated in Legado: "class.a b.0" -> ".a.b"
		clsTokens := strings.Fields(cls)
		var b strings.Builder
		for _, t := range clsTokens {
			b.WriteByte('.')
			b.WriteString(t)
		}
		return b.String(), idxFilter
	case strings.HasPrefix(step, "tag."):
		rest := strings.TrimPrefix(step, "tag.")
		parts := strings.Split(rest, ".")
		tag := strings.TrimSpace(parts[0])
		if len(parts) > 1 {
			idxFilter = parts[len(parts)-1]
		}
		return tag, idxFilter
	case strings.HasPrefix(step, "id."):
		rest := strings.TrimPrefix(step, "id.")
		parts := strings.Split(rest, ".")
		id := strings.TrimSpace(parts[0])
		if len(parts) > 1 {
			idxFilter = parts[len(parts)-1]
		}
		return "#" + id, idxFilter
	case step == "children" || strings.HasPrefix(step, "children."):
		if strings.HasPrefix(step, "children.") {
			idxFilter = strings.TrimPrefix(step, "children.")
		}
		return "", idxFilter
	default:
		// Check trailing ".<int>" index on simple CSS tag/class selector (e.g. "a.0", "div.-1")
		if dot := strings.LastIndex(step, "."); dot > 0 && !strings.ContainsAny(step[dot+1:], " []#>:()") {
			tail := step[dot+1:]
			if _, err := strconv.Atoi(tail); err == nil {
				return step[:dot], tail
			}
		}
		return step, ""
	}
}

func applyIndexFilter(items []*goquery.Selection, filter string) []*goquery.Selection {
	filter = strings.TrimSpace(filter)
	if filter == "" || len(items) == 0 {
		return items
	}
	if strings.Contains(filter, ":") {
		parts := strings.SplitN(filter, ":", 2)
		start, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		end := len(items)
		if strings.TrimSpace(parts[1]) != "" {
			if e, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
				end = e
			}
		}
		if start < 0 {
			start = len(items) + start
		}
		if end < 0 {
			end = len(items) + end
		}
		start = max(0, min(start, len(items)))
		end = max(start, min(end, len(items)))
		return items[start:end]
	}
	idx, err := strconv.Atoi(filter)
	if err != nil {
		return items
	}
	if idx < 0 {
		idx = len(items) + idx
	}
	if idx < 0 || idx >= len(items) {
		return nil
	}
	return []*goquery.Selection{items[idx]}
}

func extractAttr(s *goquery.Selection, attr string) string {
	switch strings.ToLower(strings.TrimSpace(attr)) {
	case "", "text":
		return strings.TrimSpace(s.Text())
	case "textnodes":
		var lines []string
		for _, n := range s.Nodes {
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					if t := strings.TrimSpace(c.Data); t != "" {
						lines = append(lines, t)
					}
				} else if c.Type == html.ElementNode && (c.Data == "p" || c.Data == "div") {
					var inner bytes.Buffer
					_ = html.Render(&inner, c)
					if d, err := goquery.NewDocumentFromReader(&inner); err == nil {
						if t := strings.TrimSpace(d.Text()); t != "" {
							lines = append(lines, t)
						}
					}
				}
			}
		}
		if len(lines) == 0 {
			return strings.TrimSpace(s.Text())
		}
		return strings.Join(lines, "\n")
	case "owntext":
		var parts []string
		for _, n := range s.Nodes {
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					if t := strings.TrimSpace(c.Data); t != "" {
						parts = append(parts, t)
					}
				}
			}
		}
		return strings.Join(parts, " ")
	case "html", "all":
		h, _ := s.Html()
		return strings.TrimSpace(h)
	default:
		return strings.TrimSpace(s.AttrOr(attr, ""))
	}
}

func splitTrailingJS(rule string) (base, js string) {
	lower := strings.ToLower(rule)
	if idx := strings.Index(lower, "<js>"); idx >= 0 {
		if end := strings.LastIndex(lower, "</js>"); end > idx+4 {
			return strings.TrimSpace(rule[:idx]), strings.TrimSpace(rule[idx+4 : end])
		}
	}
	if idx := strings.Index(lower, "@js:"); idx >= 0 {
		return strings.TrimSpace(rule[:idx]), strings.TrimSpace(rule[idx+4:])
	}
	return rule, ""
}

func splitRegexSuffix(rule string) (base, pattern, repl string, firstOnly bool) {
	idx := strings.Index(rule, "##")
	if idx < 0 {
		return rule, "", "", false
	}
	base = strings.TrimSpace(rule[:idx])
	rest := rule[idx+2:]
	if strings.HasSuffix(rest, "###") {
		firstOnly = true
		rest = strings.TrimSuffix(rest, "###")
	}
	parts := strings.SplitN(rest, "##", 2)
	pattern = parts[0]
	if len(parts) == 2 {
		repl = parts[1]
	}
	return base, pattern, repl, firstOnly
}

func applyInlineRegex(s, pattern, repl string, firstOnly bool) string {
	if pattern == "" {
		return s
	}
	if !firstOnly && !strings.ContainsAny(repl, `$\\`) {
		if re, err := regexp.Compile("(?m)" + pattern); err == nil {
			return re.ReplaceAllString(s, repl)
		}
	}
	re2, err := regexp2.Compile(pattern, regexp2.Multiline)
	if err != nil {
		return s
	}
	re2.MatchTimeout = 50 * time.Millisecond
	count := -1
	if firstOnly {
		count = 1
	}
	if out, err := re2.Replace(s, repl, -1, count); err == nil {
		return out
	}
	return s
}
