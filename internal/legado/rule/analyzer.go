package rule

import (
	"context"
	"errors"
	"html"
	"regexp"
	"slices"
	"strings"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/rule/regex"
	urlrule "bookroom/internal/legado/rule/url"
)

var ErrScriptUnavailable = errors.New("script runtime is not configured")

// ScriptRuntime evaluates @js: and {{...}} script expressions within rule evaluation.
type ScriptRuntime interface {
	Eval(ctx context.Context, script string, input any) (any, error)
}

type Mode string

const (
	ModeDefault Mode = "default"
	ModeXPath   Mode = "xpath"
	ModeJSON    Mode = "json"
	ModeRegex   Mode = "regex"
	ModeJS      Mode = "js"
)

type Context struct {
	BaseURL     string
	RedirectURL string
	SourceURL   string
	Script      ScriptRuntime
	MaxRegexIn  int
	Chapter     any
	Book        any
	Source      any
}

const (
	maxEvalDepth = 16
	// F-42: list/string results and parsed-input retention are bounded.
	maxRuleElements      = 20000
	maxRuleStringResults = 20000
	maxRuleStringBytes   = 16 << 20
	parsedInputCacheSize = 4
	parsedInputMaxBytes  = 32 << 20
)

type Analyzer struct {
	ctx         Context
	vars        map[string]string
	evalDepth   int
	parsedCache []*parsedInput // small LRU, most-recent last
}

func NewAnalyzer(ctx Context) *Analyzer {
	return &Analyzer{ctx: ctx, vars: map[string]string{}}
}

func (a *Analyzer) writeVar(key, value string) {
	if a.vars == nil {
		a.vars = map[string]string{}
	}
	a.vars[key] = value
}

// prepareInput parses HTML/JSON/XPath text once per unique input string so
// BookInfo's 8-10 field rules and NextTocURL/NextContentURL reuse the same DOM.
func (a *Analyzer) prepareInput(input any) any {
	input = unwrapNativeObject(input)
	switch v := input.(type) {
	case string:
		for i, p := range a.parsedCache {
			if p.raw == v {
				a.parsedCache = append(append(a.parsedCache[:i:i], a.parsedCache[i+1:]...), p)
				return p
			}
		}
		p := newParsedInput(v)
		a.parsedCache = append(a.parsedCache, p)
		total := 0
		for _, cached := range a.parsedCache {
			total += len(cached.raw)
		}
		for len(a.parsedCache) > parsedInputCacheSize || (total > parsedInputMaxBytes && len(a.parsedCache) > 1) {
			total -= len(a.parsedCache[0].raw)
			a.parsedCache = a.parsedCache[1:]
		}
		return p
	case []byte:
		return a.prepareInput(string(v))
	default:
		return input
	}
}

func (a *Analyzer) GetString(ctx context.Context, rule string, input any) (string, error) {
	text, err := a.GetStringRaw(ctx, rule, input)
	if err != nil {
		return "", err
	}
	return unescapeHTMLEntities(text), nil
}

func (a *Analyzer) GetStringRaw(ctx context.Context, rule string, input any) (string, error) {
	if strings.TrimSpace(rule) == "" {
		return "", nil
	}
	if feat, ok := domain.DetectBrowserFeatureInText(rule); ok {
		return "", domain.NewUnsupportedBrowserError(feat)
	}
	if shouldShortCircuitTemplateRule(rule) {
		return a.renderTemplate(ctx, rule, input)
	}
	if strings.Contains(rule, "{$.") && !strings.Contains(rule, "{{") {
		return a.renderJSONPathTemplate(ctx, rule, input)
	}
	values, err := a.evalStringSteps(ctx, rule, input, true)
	if err != nil || len(values) == 0 {
		return "", err
	}
	return strings.Join(values, "\n"), nil
}

func (a *Analyzer) GetURL(ctx context.Context, rule string, input any) (string, error) {
	return a.getURL(ctx, rule, input, true)
}

// GetURLStrict resolves a URL rule without falling back to the page URL when
// the selector matches nothing. Used for optional fields like BookInfo.CoverURL.
func (a *Analyzer) GetURLStrict(ctx context.Context, rule string, input any) (string, error) {
	return a.getURL(ctx, rule, input, false)
}

