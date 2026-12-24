package rule

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/rule/regex"
)

var ErrMaxEvalDepth = errors.New("rule evaluation depth limit exceeded")

func (a *Analyzer) getStringList(ctx context.Context, rule string, input any, normalizeURLs bool) ([]string, error) {
	if strings.TrimSpace(rule) == "" {
		return nil, nil
	}
	if feat, ok := domain.DetectBrowserFeatureInText(rule); ok {
		return nil, domain.NewUnsupportedBrowserError(feat)
	}
	if shouldShortCircuitTemplateRule(rule) {
		value, err := a.renderTemplate(ctx, rule, input)
		if err != nil {
			return nil, err
		}
		if value == "" {
			return nil, nil
		}
		return stringList(value, normalizeURLs), nil
	}
	if strings.Contains(rule, "{$.") && !strings.Contains(rule, "{{") {
		value, err := a.renderJSONPathTemplate(ctx, rule, input)
		if err != nil {
			return nil, err
		}
		if value == "" {
			return nil, nil
		}
		return stringList(value, normalizeURLs), nil
	}
	return a.evalStringSteps(ctx, rule, input, normalizeURLs)
}

func (a *Analyzer) evalStringSteps(ctx context.Context, rule string, input any, normalizeURLs bool) ([]string, error) {
	if !strings.ContainsAny(rule, "@$") {
		if chain, sep, ok := splitTopLevelChain(rule); ok {
			switch sep {
			case "||":
				for _, part := range chain {
					if strings.TrimSpace(part) == "" {
						continue
					}
					values, err := a.evalStringSteps(ctx, part, input, normalizeURLs)
					if err != nil {
						return nil, err
					}
					if hasNonEmpty(values) {
						return values, nil
					}
				}
				return nil, nil
			case "%%":
				var all [][]string
				for _, part := range chain {
					if strings.TrimSpace(part) == "" {
						continue
					}
					values, err := a.evalStringSteps(ctx, part, input, normalizeURLs)
					if err != nil {
						return nil, err
					}
					if len(values) > 0 {
						all = append(all, values)
					}
				}
				var out []string
				for i := 0; ; i++ {
					added := false
					for _, values := range all {
						if i < len(values) {
							out = append(out, values[i])
							added = true
						}
					}
					if !added {
						return out, nil
					}
				}
			}
		}
	}
	steps := splitSourceRules(rule)
	current := a.prepareInput(input)
	for _, step := range steps {
		wantElems := step.secondarySource &&
			step.mode != ModeJS &&
			step.mode != ModeRegex &&
			!(step.mode == ModeDefault && hasExplicitCSSExtractor(step.rule)) &&
			!(step.mode == ModeXPath && isScalarXPathPrefix(step.rule))
		var value any
		var err error
		if step.secondarySource && step.mode == ModeJSON {
			value, err = a.evalSecondaryJSONStep(ctx, step, current)
		} else {
			value, err = a.evalStep(ctx, step, current, wantElems)
		}
		if err != nil {
			return nil, err
		}
		if wantElems {
			current = unwrapNativeObject(value)
		} else {
			current = collapseScalarResult(unwrapNativeObject(value))
		}
	}
	return stringList(current, normalizeURLs), nil
}

func (a *Analyzer) evalStep(ctx context.Context, step sourceRule, input any, wantElements bool) (any, error) {
	input = unwrapNativeObject(input)
	if err := a.putStepVars(ctx, step, input); err != nil {
		return nil, err
	}
	var err error
	step, err = a.makeUpStep(ctx, step, input)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(step.rule) == "" && len(step.putMap) > 0 && step.replaceRegex == "" {
		return "", nil
	}
	if strings.TrimSpace(step.rule) == "" && step.replaceRegex != "" {
		return applyReplace(input, step)
	}
	var result any
	if step.literal && step.mode == ModeDefault {
		result = step.rule
		if step.replaceRegex != "" {
			result, err = applyReplace(result, step)
		}
		return result, err
	}

	switch step.mode {
	case ModeJS:
		if a.ctx.Script == nil {
			return nil, ErrScriptUnavailable
		}
		result, err = a.ctx.Script.Eval(ctx, step.rule, unwrapParsedInput(input))
		result = unwrapNativeObject(result)
	case ModeJSON:
		result, err = evalJSONStep(ctx, input, step.rule, wantElements)
	case ModeXPath:
		adapter, e := parsedXPathAdapter(input)
		if e != nil {
			return nil, e
		}
		if wantElements {
			nodes, e := adapter.NodesCtx(ctx, step.rule)
			if e != nil {
				return nil, e
			}
			result = nodesToAny(nodes)
		} else {
			result, err = adapter.StringsCtx(ctx, step.rule)
		}
	case ModeRegex:
		result, err = evalRegexStep(ctx, input, step.rule, a.ctx.MaxRegexIn, wantElements)
	default:
		if isJSONInput(input) {
			result, err = evalJSONStep(ctx, input, step.rule, wantElements)
			if err == nil {
				break
			}
			if val, ok := lookupNativeObjectField(input, step.rule, wantElements); ok {
				result, err = val, nil
				break
			}
			if isExplicitJSONPathRule(step.rule) {
				return nil, err
			}
		}
		adapter, e := newCSSAdapter(input)
		if e != nil {
			return nil, e
		}
		if wantElements {
			selected, e := adapter.Elements(step.rule)
			if e != nil {
				return nil, e
			}
			result = selectionToAny(selected)
		} else {
			result, err = adapter.Strings(step.rule)
		}
	}
	if err != nil {
		return nil, err
	}
	if step.replaceRegex != "" {
		result, err = applyReplace(result, step)
		if err != nil {
			return nil, err
		}
	}
	if text, ok := result.(string); ok {
		if step.expanded && step.mode != ModeJS {
			return text, nil
		}
		return a.makeUpString(ctx, text, input), nil
	}
	return result, nil
}

