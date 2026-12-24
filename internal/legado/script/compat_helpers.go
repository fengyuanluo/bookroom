package script

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	urlrule "bookroom/internal/legado/rule/url"
)

func sourceUserAgent(src *domain.BookSource) string {
	if src != nil {
		for k, v := range parseHeaderJSONString(src.Header) {
			if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
				return v
			}
		}
	}
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
}

func scriptAnalyzerBaseURL(vm *goja.Runtime) string {
	if vm == nil {
		return ""
	}
	if v := vm.Get("baseUrl"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		return strings.TrimSpace(fmt.Sprint(v.Export()))
	}
	return ""
}

func scriptAnalyzerSourceURL(vm *goja.Runtime) string {
	if vm == nil {
		return ""
	}
	v := vm.Get("source")
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	if m, ok := v.Export().(map[string]any); ok {
		if u, ok := m["bookSourceUrl"]; ok && strings.TrimSpace(fmt.Sprint(u)) != "" {
			return strings.TrimSpace(fmt.Sprint(u))
		}
		if k, ok := m["key"]; ok {
			return strings.TrimSpace(fmt.Sprint(k))
		}
	}
	return ""
}

func sourceKeyFromBindings(src *domain.BookSource, bindings Bindings) string {
	if src != nil && strings.TrimSpace(src.BookSourceURL) != "" {
		return src.BookSourceURL
	}
	if m, ok := bindings["source"].(map[string]any); ok {
		if v, ok := m["bookSourceUrl"]; ok && strings.TrimSpace(fmt.Sprint(v)) != "" {
			return fmt.Sprint(v)
		}
		if v, ok := m["key"]; ok && strings.TrimSpace(fmt.Sprint(v)) != "" {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func currentBoundResponse(vm *goja.Runtime) *domain.FetchResponse {
	if vm == nil {
		return nil
	}
	v := vm.Get("__response")
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	switch r := v.Export().(type) {
	case *domain.FetchResponse:
		return r
	case domain.FetchResponse:
		return &r
	default:
		return nil
	}
}

func getRuntimeVariable(vm *goja.Runtime, key string) (any, bool) {
	if v, ok := getVariableFromJSObject(vm, vm.Get("__variables"), key); ok {
		return v, true
	}
	for _, name := range []string{"chapter", "book"} {
		b := vm.Get(name)
		if b == nil || goja.IsUndefined(b) || goja.IsNull(b) {
			continue
		}
		if m, ok := b.Export().(map[string]any); ok {
			if getter, ok := m["getVariable"].(func(string) string); ok {
				if val := getter(key); val != "" {
					return val, true
				}
			}
		}
	}
	return nil, false
}

func getVariableFromJSObject(vm *goja.Runtime, val goja.Value, key string) (any, bool) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, false
	}
	if m, ok := val.Export().(map[string]any); ok {
		got, ok := m[key]
		return got, ok
	}
	got := val.ToObject(vm).Get(key)
	return got.Export(), !goja.IsUndefined(got) && !goja.IsNull(got)
}

func decodeVariableMap(raw string) map[string]any {
	vars := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &vars); err != nil || vars == nil {
			return map[string]any{}
		}
	}
	return vars
}

func compatGetVariable(raw *string, key string) string {
	if raw == nil {
		return ""
	}
	return variableValueString(decodeVariableMap(*raw)[key])
}

func compatPutVariable(raw *string, key string, val any) string {
	if raw == nil {
		return variableValueString(val)
	}
	vars := decodeVariableMap(*raw)
	if val == nil {
		delete(vars, key)
	} else {
		vars[key] = variableValueString(val)
	}
	if enc, err := json.Marshal(vars); err == nil {
		*raw = string(enc)
	}
	return variableValueString(val)
}

func variableValueString(value any) string {
	switch t := value.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		if enc, err := json.Marshal(t); err == nil {
			return string(enc)
		}
		return fmt.Sprint(t)
	}
}

func bytesFromJS(value any) []byte {
	return bytesFromJSVMCtx(context.Background(), nil, value)
}

