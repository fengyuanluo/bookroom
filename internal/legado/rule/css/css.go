package css

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"

	"bookroom/internal/legado/rule/lru"
	"bookroom/internal/legado/rule/parser"
)

var (
	ErrEmptySelector   = errors.New("css selector is empty")
	ErrInvalidSelector = errors.New("invalid css selector")
)

type Adapter struct {
	doc *goquery.Document
}

type selectorRange struct {
	start *int
	end   *int
	step  int
}

type selectorIndexExpr struct {
	single *int
	rng    *selectorRange
}

type parsedSelector struct {
	beforeRule     string
	mode           rune
	defaultIndexes []int
	indexes        []selectorIndexExpr
	hasIndex       bool
}

type regexAttrFilter struct {
	attr    string
	pattern string
}

type regexAttrSelectors struct {
	filters   []regexAttrFilter
	broadRule string
	ok        bool
}

type compiledMatcher struct {
	m   goquery.Matcher
	err error
}

const selectorCacheSize = 1024

var (
	regexAttrSelectorPattern = regexp.MustCompile(`\[\s*([A-Za-z_][-A-Za-z0-9_:.]*)\s*~=\s*((?:\\.|[^\]])+)\]`)
	pseudoClassPattern       = regexp.MustCompile(`:(eq|gt|lt)\(\s*(-?\d+)\s*\)`)
	selectorIndexSegmentRe   = regexp.MustCompile(`^!?-?\d+(?::-?\d*)?$|^!?-?\d+:$|^!?-?\d*:-?\d+$|^!:-?\d+$|^!:-?\d+:$`)
	matcherCache             = lru.NewWithLimits[string, compiledMatcher](selectorCacheSize, 4<<20, func(k string, _ compiledMatcher) int64 { return int64(len(k))*4 + 256 })
	parsedCache              = lru.NewWithLimits[string, parsedSelector](selectorCacheSize, 4<<20, func(k string, _ parsedSelector) int64 { return int64(len(k))*2 + 256 })
	regexAttrCache           = lru.NewWithLimits[string, regexAttrSelectors](selectorCacheSize, 2<<20, func(k string, _ regexAttrSelectors) int64 { return int64(len(k))*2 + 256 })
	matchNothing             = cascadia.Selector(func(*html.Node) bool { return false })
	matchAnyElement, _       = compileMatcher("*")
	selectorKeywordSet       = []string{"text", "children"}
)

const maxSelectorBytes = 8 << 10

func compileMatcher(selector string) (goquery.Matcher, error) {
	if len(selector) > maxSelectorBytes {
		return nil, fmt.Errorf("%w: selector exceeds %d bytes", ErrInvalidSelector, maxSelectorBytes)
	}
	compiled := matcherCache.GetOrCompute(selector, func() compiledMatcher {
		m, err := cascadia.Compile(selector)
		if err != nil {
			return compiledMatcher{err: fmt.Errorf("%w %q: %v", ErrInvalidSelector, selector, err)}
		}
		return compiledMatcher{m: m}
	})
	return compiled.m, compiled.err
}

func emptySelection(selection *goquery.Selection) *goquery.Selection {
	return selection.FindMatcher(matchNothing)
}

func New(rawHTML string) (*Adapter, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return nil, err
	}
	return &Adapter{doc: doc}, nil
}

func NewFromSelection(selection *goquery.Selection) *Adapter {
	return &Adapter{doc: &goquery.Document{Selection: selection}}
}

func (a *Adapter) Elements(rule string) (*goquery.Selection, error) {
	return selectElements(a.doc.Selection, rule)
}

func (a *Adapter) Strings(rule string) ([]string, error) {
	return extractStrings(a.doc.Selection, rule)
}

func (a *Adapter) String(rule string) (string, error) {
	values, err := a.Strings(rule)
	if err != nil {
		return "", err
	}
	if len(values) == 0 {
		return "", nil
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return strings.Join(values, "\n"), nil
}

func extractStrings(root *goquery.Selection, rule string) ([]string, error) {
	rule = trimCSSPrefix(rule)
	if rule == "" {
		return nil, ErrEmptySelector
	}
	chain, err := parser.Split(rule, "&&", "||", "%%")
	if err != nil {
		return nil, err
	}
	var results [][]string
	for _, step := range chain.Steps {
		values, err := extractStep(root, step.Raw)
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

func extractStep(root *goquery.Selection, rule string) ([]string, error) {
	hadLeadingAt := strings.HasPrefix(strings.TrimSpace(rule), "@")
	rule = trimLeadingAt(rule)
	chain, err := parser.Split(rule, "@")
	if err != nil {
		return nil, err
	}
	if len(chain.Steps) == 0 {
		return nil, ErrEmptySelector
	}
	current := root
	for i, step := range chain.Steps[:len(chain.Steps)-1] {
		rawStep := strings.TrimSpace(step.Raw)
		if (i > 0 || hadLeadingAt) && isTerminalExtractor(rawStep) {
			return nil, fmt.Errorf("%w: unchainable extractor %q in %q", ErrInvalidSelector, rawStep, rule)
		}
		selector := normalizeSelectorToken(step.Raw)
		if selector == "" {
			return nil, ErrEmptySelector
		}
		current, err = findSelection(current, selector)
		if err != nil {
			return nil, err
		}
	}
	last := normalizeSelectorToken(chain.Steps[len(chain.Steps)-1].Raw)
	if last == "" {
		return nil, ErrEmptySelector
	}
	if isExtractor(last) {
		values := extractFromSelection(current, last)
		if len(values) == 0 {
			if fallback := fallbackExtractorSelection(current); fallback != nil {
				values = extractFromSelection(fallback, last)
			}
		}
		return values, nil
	}
	selected, err := findSelection(current, last)
	if err != nil {
		return nil, err
	}
	return extractFromSelection(selected, "text"), nil
}

func isTerminalExtractor(token string) bool {
	switch token {
	case "text", "textNodes", "ownText", "html", "all":
		return true
	default:
		return false
	}
}

func selectElements(root *goquery.Selection, rule string) (*goquery.Selection, error) {
	rule = trimCSSPrefix(rule)
	if rule == "" {
		return nil, ErrEmptySelector
	}
	chain, err := parser.Split(rule, "&&", "||", "%%")
	if err != nil {
		return nil, err
	}
	var out *goquery.Selection
	for _, step := range chain.Steps {
		selected, err := selectStep(root, step.Raw)
		if err != nil {
			return nil, err
		}
		if selected.Length() > 0 {
			if out == nil {
				out = selected
			} else {
				out = out.AddSelection(selected)
			}
			if chain.Separator == "||" {
				break
			}
		}
	}
	if out == nil {
		return emptySelection(root), nil
	}
	return out, nil
}

func selectStep(root *goquery.Selection, rule string) (*goquery.Selection, error) {
	hadLeadingAt := strings.HasPrefix(strings.TrimSpace(rule), "@")
	rule = trimLeadingAt(rule)
	chain, err := parser.Split(rule, "@")
	if err != nil {
		return nil, err
	}
	current := root
	for i, step := range chain.Steps {
		rawStep := strings.TrimSpace(step.Raw)
		if i < len(chain.Steps)-1 && (i > 0 || hadLeadingAt) && isTerminalExtractor(rawStep) {
			return nil, fmt.Errorf("%w: unchainable extractor %q in %q", ErrInvalidSelector, rawStep, rule)
		}
		selector := normalizeSelectorToken(step.Raw)
		if selector == "" {
			return nil, ErrEmptySelector
		}
		current, err = findSelection(current, selector)
		if err != nil {
			return nil, err
		}
	}
	return current, nil
}
