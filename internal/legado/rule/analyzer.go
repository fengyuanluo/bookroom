package rule

import (
	"context"
	"encoding/json"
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

const maxEvalDepth = 16

type Analyzer struct {
	ctx       Context
	vars      map[string]string
	shared    bool
	baseline  map[string]string
	evalDepth int
}

func NewAnalyzer(ctx Context) *Analyzer {
	return &Analyzer{ctx: ctx, vars: map[string]string{}}
}

func (a *Analyzer) SetBook(book any, script ScriptRuntime) {
	a.ctx.Book = book
	if script != nil {
		a.ctx.Script = script
	}
}

func (a *Analyzer) SetChapter(chapter any, script ScriptRuntime) {
	a.ctx.Chapter = chapter
	a.ctx.Script = script
	a.resetVarsToBaseline()
}

func (a *Analyzer) resetVarsToBaseline() {
	if a.baseline == nil {
		a.vars = map[string]string{}
		a.shared = false
		return
	}
	vars := make(map[string]string, len(a.baseline))
	for key, value := range a.baseline {
		vars[key] = value
	}
	a.vars = vars
	a.shared = false
}

func (a *Analyzer) ShareVariables(vars map[string]string) {
	a.vars = vars
	a.shared = true
	if len(vars) == 0 {
		a.baseline = nil
		return
	}
	baseline := make(map[string]string, len(vars))
	for key, value := range vars {
		baseline[key] = value
	}
	a.baseline = baseline
}

func (a *Analyzer) writeVar(key, value string) {
	if a.shared {
		vars := make(map[string]string, len(a.vars)+1)
		for k, v := range a.vars {
			vars[k] = v
		}
		a.vars = vars
		a.shared = false
	}
	a.vars[key] = value
}

func (a *Analyzer) LoadVariables(raw string) {
	for key, value := range decodeVariables(raw) {
		a.vars[key] = value
	}
}

func (a *Analyzer) Variables() map[string]string {
	out := make(map[string]string, len(a.vars))
	for key, value := range a.vars {
		out[key] = value
	}
	return out
}

func (a *Analyzer) SetVariables(vars map[string]string) {
	a.vars = make(map[string]string, len(vars))
	for key, value := range vars {
		a.vars[key] = value
	}
	a.shared = false
	if len(vars) == 0 {
		a.baseline = nil
		return
	}
	baseline := make(map[string]string, len(vars))
	for key, value := range vars {
		baseline[key] = value
	}
	a.baseline = baseline
}

func (a *Analyzer) VariablesJSON() string {
	if len(a.vars) == 0 {
		return ""
	}
	raw, err := json.Marshal(a.vars)
	if err != nil {
		return ""
	}
	return string(raw)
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
	if strings.TrimSpace(rule) != "" && a.ctx.BaseURL != "" && !isExplicitJSONPathRule(rule) && !isJSONInput(input) {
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
	return a.getStringList(ctx, rule, input, true)
}

func (a *Analyzer) GetStringListRaw(ctx context.Context, rule string, input any) ([]string, error) {
	return a.getStringList(ctx, rule, input, false)
}

func (a *Analyzer) GetElements(ctx context.Context, rule string, input any) ([]any, error) {
	cleanedRule, reverse := NormalizeListRule(rule)
	if cleanedRule == "" {
		return []any{}, nil
	}
	if feat, ok := domain.DetectBrowserFeatureInText(cleanedRule); ok {
		return nil, domain.NewUnsupportedBrowserError(feat)
	}
	steps := splitSourceRules(cleanedRule, true)
	current := unwrapNativeObject(input)
	if text, ok := current.(string); ok {
		current = newParsedInput(text)
	} else if raw, ok := current.([]byte); ok {
		current = newParsedInput(string(raw))
	}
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
