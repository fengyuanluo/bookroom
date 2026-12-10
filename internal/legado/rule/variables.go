package rule

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"bookroom/internal/legado/domain"
)

func (a *Analyzer) putStepVars(ctx context.Context, step sourceRule, input any) error {
	for _, entry := range step.putMap {
		value, err := a.evalPutRule(ctx, entry.Value, input)
		if err != nil {
			return err
		}
		a.storeVariable(input, entry.Key, value)
		a.writeVar(entry.Key, value)
	}
	return nil
}

func (a *Analyzer) evalPutRule(ctx context.Context, rule string, input any) (string, error) {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return "", nil
	}
	if !isRuleShapedValue(rule) {
		if value, ok := lookupInputField(input, rule); ok {
			return value, nil
		}
		return rule, nil
	}
	return a.GetString(ctx, rule, input)
}

func isRuleShapedValue(rule string) bool {
	if strings.HasPrefix(rule, "@") || strings.HasPrefix(rule, "$") || strings.HasPrefix(rule, "{{") {
		return true
	}
	if strings.Contains(rule, "{{") || strings.Contains(rule, "@get:{") {
		return true
	}
	if len(rule) >= 2 && (rule[0] == '"' || rule[0] == '\'') && rule[len(rule)-1] == rule[0] {
		return isRuleShapedValue(rule[1 : len(rule)-1])
	}
	return strings.Contains(rule, "@") || strings.Contains(rule, "{{")
}

func decodeVariables(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err == nil {
		return out
	}
	loose := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &loose); err == nil {
		for key, value := range loose {
			out[key] = asString(value)
		}
		return out
	}
	return nil
}

func lookupInputField(input any, key string) (string, bool) {
	switch value := input.(type) {
	case map[string]any:
		item, ok := value[key]
		if !ok {
			return "", false
		}
		return asString(item), true
	case map[string]string:
		item, ok := value[key]
		return item, ok
	default:
		return "", false
	}
}

func (a *Analyzer) lookupVariable(input any, key string) string {
	switch key {
	case "bookName":
		if value, ok := carrierStringField(a.ctx.Book, "Name", "name"); ok {
			return value
		}
	case "title":
		if value, ok := carrierStringField(a.ctx.Chapter, "Title", "title"); ok {
			return value
		}
	}
	if value, ok := lookupInputField(input, key); ok && value != "" {
		return value
	}
	if value, ok := a.vars[key]; ok && value != "" {
		return value
	}
	if value, ok := lookupVariableFromContext(input, key); ok {
		return value
	}
	if value, ok := lookupVariableFromContext(nil, key, &a.ctx); ok {
		return value
	}
	return a.vars[key]
}

func carrierStringField(carrier any, field, mapKey string) (string, bool) {
	var value string
	switch typed := carrier.(type) {
	case nil:
		return "", false
	case map[string]any:
		raw, ok := typed[mapKey]
		if !ok || raw == nil {
			return "", false
		}
		value = asString(raw)
	case map[string]string:
		value = typed[mapKey]
	default:
		rv := reflect.ValueOf(carrier)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return "", false
			}
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			return "", false
		}
		fv := rv.FieldByName(field)
		if !fv.IsValid() || fv.Kind() != reflect.String {
			return "", false
		}
		value = fv.String()
	}
	return value, value != ""
}

func lookupVariableFromContext(input any, key string, ctx ...*Context) (string, bool) {
	var current *Context
	if len(ctx) > 0 {
		current = ctx[0]
	}
	for _, carrier := range variableCarriers(input, current) {
		if value, ok := lookupVariableFromCarrier(carrier, key); ok {
			return value, true
		}
	}
	return "", false
}

func lookupVariableFromCarrier(carrier any, key string) (string, bool) {
	switch typed := carrier.(type) {
	case map[string]any:
		if raw, ok := typed["variable"].(string); ok {
			if value, ok := decodeVariableEntry(raw, key); ok {
				return value, true
			}
		}
		if getter, ok := typed["getVariable"].(func(string) string); ok {
			value := getter(key)
			if strings.TrimSpace(value) != "" && !looksLikeVariablePayload(value) {
				return value, true
			}
		}
		if getter, ok := typed["getVariable"].(func(...any) string); ok {
			value := getter()
			if value, ok := decodeVariableEntry(value, key); ok {
				return value, true
			}
		}
	case map[string]string:
		if raw, ok := typed["variable"]; ok {
			if value, ok := decodeVariableEntry(raw, key); ok {
				return value, true
			}
		}
	default:
		return lookupVariableFromStructCarrier(carrier, key)
	}
	return "", false
}