func evalJSONStep(ctx context.Context, input any, rule string, wantElements bool) (any, error) {
	adapter, err := parsedJSONAdapter(input)
	if err != nil {
		return nil, err
	}
	jsonRule := normalizeJSONRule(rule)
	if wantElements {
		return adapter.ListCtx(ctx, jsonRule)
	}
	return adapter.StringsCtx(ctx, jsonRule)
}

func evalRegexStep(ctx context.Context, input any, rule string, maxIn int, wantElements bool) (any, error) {
	adapter := regex.NewWithContext(ctx, maxIn)
	patterns := splitRegexChain(rule)
	regexInput := asString(input)
	if items, ok := input.([]any); ok {
		strs := make([]string, 0, len(items))
		for _, item := range items {
			strs = append(strs, asString(item))
		}
		regexInput = strings.Join(strs, "\n")
	}
	if wantElements {
		groups, err := adapter.Elements(regexInput, patterns...)
		if err != nil {
			return nil, err
		}
		return groupsToAny(groups), nil
	}
	groups, err := adapter.Element(regexInput, patterns...)
	if err != nil {
		return nil, err
	}
	if len(groups) > 1 {
		return groups[1:], nil
	}
	return groups, nil
}

func lookupNativeObjectField(input any, key string, wantElements bool) (any, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, false
	}
	m, ok := input.(map[string]any)
	if !ok {
		return nil, false
	}
	val, exists := m[key]
	if !exists || val == nil {
		return nil, false
	}
	if wantElements {
		if items, ok := val.([]any); ok {
			return items, true
		}
		return []any{val}, true
	}
	return []string{asString(val)}, true
}

// unwrapNativeObject normalizes Goja NativeObject values (or any Export()-capable wrapper)
// so chained rules operate directly on Go maps/slices without JSON round-trip overhead.
func unwrapNativeObject(v any) any {
	if exp, ok := v.(interface{ Export() any }); ok && exp != nil {
		return exp.Export()
	}
	return v
}

func (a *Analyzer) makeUpString(ctx context.Context, text string, input any) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	if expanded, err := a.expandRawString(ctx, text, input); err == nil {
		return expanded
	}
	return text
}

func (a *Analyzer) expandRawString(ctx context.Context, text string, input any) (string, error) {
	if strings.TrimSpace(text) == "" || a.evalDepth >= maxEvalDepth {
		return text, nil
	}
	a.evalDepth++
	defer func() { a.evalDepth-- }()
	return expandBalancedTemplates(text, func(key string) string {
		if value, ok := lookupInputField(input, key); ok {
			return value
		}
		return a.lookupVariable(input, key)
	}, func(expr string) (string, error) {
		if isRuleExpression(expr) {
			value, err := a.GetString(ctx, expr, input)
			if err != nil {
				return "{{" + expr + "}}", nil
			}
			return value, nil
		}
		if a.ctx.Script == nil {
			return "{{" + expr + "}}", nil
		}
		value, err := a.ctx.Script.Eval(ctx, expr, input)
		if err != nil {
			return "{{" + expr + "}}", nil
		}
		return scriptTemplateString(value), nil
	})
}

func (a *Analyzer) renderTemplate(ctx context.Context, rule string, input any) (string, error) {
	if a.evalDepth >= maxEvalDepth {
		return "", ErrMaxEvalDepth
	}
	a.evalDepth++
	defer func() { a.evalDepth-- }()
	return expandBalancedTemplates(rule, func(key string) string {
		return a.lookupVariable(input, key)
	}, func(expr string) (string, error) {
		return a.evalTemplateExpr(ctx, expr, input)
	})
}