func bytesFromJSVMCtx(ctx context.Context, vm *goja.Runtime, value any) []byte {
	if ctx == nil && vm != nil {
		ctx = vmContext(vm)
	}
	switch t := value.(type) {
	case nil:
		return nil
	case []byte:
		if len(t) > maxJSByteArrayLen {
			throwRangeError(vm, fmt.Sprintf("byte array length %d exceeds limit %d", len(t), maxJSByteArrayLen))
		}
		if vm != nil && len(t) >= 4096 {
			chargeVMAlloc(vm, int64(len(t)))
		}
		return append([]byte(nil), t...)
	case string:
		if len(t) > maxJSByteArrayLen {
			throwRangeError(vm, fmt.Sprintf("byte string length %d exceeds limit %d", len(t), maxJSByteArrayLen))
		}
		return []byte(t)
	case goja.Value:
		if goja.IsUndefined(t) || goja.IsNull(t) {
			return nil
		}
		exported := t.Export()
		switch ev := exported.(type) {
		case goja.ArrayBuffer:
			raw := ev.Bytes()
			if len(raw) > maxJSByteArrayLen {
				throwRangeError(vm, fmt.Sprintf("ArrayBuffer length %d exceeds limit %d", len(raw), maxJSByteArrayLen))
			}
			if vm != nil && len(raw) >= 4096 {
				chargeVMAlloc(vm, int64(len(raw)))
			}
			return append([]byte(nil), raw...)
		case []byte:
			if len(ev) > maxJSByteArrayLen {
				throwRangeError(vm, fmt.Sprintf("byte array length %d exceeds limit %d", len(ev), maxJSByteArrayLen))
			}
			if vm != nil && len(ev) >= 4096 {
				chargeVMAlloc(vm, int64(len(ev)))
			}
			return append([]byte(nil), ev...)
		}
		if obj, ok := t.(*goja.Object); ok {
			if lv := obj.Get("length"); lv != nil && !goja.IsUndefined(lv) && !goja.IsNull(lv) {
				rawLen := lv.ToInteger()
				if rawLen < 0 || rawLen > maxJSAllocBytes {
					if vm != nil {
						throwRangeError(vm, fmt.Sprintf("byte array length %d out of bounds [0, %d]", rawLen, maxJSAllocBytes))
					}
					return nil
				}
				if vm != nil && rawLen >= 4096 {
					chargeVMAlloc(vm, rawLen)
				}
				length := int(rawLen)
				out := make([]byte, 0, min(length, 4096))
				for i := 0; i < length; i++ {
					if i&255 == 0 {
						if vm != nil {
							checkVMGuard(vm)
						}
						if ctx != nil && ctx.Err() != nil {
							if vm != nil {
								throwJS(vm, ctx.Err())
							}
							return nil
						}
					}
					elem := obj.Get(strconv.Itoa(i))
					if elem == nil || goja.IsUndefined(elem) || goja.IsNull(elem) {
						out = append(out, 0)
					} else {
						out = append(out, byte(elem.ToInteger()))
					}
				}
				return out
			}
		}
		if _, stillGV := exported.(goja.Value); !stillGV {
			return bytesFromJSVMCtx(ctx, vm, exported)
		}
		return nil
	case []any:
		if len(t) > maxJSAllocBytes {
			throwRangeError(vm, fmt.Sprintf("byte slice length %d exceeds limit %d", len(t), maxJSAllocBytes))
		}
		if vm != nil && len(t) >= 4096 {
			chargeVMAlloc(vm, int64(len(t)))
		}
		out := make([]byte, 0, len(t))
		for i, item := range t {
			if i&255 == 0 {
				if vm != nil {
					checkVMGuard(vm)
				}
				if ctx != nil && ctx.Err() != nil {
					if vm != nil {
						throwJS(vm, ctx.Err())
					}
					return nil
				}
			}
			switch b := item.(type) {
			case int:
				out = append(out, byte(b))
			case int64:
				out = append(out, byte(b))
			case float64:
				out = append(out, byte(int(b)))
			case byte:
				out = append(out, b)
			}
		}
		return out
	case map[string]any:
		if raw, ok := t["key"]; ok {
			return bytesFromJSVMCtx(ctx, vm, raw)
		}
		if raw, ok := t["iv"]; ok {
			return bytesFromJSVMCtx(ctx, vm, raw)
		}
		return nil
	default:
		return []byte(fmt.Sprint(value))
	}
}

func writeBytesToJSArray(target goja.Value, data []byte) {
	if goja.IsUndefined(target) || goja.IsNull(target) {
		return
	}
	if obj := target.ToObject(nil); obj != nil {
		for i, b := range data {
			_ = obj.Set(strconv.Itoa(i), int(b))
		}
	}
}

func parseCustomURL(raw string) urlrule.CustomURL { return urlrule.ParseCustom(raw) }

