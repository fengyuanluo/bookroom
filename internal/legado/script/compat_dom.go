package script

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/dop251/goja"

	"bookroom/internal/legado/rule"
	urlrule "bookroom/internal/legado/rule/url"
)

type vmAnalyzerScript struct {
	r  *Runtime
	vm *goja.Runtime
}

func (s vmAnalyzerScript) Eval(ctx context.Context, scriptText string, input any) (any, error) {
	return vmRequestEvaluator(s.r, s.vm)(ctx, scriptText, input)
}

func vmRequestEvaluator(r *Runtime, vm *goja.Runtime) urlrule.Evaluator {
	return func(ctx context.Context, scriptText string, input any) (any, error) {
		prev := vm.Get("result")
		if prev == nil {
			prev = goja.Undefined()
		}
		runCtx := r.newEvalContext(ctx, nil, nil)
		defer runCtx.releaseBudget()
		if err := vm.Set("result", r.prepareBindingValue(vm, runCtx, "result", input)); err != nil {
			return nil, err
		}
		defer func() { _ = vm.Set("result", prev) }()
		val, err := r.runScriptCached(vm, "requestoption.js", scriptText)
		if err != nil {
			return nil, err
		}
		return val.Export(), nil
	}
}

func newElementCollection(vm *goja.Runtime, values []any) *goja.Object {
	normalized := make([]any, 0, len(values))
	for _, v := range values {
		if sel, ok := v.(*goquery.Selection); ok && sel != nil {
			b, token := newSelectionBindingTracked(vm, sel)
			trackSelectionTokenForVM(vm, token)
			normalized = append(normalized, b)
		} else {
			normalized = append(normalized, v)
		}
	}
	values = normalized
	collection := vm.NewArray()
	for i, v := range values {
		_ = collection.Set(strconv.Itoa(i), v)
	}
	define := func(name string, method any) {
		_ = collection.DefineDataProperty(name, vm.ToValue(method), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE)
	}
	define("toArray", func() *goja.Object { return collection })
	define("size", func() int { return len(values) })
	define("get", func(index int) goja.Value {
		if index < 0 || index >= len(values) {
			return goja.Undefined()
		}
		return collection.Get(strconv.Itoa(index))
	})
	define("first", func() goja.Value {
		if len(values) == 0 {
			return goja.Null()
		}
		return collection.Get("0")
	})
	define("text", func() string {
		parts := make([]string, 0, len(values))
		for _, v := range values {
			if sel := selectionFromBinding(v); sel != nil {
				if t := strings.TrimSpace(sel.Text()); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, " ")
	})
	define("attr", func(name string) string {
		for _, v := range values {
			if sel := selectionFromBinding(v); sel != nil {
				attr, _ := sel.Attr(name)
				return attr
			}
		}
		return ""
	})
	define("html", func() string {
		parts := make([]string, 0, len(values))
		for _, v := range values {
			if sel := selectionFromBinding(v); sel != nil {
				if h, err := sel.Html(); err == nil {
					parts = append(parts, h)
				}
			}
		}
		return strings.Join(parts, "\n")
	})
	define("select", func(selector string) *goja.Object {
		var selected []any
		for _, v := range values {
			if sel := selectionFromBinding(v); sel != nil {
				sel.Find(selector).Each(func(_ int, item *goquery.Selection) {
					selected = append(selected, newSelectionBinding(vm, item))
				})
			}
		}
		return newElementCollection(vm, selected)
	})
	define("selectFirst", func(selector string) goja.Value {
		for _, v := range values {
			if sel := selectionFromBinding(v); sel != nil {
				if first := sel.Find(selector).First(); first.Length() > 0 {
					return vm.ToValue(newSelectionBinding(vm, first))
				}
			}
		}
		return goja.Null()
	})
	return collection
}

func newSelectionBinding(vm *goja.Runtime, sel *goquery.Selection) map[string]any {
	b, token := newSelectionBindingTracked(vm, sel)
	trackSelectionTokenForVM(vm, token)
	return b
}

func newSelectionBindingTracked(vm *goja.Runtime, sel *goquery.Selection) (map[string]any, string) {
	token := rule.RegisterSelection(sel)
	var binding map[string]any
	binding = map[string]any{
		"__selection": token, // opaque token, not the Go pointer (F-46)
		"select": func(r string) *goja.Object {
			vals := make([]any, 0, sel.Find(r).Length())
			sel.Find(r).Each(func(_ int, item *goquery.Selection) { vals = append(vals, newSelectionBinding(vm, item)) })
			return newElementCollection(vm, vals)
		},
		"parentNode": func() map[string]any { return newSelectionBinding(vm, sel.Parent().First()) },
		"previousElementSibling": func() any {
			if prev := sel.Prev().First(); prev.Length() > 0 {
				return newSelectionBinding(vm, prev)
			}
			return nil
		},
		"first": func() map[string]any { return binding },
		"selectFirst": func(r string) any {
			if first := sel.Find(r).First(); first.Length() > 0 {
				return newSelectionBinding(vm, first)
			}
			return nil
		},
		"hasClass": func(name string) bool { return sel.HasClass(name) },
		"text":     func() string { return strings.TrimSpace(sel.Text()) },
		"attr":     func(name string) string { v, _ := sel.Attr(name); return v },
		"html":     func() string { v, _ := sel.Html(); return v },
		"toString": func() string { v, _ := goquery.OuterHtml(sel); return v },
	}
	return binding, token
}

func trackSelectionTokenForVM(vm *goja.Runtime, token string) {
	if vm == nil || token == "" {
		return
	}
	st := getOrCreateVMGuardState(vm)
	st.mu.Lock()
	if st.selectionTokens == nil {
		st.selectionTokens = make(map[string]struct{})
	}
	st.selectionTokens[token] = struct{}{}
	st.mu.Unlock()
}

func jsoupBindings(vm *goja.Runtime) map[string]any {
	return map[string]any{"jsoup": map[string]any{"Jsoup": jsoupClassBindings(vm)}}
}

func jsoupClassBindings(vm *goja.Runtime) map[string]any {
	return map[string]any{
		"parse": func(raw any) (*goja.Object, error) {
			checkVMGuard(vm)
			text := fmt.Sprint(raw)
			if len(text) > maxJSRegexInputBytes {
				return nil, fmt.Errorf("%w: html input exceeds size limit", ErrScriptFailed)
			}
			doc, err := goquery.NewDocumentFromReader(strings.NewReader(text))
			if err != nil {
				return nil, err
			}
			return newElementCollection(vm, []any{newSelectionBinding(vm, doc.Selection)}), nil
		},
	}
}

func selectionFromBinding(v any) *goquery.Selection {
	if sel, ok := v.(*goquery.Selection); ok {
		return sel
	}
	if m, ok := v.(map[string]any); ok {
		if sel, ok := m["__selection"].(*goquery.Selection); ok {
			return sel
		}
		if token, ok := m["__selection"].(string); ok {
			return rule.SelectionFromToken(token)
		}
	}
	return nil
}
