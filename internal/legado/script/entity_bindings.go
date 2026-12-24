package script

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/rule"
	"bookroom/internal/legado/rule/jsonpath"
)

func (r *Runtime) prepareBindingValue(vm *goja.Runtime, runCtx evalContext, key string, value any) any {
	if check, ok := value.(HTTPCheckInput); ok && key == "result" {
		return r.newScriptHTTPResponse(vm, check.Resp, check.Err)
	}
	if resp, ok := value.(*domain.FetchResponse); ok && resp != nil && key == "result" {
		return r.newScriptHTTPResponse(vm, resp, nil)
	}
	if im, ok := value.(*InfoMap); ok && im != nil {
		return NewInfoMapJSObject(vm, runCtx.ctx, im)
	}
	if sel, ok := value.(*goquery.Selection); ok && sel != nil {
		b, token := newSelectionBindingTracked(vm, sel)
		trackSelectionTokenForVM(vm, token)
		return b
	}
	if key == "result" {
		reflected := reflect.ValueOf(value)
		if reflected.IsValid() && (reflected.Kind() == reflect.Slice || reflected.Kind() == reflect.Array) {
			if _, isBytes := value.([]byte); !isBytes {
				values := make([]any, reflected.Len())
				for i := range values {
					values[i] = reflected.Index(i).Interface()
				}
				return newElementCollection(vm, values)
			}
		}
	}
	switch key {
	case "book":
		if b, ok := value.(*domain.Book); ok && b != nil {
			setBoundBook(vm, b) // host-side only; JS never sees the pointer (F-46)
			return bookBindingMapWithVM(vm, b)
		}
		if sb, ok := value.(*domain.SearchBook); ok && sb != nil {
			b := sb.ToBook()
			setBoundBook(vm, &b)
			return bookBindingMapWithVM(vm, &b)
		}
	case "chapter":
		if c, ok := value.(*domain.BookChapter); ok && c != nil {
			return chapterBindingMapWithVM(vm, c)
		}
	}
	return value
}

const (
	maxBigVarKeyBytes   = 256
	maxBigVarValueBytes = 1 << 20 // 1 MiB per entry
	maxBigVarEntries    = 64
	maxBigVarTotalBytes = 4 << 20 // 4 MiB cumulative per entity
)

func putBoundedBigVariable(vm *goja.Runtime, store *map[string]string, name string, raw any) string {
	v := variableValueString(raw)
	if len(name) > maxBigVarKeyBytes || len(v) > maxBigVarValueBytes {
		if vm != nil {
			throwRangeError(vm, "putBigVariable entry exceeds size limit")
		}
		return ""
	}
	if *store == nil {
		*store = map[string]string{}
	}
	if v == "" {
		delete(*store, name)
		return ""
	}
	prev, exists := (*store)[name]
	if !exists && len(*store) >= maxBigVarEntries {
		if vm != nil {
			throwRangeError(vm, "putBigVariable entry count limit exceeded")
		}
		return ""
	}
	var total int64
	for k, existing := range *store {
		total += int64(len(k) + len(existing))
	}
	if exists {
		total -= int64(len(name) + len(prev))
	}
	if total+int64(len(name)+len(v)) > maxBigVarTotalBytes {
		if vm != nil {
			throwRangeError(vm, "putBigVariable cumulative storage limit exceeded")
		}
		return ""
	}
	if vm != nil && len(v) > 0 {
		chargeVMAlloc(vm, int64(len(v)))
	}
	(*store)[name] = v
	return v
}

func bookBindingMap(b *domain.Book) map[string]any {
	return bookBindingMapWithVM(nil, b)
}

func bookBindingMapWithVM(vm *goja.Runtime, b *domain.Book) map[string]any {
	return map[string]any{
		"name":               b.Name,
		"author":             b.Author,
		"bookUrl":            b.BookURL,
		"tocUrl":             b.TocURL,
		"origin":             b.Origin,
		"originName":         b.OriginName,
		"kind":               b.Kind,
		"coverUrl":           b.CoverURL,
		"customCoverUrl":     b.CustomCoverURL,
		"intro":              b.Intro,
		"customIntro":        b.CustomIntro,
		"type":               b.Type,
		"wordCount":          b.WordCount,
		"latestChapterTitle": b.LatestChapterTitle,
		"originOrder":        b.OriginOrder,
		"variable":           b.Variable,
		"getRealAuthor":      func() string { return b.GetRealAuthor() },
		"getDisplayCover":    func() string { return b.GetDisplayCover() },
		"getDisplayIntro":    func() string { return b.GetDisplayIntro() },
		"getVariable":        func(name string) string { return compatGetVariable(&b.Variable, name) },
		"putVariable": func(name string, raw any) string {
			v := variableValueString(raw)
			if len(name) > maxVariableNameBytes || len(v) > maxVariableValueBytes {
				if vm != nil {
					throwRangeError(vm, "putVariable exceeds size limit")
				}
				return ""
			}
			return compatPutVariable(&b.Variable, name, raw)
		},
		"putBigVariable": func(name string, raw any) string {
			return putBoundedBigVariable(vm, &b.BigVariables, name, raw)
		},
		"getBigVariable": func(name string) string {
			if b.BigVariables == nil {
				return ""
			}
			return b.BigVariables[name]
		},
	}
}

func chapterBindingMap(c *domain.BookChapter) map[string]any {
	return chapterBindingMapWithVM(nil, c)
}