func lookupVariableFromStructCarrier(carrier any, key string) (string, bool) {
	switch typed := carrier.(type) {
	case *domain.Book:
		return decodeVariableEntry(typed.Variable, key)
	case *domain.BookChapter:
		return decodeVariableEntry(typed.Variable, key)
	}
	rv := reflect.ValueOf(carrier)
	if !rv.IsValid() {
		return "", false
	}
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "", false
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return "", false
	}
	field := rv.FieldByName("Variable")
	if !field.IsValid() || field.Kind() != reflect.String {
		return "", false
	}
	return decodeVariableEntry(field.String(), key)
}

func decodeVariableEntry(raw, key string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	values := decodeVariables(raw)
	if len(values) == 0 {
		return "", false
	}
	value, ok := values[key]
	return value, ok && value != ""
}

func (a *Analyzer) storeVariable(input any, key, value string) {
	for _, carrier := range variableCarriers(input, &a.ctx) {
		if storeVariableOnCarrier(carrier, key, value) {
			return
		}
	}
}

func variableCarriers(input any, ctx *Context) []any {
	carriers := make([]any, 0, 3)
	if container, ok := input.(map[string]any); ok {
		for _, name := range []string{"chapter", "book", "source"} {
			if raw, ok := container[name]; ok && raw != nil {
				carriers = append(carriers, raw)
			}
		}
	}
	if ctx != nil {
		for _, raw := range []any{ctx.Chapter, ctx.Book, ctx.Source} {
			if raw != nil {
				carriers = append(carriers, raw)
			}
		}
	}
	return carriers
}

func storeVariableOnCarrier(carrier any, key, value string) bool {
	switch typed := carrier.(type) {
	case map[string]any:
		if setter, ok := typed["putVariable"].(func(string, any) string); ok {
			setter(key, value)
			if raw, ok := typed["variable"].(string); ok {
				vars := decodeVariables(raw)
				if vars == nil {
					vars = map[string]string{}
				}
				vars[key] = value
				if encoded, err := json.Marshal(vars); err == nil {
					typed["variable"] = string(encoded)
				}
			}
			return true
		}
		if setter, ok := typed["putVariable"].(func(string, any) bool); ok {
			setter(key, value)
			return true
		}
		if setter, ok := typed["setVariable"].(func(string) bool); ok {
			var vars map[string]string
			if raw, ok := typed["variable"].(string); ok {
				vars = decodeVariables(raw)
			}
			if vars == nil {
				vars = map[string]string{}
			}
			vars[key] = value
			if encoded, err := json.Marshal(vars); err == nil {
				setter(string(encoded))
				typed["variable"] = string(encoded)
				return true
			}
		}
	case map[string]string:
		vars := decodeVariables(typed["variable"])
		if vars == nil {
			vars = map[string]string{}
		}
		vars[key] = value
		if encoded, err := json.Marshal(vars); err == nil {
			typed["variable"] = string(encoded)
			return true
		}
	default:
		return storeVariableOnStructCarrier(carrier, key, value)
	}
	return false
}

func storeVariableOnStructCarrier(carrier any, key, value string) bool {
	rv := reflect.ValueOf(carrier)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() {
		return false
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return false
	}
	field := elem.FieldByName("Variable")
	if !field.IsValid() || field.Kind() != reflect.String || !field.CanSet() {
		return false
	}
	vars := decodeVariables(field.String())
	if vars == nil {
		vars = map[string]string{}
	}
	vars[key] = value
	if encoded, err := json.Marshal(vars); err == nil {
		field.SetString(string(encoded))
		return true
	}
	return false
}

func looksLikeVariablePayload(value string) bool {
	value = strings.TrimSpace(value)
	return strings.HasPrefix(value, "{") && strings.HasSuffix(value, "}")
}
