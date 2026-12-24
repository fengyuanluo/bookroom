package xpath

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/antchfx/htmlquery"
	antxpath "github.com/antchfx/xpath"
	"golang.org/x/net/html"

	"bookroom/internal/legado/rule/lru"
	"bookroom/internal/legado/rule/parser"
)

var ErrRuleParse = errors.New("rule_parse_failed")

const xpathCompileCacheSize = 512

type compiledXPath struct {
	eval func(*html.Node) any
	err  error
}

var xpathCompileCache = lru.NewWithLimits[string, compiledXPath](xpathCompileCacheSize, 4<<20, func(k string, _ compiledXPath) int64 {
	return int64(len(k))*4 + 256
})

const (
	maxXPathBytes    = 8 << 10
	maxXPathResults  = 20000
	maxXPathTextByte = 16 << 20
)

func compileXPath(rule string) (func(*html.Node) any, error) {
	if len(rule) > maxXPathBytes {
		return nil, fmt.Errorf("%w: xpath exceeds %d bytes", ErrRuleParse, maxXPathBytes)
	}
	res := xpathCompileCache.GetOrCompute(rule, func() compiledXPath {
		expr, err := antxpath.Compile(rule)
		if err != nil {
			return compiledXPath{err: fmt.Errorf("%w: %v", ErrRuleParse, err)}
		}
		return compiledXPath{eval: func(root *html.Node) any {
			return expr.Evaluate(htmlquery.CreateXPathNavigator(root))
		}}
	})
	return res.eval, res.err
}

type Adapter struct {
	doc *html.Node
}

func New(input string) (*Adapter, error) {
	doc, err := htmlquery.Parse(strings.NewReader(input))
	if err != nil {
		return nil, err
	}
	return &Adapter{doc: doc}, nil
}

func NewFromNode(node *html.Node) *Adapter {
	return &Adapter{doc: node}
}

func (a *Adapter) Nodes(rule string) ([]*html.Node, error) {
	return a.NodesCtx(context.Background(), rule)
}

func (a *Adapter) NodesCtx(ctx context.Context, rule string) ([]*html.Node, error) {
	return selectNodesCtx(ctx, a.doc, rule)
}

func (a *Adapter) Strings(rule string) ([]string, error) {
	return a.StringsCtx(context.Background(), rule)
}

func (a *Adapter) StringsCtx(ctx context.Context, rule string) ([]string, error) {
	chain, err := parser.Split(strings.TrimSpace(rule), "&&", "||", "%%")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRuleParse, err)
	}
	var results [][]string
	for _, step := range chain.Steps {
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
		}
		values, err := a.stringStepCtx(ctx, step.Raw)
		if err != nil {
			return nil, err
		}
		if len(values) > 0 {
			results = append(results, values)
			if chain.Separator == "||" {
				break
			}
		}
	}
	if chain.Separator == "%%" {
		return interleave(results), nil
	}
	var out []string
	for _, values := range results {
		out = append(out, values...)
	}
	return out, nil
}

func (a *Adapter) String(rule string) (string, error) {
	values, err := a.Strings(rule)
	if err != nil {
		return "", err
	}
	return strings.Join(values, "\n"), nil
}

func (a *Adapter) stringStepCtx(ctx context.Context, rule string) ([]string, error) {
	rule = trimXPathPrefix(rule)
	if rule == "" {
		return nil, fmt.Errorf("%w: empty xpath", ErrRuleParse)
	}
	eval, err := compileXPath(rule)
	if err != nil {
		return nil, err
	}
	if a.doc == nil {
		return nil, nil
	}
	val := eval(a.doc)
	switch typed := val.(type) {
	case *antxpath.NodeIterator:
		var out []string
		total := 0
		steps := 0
		for typed.MoveNext() {
			if len(out) >= maxXPathResults || total > maxXPathTextByte {
				break
			}
			if ctx != nil && steps&255 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
			}
			steps++
			nav, ok := typed.Current().(*htmlquery.NodeNavigator)
			if !ok || nav == nil {
				continue
			}
			node := nav.Current()
			if node == nil {
				continue
			}
			if value := extractNodeString(node); value != "" {
				total += len(value)
				out = append(out, value)
			}
		}
		return out, nil
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return nil, nil
		}
		return []string{trimmed}, nil
	case float64:
		return []string{strconv.FormatFloat(typed, 'f', -1, 64)}, nil
	case bool:
		return []string{strconv.FormatBool(typed)}, nil
	default:
		if typed == nil {
			return nil, nil
		}
		trimmed := strings.TrimSpace(fmt.Sprint(typed))
		if trimmed == "" {
			return nil, nil
		}
		return []string{trimmed}, nil
	}
}

func extractNodeString(node *html.Node) string {
	var value string
	if node.Type == html.ElementNode {
		value = strings.TrimSpace(htmlquery.OutputHTML(node, false))
		if node.FirstChild == nil {
			value = ""
		}
	}
	if value == "" {
		value = strings.TrimSpace(htmlquery.InnerText(node))
	}
	return value
}

func selectNodes(root *html.Node, rule string) ([]*html.Node, error) {
	return selectNodesCtx(context.Background(), root, rule)
}

func selectNodesCtx(ctx context.Context, root *html.Node, rule string) ([]*html.Node, error) {
	rule = trimXPathPrefix(rule)
	if rule == "" {
		return nil, fmt.Errorf("%w: empty xpath", ErrRuleParse)
	}
	chain, err := parser.Split(rule, "&&", "||", "%%")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRuleParse, err)
	}
	if root == nil {
		return nil, nil
	}
	var out []*html.Node
	for _, step := range chain.Steps {
		if len(out) >= maxXPathResults {
			break
		}
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
		}
		eval, err := compileXPath(trimXPathPrefix(step.Raw))
		if err != nil {
			return nil, err
		}
		if eval == nil {
			continue
		}
		val := eval(root)
		iter, ok := val.(*antxpath.NodeIterator)
		if !ok {
			return nil, fmt.Errorf("%w: xpath %q did not evaluate to a node-set", ErrRuleParse, step.Raw)
		}
		var nodes []*html.Node
		steps := 0
		for iter.MoveNext() {
			if len(out)+len(nodes) >= maxXPathResults {
				break
			}
			if ctx != nil && steps&255 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
			}
			steps++
			if nav, ok := iter.Current().(*htmlquery.NodeNavigator); ok && nav != nil && nav.Current() != nil {
				nodes = append(nodes, nav.Current())
			}
		}
		if len(nodes) > 0 {
			out = append(out, nodes...)
			if chain.Separator == "||" {
				break
			}
		}
	}
	return out, nil
}

func trimXPathPrefix(rule string) string {
	rule = strings.TrimSpace(rule)
	if len(rule) >= 7 && strings.EqualFold(rule[:7], "@xpath:") {
		return strings.TrimSpace(rule[7:])
	}
	return rule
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