func chapterBindingMapWithVM(vm *goja.Runtime, c *domain.BookChapter) map[string]any {
	return map[string]any{
		"url":         c.URL,
		"title":       c.Title,
		"isVolume":    c.IsVolume,
		"baseUrl":     c.BaseURL,
		"bookUrl":     c.BookURL,
		"index":       c.Index,
		"isVip":       c.IsVIP,
		"isPay":       c.IsPay,
		"resourceUrl": c.ResourceURL,
		"tag":         c.Tag,
		"wordCount":   c.WordCount,
		"variable":    c.Variable,
		"imgUrl":      c.ImgURL,
		"lyric":       c.Lyric,
		"danmaku":     c.Danmaku,
		"update":      func() bool { return true },
		"putImgUrl":   func(u any) string { c.ImgURL = fmt.Sprint(u); return c.ImgURL },
		"putLyric":    func(l any) string { c.Lyric = fmt.Sprint(l); return c.Lyric },
		"putDanmaku":  func(d any) string { c.Danmaku = fmt.Sprint(d); return c.Danmaku },
		"getVariable": func(name string) string { return compatGetVariable(&c.Variable, name) },
		"putVariable": func(name string, raw any) string {
			v := variableValueString(raw)
			if len(name) > maxVariableNameBytes || len(v) > maxVariableValueBytes {
				if vm != nil {
					throwRangeError(vm, "putVariable exceeds size limit")
				}
				return ""
			}
			return compatPutVariable(&c.Variable, name, raw)
		},
		"putBigVariable": func(name string, raw any) string {
			return putBoundedBigVariable(vm, &c.BigVariables, name, raw)
		},
		"getBigVariable": func(name string) string {
			if c.BigVariables == nil {
				return ""
			}
			return c.BigVariables[name]
		},
	}
}

func boundBookPtr(vm *goja.Runtime) *domain.Book {
	st := getVMGuardState(vm)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.boundBook
}

func setBoundBook(vm *goja.Runtime, b *domain.Book) {
	st := getOrCreateVMGuardState(vm)
	st.mu.Lock()
	st.boundBook = b
	st.mu.Unlock()
}

func (r *Runtime) cacheFile(runCtx evalContext, vm *goja.Runtime, rawURL string, saveTime int64) (string, error) {
	key := "cacheFile:" + md5Encode16(rawURL)
	if text, ok := r.cache.Get(runCtx.sourceKey, key); ok && text != "" {
		return text, nil
	}
	resp, err := r.fetchScriptURL(runCtx, vm, rawURL, nil, 0)
	if err != nil {
		return "", err
	}
	text := string(resp.Body)
	var ttl int64
	if saveTime > 0 {
		ttl = saveTime
	}
	r.cache.PutTTL(runCtx.sourceKey, key, text, offsetSecondsDuration(ttl))
	return text, nil
}

func (r *Runtime) scriptGetStringAt(ctx context.Context, vm *goja.Runtime, input, fallback any, ruleText, baseURL string) string {
	ruleText = strings.TrimSpace(ruleText)
	if ruleText == "" {
		return ""
	}
	a := rule.NewAnalyzer(rule.Context{
		BaseURL:     baseURL,
		RedirectURL: baseURL,
		SourceURL:   scriptAnalyzerSourceURL(vm),
		Script:      vmAnalyzerScript{r: r, vm: vm},
		MaxRegexIn:  4 << 20,
	})
	if value, err := a.GetStringRaw(ctx, ruleText, input); err == nil && value != "" {
		return value
	}
	if fallback != nil {
		if value, err := a.GetStringRaw(ctx, ruleText, fallback); err == nil {
			return value
		}
	}
	return ""
}

func (r *Runtime) scriptGetStringListAt(ctx context.Context, vm *goja.Runtime, input any, ruleText, baseURL string) []string {
	ruleText = strings.TrimSpace(ruleText)
	if ruleText == "" {
		return nil
	}
	a := rule.NewAnalyzer(rule.Context{
		BaseURL:     baseURL,
		RedirectURL: baseURL,
		SourceURL:   scriptAnalyzerSourceURL(vm),
		Script:      vmAnalyzerScript{r: r, vm: vm},
		MaxRegexIn:  4 << 20,
	})
	values, err := a.GetStringList(ctx, ruleText, input)
	if err != nil {
		return nil
	}
	return values
}

func (r *Runtime) scriptGetElementsAt(ctx context.Context, vm *goja.Runtime, input any, ruleText, baseURL string) []any {
	ruleText = strings.TrimSpace(ruleText)
	if ruleText == "" {
		return nil
	}
	a := rule.NewAnalyzer(rule.Context{
		BaseURL:     baseURL,
		RedirectURL: baseURL,
		SourceURL:   scriptAnalyzerSourceURL(vm),
		Script:      vmAnalyzerScript{r: r, vm: vm},
		MaxRegexIn:  4 << 20,
	})
	elements, err := a.GetElements(ctx, ruleText, input)
	if err != nil {
		return nil
	}
	out := make([]any, 0, len(elements))
	for _, element := range elements {
		if sel, ok := element.(*goquery.Selection); ok {
			b, token := newSelectionBindingTracked(vm, sel)
			trackSelectionTokenForVM(vm, token)
			out = append(out, b)
			continue
		}
		out = append(out, element)
	}
	return out
}

func (r *Runtime) scriptGetElementAt(ctx context.Context, vm *goja.Runtime, input any, ruleText, baseURL string) goja.Value {
	text := strings.TrimSpace(scriptInputString(input))
	if text != "" && (text[0] == '{' || text[0] == '[') && json.Valid([]byte(text)) {
		if adapter, err := jsonpath.New(text); err == nil {
			if value, err := adapter.Object(normalizeScriptJSONRule(ruleText)); err == nil {
				return vm.ToValue(value)
			}
		}
	}
	return newElementCollection(vm, r.scriptGetElementsAt(ctx, vm, input, ruleText, baseURL))
}