func (a *Analyzer) getURL(ctx context.Context, rule string, input any, allowPageFallback bool) (string, error) {
	values, err := a.GetStringList(ctx, rule, input)
	if err != nil {
		return "", err
	}
	for _, value := range values {
		value = strings.TrimSpace(unescapeHTMLEntities(value))
		if value != "" {
			return strings.TrimSpace(urlrule.Absolute(a.ctx.RedirectURL, value)), nil
		}
	}
	if allowPageFallback && strings.TrimSpace(rule) != "" && a.ctx.BaseURL != "" && !isExplicitJSONPathRule(rule) && !isJSONInput(input) {
		// Legado's getUrl falls back to the page URL only for HTML-relative selectors.
		// JSONPath / @json rules must stay empty when the field is absent.
		return strings.TrimSpace(urlrule.Absolute(a.ctx.RedirectURL, a.ctx.BaseURL)), nil
	}
	return "", nil
}

func (a *Analyzer) GetURLList(ctx context.Context, rule string, input any) ([]string, error) {
	values, err := a.GetStringList(ctx, rule, input)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(unescapeHTMLEntities(value))
		if value == "" || strings.HasPrefix(value, "#") {
			continue
		}
		absolute := strings.TrimSpace(urlrule.Absolute(a.ctx.RedirectURL, value))
		if absolute == "" {
			continue
		}
		if _, ok := seen[absolute]; ok {
			continue
		}
		seen[absolute] = struct{}{}
		out = append(out, absolute)
	}
	return out, nil
}

func (a *Analyzer) ExpandString(ctx context.Context, text string, input any) (string, error) {
	return a.expandRawString(ctx, text, input)
}

func (a *Analyzer) GetStringList(ctx context.Context, rule string, input any) ([]string, error) {
	values, err := a.getStringList(ctx, rule, input, true)
	return capStringResults(values), err
}

func (a *Analyzer) GetStringListRaw(ctx context.Context, rule string, input any) ([]string, error) {
	values, err := a.getStringList(ctx, rule, input, false)
	return capStringResults(values), err
}

func capStringResults(values []string) []string {
	if len(values) > maxRuleStringResults {
		values = values[:maxRuleStringResults]
	}
	total := 0
	for i, v := range values {
		total += len(v)
		if total > maxRuleStringBytes {
			return values[:i]
		}
	}
	return values
}

func (a *Analyzer) GetElements(ctx context.Context, rule string, input any) ([]any, error) {
	cleanedRule, reverse := NormalizeListRule(rule)
	if cleanedRule == "" {
		return []any{}, nil
	}
	if feat, ok := domain.DetectBrowserFeatureInText(cleanedRule); ok {
		return nil, domain.NewUnsupportedBrowserError(feat)
	}
	steps := splitSourceRules(cleanedRule)
	current := a.prepareInput(input)
	for _, step := range steps {
		value, err := a.evalStep(ctx, step, current, true)
		if err != nil {
			return nil, err
		}
		current = unwrapNativeObject(value)
	}
	if current == nil {
		return []any{}, nil
	}
	var elems []any
	if values, ok := current.([]any); ok {
		elems = values
	} else {
		elems = []any{current}
	}
	if len(elems) > maxRuleElements {
		elems = elems[:maxRuleElements]
	}
	if reverse && len(elems) > 1 {
		elems = slices.Clone(elems)
		slices.Reverse(elems)
	}
	return elems, nil
}

// NormalizeListRule strips Legado's leading '+' or '-' list direction prefix.
func NormalizeListRule(raw string) (cleaned string, reverse bool) {
	trimmed := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(trimmed, "-"):
		return strings.TrimSpace(trimmed[1:]), true
	case strings.HasPrefix(trimmed, "+"):
		return strings.TrimSpace(trimmed[1:]), false
	default:
		return trimmed, false
	}
}

// MatchesBookURLPattern checks whether rawURL matches a source's bookUrlPattern regex.
func MatchesBookURLPattern(pattern, rawURL string) (bool, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false, nil
	}
	return regex.MatchString(pattern, rawURL)
}

var htmlEntityPattern = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)

func unescapeHTMLEntities(text string) string {
	if !strings.Contains(text, "&") {
		return text
	}
	return htmlEntityPattern.ReplaceAllStringFunc(text, html.UnescapeString)
}
