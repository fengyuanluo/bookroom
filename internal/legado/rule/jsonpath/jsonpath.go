package jsonpath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/PaesslerAG/gval"
	pjsonpath "github.com/PaesslerAG/jsonpath"

	"bookroom/internal/legado/rule/lru"
	"bookroom/internal/legado/rule/parser"
	"bookroom/internal/legado/rule/regex"
)

var (
	ErrInvalidJSON    = errors.New("invalid json")
	ErrRuleParse      = errors.New("rule_parse_failed")
	errJSONSyntax     = errors.New("jsonpath syntax error")
	errEmptyTraversal = errors.New("jsonpath empty traversal")
)

var regexMatchOperator = gval.InfixEvalOperator("=~", func(a, b gval.Evaluable) (gval.Evaluable, error) {
	return func(ctx context.Context, v any) (any, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		av, err := a(ctx, v)
		if err != nil {
			return nil, err
		}
		bv, err := b(ctx, v)
		if err != nil {
			return nil, err
		}
		left := ""
		if av != nil {
			if s, ok := av.(string); ok {
				left = s
			} else {
				left = fmt.Sprint(av)
			}
		}
		pattern := ""
		if bv != nil {
			if s, ok := bv.(string); ok {
				pattern = s
			} else {
				pattern = fmt.Sprint(bv)
			}
		}
		matched, err := regex.MatchStringCtx(ctx, strings.TrimSpace(pattern), left)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %v", ErrRuleParse, err)
		}
		return matched, nil
	}, nil
})

var regexFilterPattern = regexp.MustCompile(`(=~)\s*/((?:[^/\\]|\\.)*)/([a-zA-Z]*)`)

func normalizeRegexFilter(rule string) string {
	if !strings.Contains(rule, "=~") || !regexFilterPattern.MatchString(rule) {
		return rule
	}
	return regexFilterPattern.ReplaceAllStringFunc(rule, func(m string) string {
		sub := regexFilterPattern.FindStringSubmatch(m)
		pattern := strings.ReplaceAll(sub[2], `\/`, `/`)
		return sub[1] + strconv.Quote(pattern)
	})
}

var language = gval.NewLanguage(
	pjsonpath.Language(),
	gval.Arithmetic(),
	gval.Text(),
	gval.PropositionalLogic(),
	regexMatchOperator,
)

const evaluableCacheSize = 512

type evaluableResult struct {
	eval gval.Evaluable
	err  error
}

var evaluableCache = lru.NewWithLimits[string, evaluableResult](evaluableCacheSize, 4<<20, func(k string, _ evaluableResult) int64 {
	return int64(len(k))*4 + 256
})

func compilePath(path string) (gval.Evaluable, error) {
	result := evaluableCache.GetOrCompute(path, func() evaluableResult {
		eval, err := language.NewEvaluable(path)
		return evaluableResult{eval: eval, err: err}
	})
	return result.eval, result.err
}

type Adapter struct {
	data any
}

func New(input string) (*Adapter, error) {
	var data any
	if err := json.Unmarshal([]byte(input), &data); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}
	return &Adapter{data: data}, nil
}

func NewFromData(data any) *Adapter {
	return &Adapter{data: data}
}

func (a *Adapter) Object(rule string) (any, error) {
	return a.ObjectCtx(context.Background(), rule)
}

