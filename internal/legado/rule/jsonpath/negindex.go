package jsonpath

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (a *Adapter) evalNegativeIndexRule(rule string) (bool, any, error) {
	openIdx, closeIdx, negOffset, ok := findStandaloneNegativeBracket(rule)
	if !ok {
		return false, nil, nil
	}
	prefix := strings.TrimSpace(rule[:openIdx])
	suffix := strings.TrimSpace(rule[closeIdx+1:])
	if prefix == "" {
		return true, nil, fmt.Errorf("%w: %w: missing root before negative index in %q", ErrRuleParse, errJSONSyntax, rule)
	}
	if suffix != "" && suffix[0] != '.' && suffix[0] != '[' {
		return true, nil, fmt.Errorf("%w: %w: invalid token after negative index in %q", ErrRuleParse, errJSONSyntax, rule)
	}

	if strings.HasSuffix(prefix, "..") {
		base := strings.TrimSpace(strings.TrimSuffix(prefix, ".."))
		if base == "" {
			return true, nil, fmt.Errorf("%w: %w: invalid recursive path %q", ErrRuleParse, errJSONSyntax, rule)
		}
		var roots []any
		if base == "$" {
			roots = []any{a.data}
		} else {
			val, err := a.Object(base)
			if err != nil {
				return true, nil, err
			}
			roots = flatten(val)
		}
		var picked []any
		for _, root := range roots {
			for _, arr := range collectDescendantSlices(root) {
				if negOffset >= 1 && negOffset <= len(arr) {
					picked = append(picked, arr[len(arr)-negOffset])
				}
			}
		}
		if len(picked) == 0 {
			return true, nil, fmt.Errorf("%w: %w: index -%d out of bounds", ErrRuleParse, errEmptyTraversal, negOffset)
		}
		if suffix == "" {
			return true, picked, nil
		}
		out, err := applySuffixToPicked(picked, suffix)
		return true, out, err
	}

	var baseVal any
	if prefix == "$" {
		baseVal = a.data
	} else {
		var err error
		baseVal, err = a.Object(prefix)
		if err != nil {
			return true, nil, err
		}
	}

	if hasAmbiguousSelector(prefix) {
		var picked []any
		for _, target := range flatten(baseVal) {
			if arr, ok := target.([]any); ok && negOffset >= 1 && negOffset <= len(arr) {
				picked = append(picked, arr[len(arr)-negOffset])
			}
		}
		if len(picked) == 0 {
			return true, nil, fmt.Errorf("%w: %w: index -%d out of bounds", ErrRuleParse, errEmptyTraversal, negOffset)
		}
		if suffix == "" {
			return true, picked, nil
		}
		out, err := applySuffixToPicked(picked, suffix)
		return true, out, err
	}

	arr, isSlice := baseVal.([]any)
	if !isSlice {
		return true, nil, fmt.Errorf("%w: %w: unsupported value type %T for select", ErrRuleParse, errEmptyTraversal, baseVal)
	}
	if negOffset < 1 || negOffset > len(arr) {
		return true, nil, fmt.Errorf("%w: %w: index -%d out of bounds", ErrRuleParse, errEmptyTraversal, negOffset)
	}
	picked := arr[len(arr)-negOffset]
	if suffix == "" {
		return true, picked, nil
	}
	val, err := NewFromData(picked).Object("$" + suffix)
	return true, val, err
}

func applySuffixToPicked(picked []any, suffix string) (any, error) {
	subRule := "$" + suffix
	var out []any
	for _, item := range picked {
		val, err := NewFromData(item).Object(subRule)
		if err != nil {
			if errors.Is(err, errEmptyTraversal) {
				continue
			}
			return nil, err
		}
		out = append(out, flatten(val)...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %w: empty suffix traversal %q", ErrRuleParse, errEmptyTraversal, suffix)
	}
	return out, nil
}

func findStandaloneNegativeBracket(rule string) (openIdx, closeIdx, negOffset int, ok bool) {
	inSingle := false
	inDouble := false
	escaped := false
	parenDepth := 0
	for i := 0; i < len(rule); i++ {
		c := rule[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && (inSingle || inDouble) {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			if parenDepth > 0 {
				continue
			}
			end := strings.IndexByte(rule[i+1:], ']')
			if end < 0 {
				return 0, 0, 0, false
			}
			inner := strings.TrimSpace(rule[i+1 : i+1+end])
			if strings.HasPrefix(inner, "-") && len(inner) > 1 {
				digits := strings.TrimSpace(inner[1:])
				if isASCIIDigits(digits) {
					n, err := strconv.Atoi(digits)
					if err == nil && n > 0 {
						return i, i + 1 + end, n, true
					}
				}
			}
		}
	}
	return 0, 0, 0, false
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasAmbiguousSelector(path string) bool {
	return strings.Contains(path, "..") ||
		strings.Contains(path, "*") ||
		strings.Contains(path, "?(") ||
		strings.Contains(path, ":")
}

func collectDescendantSlices(v any) [][]any {
	var out [][]any
	var walk func(any)
	walk = func(cur any) {
		switch typed := cur.(type) {
		case []any:
			out = append(out, typed)
			for _, elem := range typed {
				walk(elem)
			}
		case map[string]any:
			for _, val := range typed {
				walk(val)
			}
		}
	}
	walk(v)
	return out
}