func parseHeaderJSONString(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(strings.ToLower(raw), "@js:") || strings.HasPrefix(strings.ToLower(raw), "<js>") {
		return map[string]string{}
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err == nil {
		return out
	}
	for k, v := range urlrule.ParseHeaderObject(raw) {
		out[k] = fmt.Sprint(v)
	}
	return out
}

func mergeAnyHeaders(target map[string]any, value any) {
	switch t := value.(type) {
	case map[string]any:
		for k, v := range t {
			target[k] = v
		}
	case map[string]string:
		for k, v := range t {
			target[k] = v
		}
	case string:
		nested := map[string]string{}
		if err := json.Unmarshal([]byte(t), &nested); err == nil {
			for k, v := range nested {
				target[k] = v
			}
			return
		}
		for k, v := range urlrule.ParseHeaderObject(t) {
			target[k] = v
		}
	}
}

func rejectReservedHeaders(headers map[string]any, runCtx evalContext) error {
	for k := range headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "host", "connection", "content-length", "transfer-encoding", "keep-alive":
			return runCtx.wrap(ErrScriptFailed, fmt.Errorf("%s header is reserved", k))
		}
	}
	return nil
}

func mergeHeaders(headers map[string]string, value any) {
	switch t := value.(type) {
	case map[string]any:
		for k, v := range t {
			headers[k] = fmt.Sprint(v)
		}
	case map[string]string:
		for k, v := range t {
			headers[k] = v
		}
	case string:
		nested := map[string]string{}
		if err := json.Unmarshal([]byte(t), &nested); err == nil {
			for k, v := range nested {
				headers[k] = v
			}
			return
		}
		for k, v := range urlrule.ParseHeaderObject(t) {
			headers[k] = fmt.Sprint(v)
		}
	}
}

func normalizeScriptOptions(value any) map[string]any {
	switch t := value.(type) {
	case map[string]any:
		return t
	case map[string]string:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[k] = v
		}
		return out
	case string:
		out := map[string]any{}
		if err := json.Unmarshal([]byte(t), &out); err == nil {
			return out
		}
	}
	return map[string]any{}
}

func compatLookupMap(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{"get": func(string) any { return nil }}
	}
	parsed := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return map[string]any{"get": func(string) any { return nil }}
	}
	out := make(map[string]any, len(parsed)+1)
	for k, v := range parsed {
		out[k] = v
	}
	out["get"] = func(key string) any { return parsed[key] }
	return out
}

func scriptInputString(input any) string {
	switch v := input.(type) {
	case nil:
		return ""
	case string:
		return v
	case []byte:
		return string(v)
	default:
		if raw, err := json.Marshal(v); err == nil {
			return string(raw)
		}
		return fmt.Sprint(v)
	}
}

func normalizeScriptJSONRule(r string) string {
	r = strings.TrimSpace(r)
	if len(r) >= 6 && strings.EqualFold(r[:6], "@json:") {
		r = strings.TrimSpace(r[6:])
	}
	if r == "" || strings.HasPrefix(r, "$") || strings.HasPrefix(r, "@") {
		if strings.HasPrefix(r, "$.[") {
			return "$" + strings.TrimPrefix(r, "$.")
		}
		return r
	}
	if strings.HasPrefix(r, ".[") {
		return "$" + strings.TrimPrefix(r, ".")
	}
	if strings.HasPrefix(r, ".") {
		return "$" + r
	}
	return "$." + r
}

func stripSourceSuffix(raw string) string {
	if i := strings.Index(raw, "##"); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.IndexAny(raw, "#＃"); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

// NormalizeSourceKey strips Legado #/##/＃ URL suffixes. It is ONLY for
// rate-limit grouping and the JS-visible source.key, where Legado semantics
// group suffix variants together. It must never namespace caches or other
// per-source state: an attacker source whose URL is a victim URL plus
// "#anything" would share the victim namespace (F-23).
func NormalizeSourceKey(raw string) string {
	return stripSourceSuffix(strings.TrimSpace(raw))
}

// SourceNamespaceKey returns the isolation namespace for per-source state
// (JS cache/cacheFile/importScript, temp vars, chapter cache, InfoMap).
// It prefers the stable SourceID and otherwise hashes the FULL source URL
// including any # suffix, so suffix variants never collide (F-23).
func SourceNamespaceKey(sourceID, rawURL string) string {
	if id := strings.TrimSpace(sourceID); id != "" {
		return "id:" + id
	}
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return "url:" + hex.EncodeToString(sum[:])
}

var reservedBindings = map[string]bool{
	"require": true, "process": true, "global": true, "globalThis": true,
	"window": true, "document": true, "XMLHttpRequest": true, "fetch": true,
	"java": true, "cache": true, "cookie": true, "log": true, "org": true,
	"JavaImporter": true, "Packages": true, "Base64": true,
	"ByteArrayInputStream": true, "ByteArrayOutputStream": true, "GZIPInputStream": true, "__readerStringBytes": true,
}

func isForbiddenBinding(key string) bool {
	return reservedBindings[key]
}