func (a *Adapter) ObjectCtx(ctx context.Context, rule string) (any, error) {
	rule = trimJSONPrefix(rule)
	rule = normalizeRule(rule)
	if rule == "" {
		return nil, fmt.Errorf("%w: empty jsonpath", ErrRuleParse)
	}
	if handled, value, err := a.evalNegativeIndexRule(rule); handled {
		return value, err
	}
	eval, err := compilePath(rule)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %v", ErrRuleParse, errJSONSyntax, err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	value, err := eval(ctx, a.data)
	if err != nil {
		if isEmptyTraversalMsg(err.Error()) {
			return nil, fmt.Errorf("%w: %w: %v", ErrRuleParse, errEmptyTraversal, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrRuleParse, err)
	}
	return value, nil
}

func trimJSONPrefix(rule string) string {
	rule = strings.TrimSpace(rule)
	if len(rule) >= 6 && strings.EqualFold(rule[:6], "@json:") {
		return strings.TrimSpace(rule[6:])
	}
	return rule
}

func normalizeRule(rule string) string {
	rule = normalizeDotBracket(rule)
	return normalizeSingleQuotedStrings(normalizeRegexFilter(rule))
}

func normalizeDotBracket(rule string) string {
	if !strings.Contains(rule, ".[") {
		return rule
	}
	var out strings.Builder
	out.Grow(len(rule))
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(rule); i++ {
		c := rule[i]
		if escaped {
			out.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && (inSingle || inDouble) {
			out.WriteByte(c)
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			out.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			out.WriteByte(c)
			continue
		}
		if !inSingle && !inDouble && c == '.' && i+1 < len(rule) && rule[i+1] == '[' && (i == 0 || rule[i-1] != '.') {
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

func normalizeSingleQuotedStrings(rule string) string {
	if !strings.Contains(rule, "'") {
		return rule
	}
	var out strings.Builder
	for i := 0; i < len(rule); {
		if rule[i] != '\'' {
			out.WriteByte(rule[i])
			i++
			continue
		}
		i++
		var value strings.Builder
		closed := false
		for i < len(rule) {
			if rule[i] == '\'' {
				i++
				closed = true
				break
			}
			if rule[i] == '\\' && i+1 < len(rule) {
				next := rule[i+1]
				switch next {
				case '\'', '\\':
					value.WriteByte(next)
				case 'n':
					value.WriteByte('\n')
				case 'r':
					value.WriteByte('\r')
				case 't':
					value.WriteByte('\t')
				default:
					value.WriteByte('\\')
					value.WriteByte(next)
				}
				i += 2
				continue
			}
			value.WriteByte(rule[i])
			i++
		}
		if !closed {
			return rule
		}
		encoded, _ := json.Marshal(value.String())
		out.Write(encoded)
	}
	return out.String()
}

func (a *Adapter) List(rule string) ([]any, error) {
	return a.ListCtx(context.Background(), rule)
}

func (a *Adapter) ListCtx(ctx context.Context, rule string) ([]any, error) {
	return a.valuesCtx(ctx, rule)
}

func (a *Adapter) Strings(rule string) ([]string, error) {
	return a.StringsCtx(context.Background(), rule)
}

func (a *Adapter) StringsCtx(ctx context.Context, rule string) ([]string, error) {
	values, err := a.valuesCtx(ctx, rule)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, stringify(value))
	}
	return out, nil
}

func (a *Adapter) String(rule string) (string, error) {
	return a.StringCtx(context.Background(), rule)
}

func (a *Adapter) StringCtx(ctx context.Context, rule string) (string, error) {
	values, err := a.StringsCtx(ctx, rule)
	if err != nil {
		return "", err
	}
	return strings.Join(values, "\n"), nil
}

func (a *Adapter) values(rule string) ([]any, error) {
	return a.valuesCtx(context.Background(), rule)
}

func (a *Adapter) valuesCtx(ctx context.Context, rule string) ([]any, error) {
	chain, err := parser.Split(strings.TrimSpace(rule), "&&", "||", "%%")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRuleParse, err)
	}
	var results [][]any
	for _, step := range chain.Steps {
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
		}
		value, err := a.ObjectCtx(ctx, step.Raw)
		if err != nil {
			if errors.Is(err, errEmptyTraversal) {
				continue
			}
			return nil, err
		}
		values := flatten(value)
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
	var out []any
	for _, values := range results {
		out = append(out, values...)
	}
	return out, nil
}

func isEmptyTraversalMsg(msg string) bool {
	if strings.Contains(msg, "unknown key ") || strings.Contains(msg, " out of bounds") {
		return true
	}
	idx := strings.Index(msg, "unsupported value type ")
	return idx >= 0 && strings.Contains(msg[idx:], " for select")
}

func flatten(value any) []any {
	if value == nil {
		return nil
	}
	if values, ok := value.([]any); ok {
		return values
	}
	return []any{value}
}

func stringify(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	default:
		raw, err := json.Marshal(v)
		if err == nil {
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				var s string
				if json.Unmarshal(raw, &s) == nil {
					return s
				}
			}
			return string(raw)
		}
		return fmt.Sprint(v)
	}
}

func interleave(results [][]any) []any {
	if len(results) == 0 {
		return nil
	}
	var out []any
	for i := range results[0] {
		for _, values := range results {
			if i < len(values) {
				out = append(out, values[i])
			}
		}
	}
	return out
}