func (a *Analyzer) renderJSONPathTemplate(ctx context.Context, rule string, input any) (string, error) {
	if a.evalDepth >= maxEvalDepth {
		return "", ErrMaxEvalDepth
	}
	a.evalDepth++
	defer func() { a.evalDepth-- }()
	var err error
	out := jsonTplPattern.ReplaceAllStringFunc(rule, func(token string) string {
		if err != nil {
			return ""
		}
		loc := jsonTplPattern.FindStringIndex(token)
		if loc == nil || loc[0] != 0 || loc[1] != len(token) {
			return token
		}
		var value string
		value, err = a.GetString(ctx, "$"+token[2:len(token)-1], input)
		return value
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

func (a *Analyzer) evalTemplateExpr(ctx context.Context, expr string, input any) (string, error) {
	if a.evalDepth >= maxEvalDepth {
		return "", ErrMaxEvalDepth
	}
	a.evalDepth++
	defer func() { a.evalDepth-- }()
	switch expr {
	case "source.bookSourceUrl", "source.key":
		if a.ctx.SourceURL != "" {
			return a.ctx.SourceURL, nil
		}
		return a.ctx.BaseURL, nil
	}
	if strings.HasPrefix(expr, "$.") || strings.HasPrefix(expr, "$[") || strings.HasPrefix(expr, "$..") {
		copy := *a
		return copy.GetString(ctx, expr, input)
	}
	if key, ok := parseSingleQuotedCall(expr, "java.get"); ok {
		return a.lookupVariable(input, key), nil
	}
	if rule, ok := parseSingleQuotedCall(expr, "java.getString"); ok {
		return a.GetString(ctx, rule, input)
	}
	if arg, ok := parseJavaTimeFormatExpr(expr); ok {
		multiplier := int64(1)
		if before, ok := strings.CutSuffix(strings.TrimSpace(arg), "*1000"); ok {
			arg = strings.TrimSpace(before)
			multiplier = 1000
		}
		value, err := a.evalTemplateExpr(ctx, arg, input)
		if err != nil {
			return "", err
		}
		ms, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		ms *= multiplier
		if ms <= 0 {
			return "", nil
		}
		return time.UnixMilli(ms).Format("2006-01-02 15:04:05"), nil
	}
	if a.ctx.Script != nil {
		value, err := a.ctx.Script.Eval(ctx, expr, input)
		if err != nil {
			return "", err
		}
		return scriptTemplateString(value), nil
	}
	return expr, nil
}

func (a *Analyzer) makeUpStep(ctx context.Context, step sourceRule, input any) (sourceRule, error) {
	if !step.hasEval {
		return step, nil
	}
	if a.evalDepth >= maxEvalDepth {
		return step, ErrMaxEvalDepth
	}
	a.evalDepth++
	defer func() { a.evalDepth-- }()
	step.expanded = true
	expanded, err := expandBalancedTemplates(step.raw, func(key string) string {
		return a.lookupVariable(input, key)
	}, func(expr string) (string, error) {
		if isRuleExpression(expr) {
			return a.GetString(ctx, expr, input)
		}
		if a.ctx.Script == nil {
			return "{{" + expr + "}}", nil
		}
		value, evalErr := a.ctx.Script.Eval(ctx, expr, input)
		if evalErr != nil {
			return "", evalErr
		}
		return scriptTemplateString(value), nil
	})
	if err != nil {
		return step, err
	}
	step.splitReplace(expanded)
	return step, nil
}

func (a *Analyzer) evalSecondaryJSONStep(ctx context.Context, step sourceRule, input any) (any, error) {
	input = unwrapNativeObject(input)
	if err := a.putStepVars(ctx, step, input); err != nil {
		return nil, err
	}
	var err error
	step, err = a.makeUpStep(ctx, step, input)
	if err != nil {
		return nil, err
	}
	adapter, err := parsedJSONAdapter(input)
	if err != nil {
		return nil, err
	}
	val, err := adapter.ObjectCtx(ctx, normalizeJSONRule(step.rule))
	if err != nil {
		return nil, err
	}
	if step.replaceRegex != "" {
		val, err = applyReplace(val, step)
		if err != nil {
			return nil, err
		}
	}
	return val, nil
}

func isScalarXPathPrefix(rule string) bool {
	trimmed := strings.TrimSpace(rule)
	for _, fn := range xpathFunctionPrefixes {
		if strings.HasPrefix(trimmed, fn) {
			return true
		}
	}
	return false
}
