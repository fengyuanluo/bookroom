package script

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"

	"bookroom/internal/legado/platform/zhconv"
	urlrule "bookroom/internal/legado/rule/url"
)

var precompiledPrograms = struct {
	stringProto  *goja.Program
	byteArrayPkg *goja.Program
}{
	stringProto: goja.MustCompile("", `
if (!String.prototype.getBytes) {
  Object.defineProperty(String.prototype, "getBytes", {
    value: function(charset){ return __readerStringBytes(this.toString(), charset || "UTF-8"); },
    configurable: true
  });
}
if (!String.prototype.body) {
  Object.defineProperty(String.prototype, "body", {
    value: function(){ return this.toString(); },
    configurable: true
  });
}
if (!String.prototype.url) {
  Object.defineProperty(String.prototype, "url", {
    value: function(){ return ""; },
    configurable: true
  });
}
if (!String.prototype.code) {
  Object.defineProperty(String.prototype, "code", {
    value: function(){ return 200; },
    configurable: true
  });
}
if (!String.prototype.header) {
  Object.defineProperty(String.prototype, "header", {
    value: function(){ return ""; },
    configurable: true
  });
}
if (!String.prototype.headers) {
  Object.defineProperty(String.prototype, "headers", {
    value: function(){ return { get: function(){ return ""; } }; },
    configurable: true
  });
}
`, false),
	byteArrayPkg: goja.MustCompile("", `
var __ReaderByteArrayInputStream = ByteArrayInputStream;
var __ReaderByteArrayOutputStream = ByteArrayOutputStream;
var __ReaderGZIPInputStream = GZIPInputStream;
ByteArrayInputStream = function(value){ return __ReaderByteArrayInputStream(value); };
ByteArrayOutputStream = function(){ return __ReaderByteArrayOutputStream(); };
GZIPInputStream = function(value){ return __ReaderGZIPInputStream(value); };
`, false),
}

func (r *Runtime) installSafeGlobals(vm *goja.Runtime, runCtx evalContext) error {
	if err := hardenSandboxVM(vm, r.rewriteCache.RewriteErr); err != nil {
		return err
	}
	for _, name := range []string{"require", "process", "global", "globalThis", "window", "document", "XMLHttpRequest", "fetch"} {
		if err := vm.Set(name, goja.Undefined()); err != nil {
			return err
		}
	}
	if r.policy.AllowLog {
		if err := vm.Set("log", func(args ...any) { r.log(fmt.Sprint(args...)) }); err != nil {
			return err
		}
	}
	if err := vm.Set("cache", r.cacheBindings(vm, runCtx)); err != nil {
		return err
	}
	if err := vm.Set("java", r.javaBindings(vm, runCtx)); err != nil {
		return err
	}
	if err := vm.Set("org", jsoupBindings(vm)); err != nil {
		return err
	}
	if err := installJavaImporterCompat(vm); err != nil {
		return err
	}
	if err := freezeStringPrototype(vm); err != nil {
		return err
	}
	if r.policy.InfoMap != nil {
		if err := vm.Set("infoMap", NewInfoMapJSObject(vm, runCtx.ctx, r.policy.InfoMap)); err != nil {
			return err
		}
	}
	return vm.Set("cookie", r.cookie.Bindings())
}

func (r *Runtime) javaBindings(vm *goja.Runtime, runCtx evalContext) map[string]any {
	src := runCtx.src
	var analyzerContent any
	analyzerContentSet := false
	analyzerBaseURL := ""
	currentAnalyzerContent := func() any {
		if analyzerContentSet {
			return analyzerContent
		}
		value := vm.Get("result")
		if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
			return nil
		}
		return value.Export()
	}
	currentAnalyzerBaseURL := func() string {
		if analyzerBaseURL != "" {
			return analyzerBaseURL
		}
		return scriptAnalyzerBaseURL(vm)
	}
	var java map[string]any
	java = map[string]any{
		"getSource": func() any {
			if src == nil {
				return nil
			}
			return r.SourceBindings(runCtx.ctx, src, runCtx.refreshLib)
		},
		"getWebViewUA": func() string { return defaultWebViewUserAgent },
		"getUserAgent": func() string { return sourceUserAgent(src) },
		"androidId":    func() string { return legadoAndroidID },
		"toast":        func(msg any) { r.log(fmt.Sprint(msg)) },
		"longToast":    func(msg any) { r.log(fmt.Sprint(msg)) },
		"t2s":          func(value any) string { return zhconv.Convert("t2s", fmt.Sprint(value)) },
		"s2t":          func(value any) string { return zhconv.Convert("s2t", fmt.Sprint(value)) },
		"base64Encode": func(call goja.FunctionCall) goja.Value {
			flags := base64FlagNoWrap
			if len(call.Arguments) > 1 {
				flags = int(call.Argument(1).ToInteger())
			}
			return vm.ToValue(base64EncodeFlags([]byte(call.Argument(0).String()), flags))
		},
		"base64Decode": func(call goja.FunctionCall) goja.Value {
			decoded := base64DecodeLenient(optionalString(call, 0))
			charsetName := ""
			if len(call.Arguments) > 1 {
				if text, ok := call.Argument(1).Export().(string); ok {
					charsetName = text
				}
			}
			text, err := decodeCharset(decoded, charsetName)
			if err != nil {
				throwJS(vm, err)
			}
			return vm.ToValue(text)
		},
		"base64DecodeToByteArray": func(call goja.FunctionCall) goja.Value {
			text := optionalString(call, 0)
			if strings.TrimSpace(text) == "" {
				return goja.Null()
			}
			return vm.ToValue(base64DecodeLenient(text))
		},
		"md5Encode":       func(v any) string { sum := md5.Sum([]byte(fmt.Sprint(v))); return hex.EncodeToString(sum[:]) },
		"md5Encode16":     func(v any) string { return md5Encode16(fmt.Sprint(v)) },
		"digestHex":       func(data, alg any) string { return digestHex(fmt.Sprint(data), fmt.Sprint(alg)) },
		"digestBase64Str": func(data, alg any) string { return digestBase64Str(fmt.Sprint(data), fmt.Sprint(alg)) },
		"HMacHex":         func(data, alg, key any) string { return hmacHex(fmt.Sprint(data), fmt.Sprint(alg), fmt.Sprint(key)) },
		"HMacBase64": func(data, alg, key any) string {
			return base64EncodeFlags(hmacBytes([]byte(fmt.Sprint(data)), fmt.Sprint(alg), []byte(fmt.Sprint(key))), base64FlagNoWrap)
		},
		"hexDecodeToString": func(v any) string {
			decoded, err := hex.DecodeString(fmt.Sprint(v))
			if err != nil {
				return ""
			}
			return string(decoded)
		},
		"hexDecodeToByteArray": func(v any) goja.Value {
			decoded, err := hex.DecodeString(fmt.Sprint(v))
			if err != nil {
				return goja.Null()
			}
			return vm.ToValue(decoded)
		},
		"hexEncodeToString": func(v any) string { return hex.EncodeToString([]byte(fmt.Sprint(v))) },
		"strToBytes": func(call goja.FunctionCall) goja.Value {
			encoded, err := encodeCharset(call.Argument(0).String(), optionalString(call, 1))
			if err != nil {
				throwJS(vm, err)
			}
			return vm.ToValue(encoded)
		},
		"bytesToStr": func(call goja.FunctionCall) goja.Value {
			text, err := decodeCharset(bytesFromJSVMCtx(runCtx.ctx, vm, call.Argument(0)), optionalString(call, 1))
			if err != nil {
				throwJS(vm, err)
			}
			return vm.ToValue(text)
		},
		"createSymmetricCrypto": func(transformation, key any, iv ...any) map[string]any {
			var ivVal any
			if len(iv) > 0 {
				ivVal = iv[0]
			}
			return newSymmetricCryptoCompat(fmt.Sprint(transformation), key, ivVal)
		},
		"createAsymmetricCrypto": func(transformation any) map[string]any {
			return newAsymmetricCryptoCompat(fmt.Sprint(transformation))
		},
		"createSign": func(alg any) map[string]any {
			return newSignCompat(fmt.Sprint(alg), runCtx, vm)
		},
		"aesBase64DecodeToString": func(data, key, transformation, iv any) string {
			s, _ := aesBase64DecodeToString(fmt.Sprint(data), fmt.Sprint(key), fmt.Sprint(transformation), fmt.Sprint(iv))
			return s
		},
		"aesEncodeToBase64String": func(data, key, transformation, iv any) string {
			s, _ := aesEncodeToBase64String(fmt.Sprint(data), fmt.Sprint(key), fmt.Sprint(transformation), fmt.Sprint(iv))
			return s
		},
		"desEncodeToBase64String": func(data, key, transformation, iv any) string {
			s, _ := desEncodeToBase64String(fmt.Sprint(data), fmt.Sprint(key), fmt.Sprint(transformation), fmt.Sprint(iv))
			return s
		},
		"encodeURI": func(value any, charsetArgs ...any) string {
			cs := ""
			if len(charsetArgs) > 0 {
				cs = fmt.Sprint(charsetArgs[0])
			}
			return urlrule.EncodeURI(fmt.Sprint(value), cs)
		},
		"randomUUID": func() *goja.Object { return javaStringCompat(vm, randomUUIDString()) },
		"timeFormatUTC": func(value, pattern, offsetMS any) string {
			t, ok := coerceTimeValue(value)
			if !ok {
				return ""
			}
			offset := int64(0)
			switch v := offsetMS.(type) {
			case int:
				offset = int64(v)
			case int64:
				offset = v
			case float64:
				offset = int64(v)
			case string:
				offset, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			}
			return t.UTC().Add(offsetMillisecondsDuration(offset)).Format(javaTimeLayout(fmt.Sprint(pattern)))
		},
		"timeFormat": func(value any) string { return timeFormat(value) },
		"htmlFormat": func(value any) string { return htmlFormatKeepImg(fmt.Sprint(value)) },
		"toNumChapter": func(value goja.Value) goja.Value {
			if goja.IsUndefined(value) || goja.IsNull(value) {
				return goja.Null()
			}
			return vm.ToValue(toNumChapter(value.String()))
		},
		"toURL": func(call goja.FunctionCall) goja.Value {
			parsed, err := newJSURL(call.Argument(0).String(), optionalString(call, 1))
			if err != nil {
				throwJS(vm, err)
			}
			return vm.ToValue(parsed)
		},
		"put": func(key string, value any) any {
			r.cache.Put(runCtx.sourceKey, key, cacheValueString(value))
			return value
		},
		"get": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return goja.Undefined()
			}
			if len(call.Arguments) == 1 {
				key := call.Argument(0).String()
				if value, ok := getRuntimeVariable(vm, key); ok {
					return vm.ToValue(value)
				}
				if value, ok := r.cache.Get(runCtx.sourceKey, key); ok {
					return vm.ToValue(value)
				}
				return vm.ToValue("")
			}
			resp, err := r.fetchScriptCall(runCtx, vm, "GET", call, true)
			if err != nil && errors.Is(err, ErrMemoryBudget) {
				throwJS(vm, err)
			}
			return r.newScriptHTTPResponse(vm, resp, err)
		},
		"head": func(call goja.FunctionCall) goja.Value {
			resp, err := r.fetchScriptCall(runCtx, vm, "HEAD", call, true)
			if err != nil && errors.Is(err, ErrMemoryBudget) {
				throwJS(vm, err)
			}
			return r.newScriptHTTPResponse(vm, resp, err)
		},
		"post": func(call goja.FunctionCall) goja.Value {
			resp, err := r.fetchScriptCall(runCtx, vm, "POST", call, true)
			if err != nil && errors.Is(err, ErrMemoryBudget) {
				throwJS(vm, err)
			}
			return r.newScriptHTTPResponse(vm, resp, err)
		},
		"connect": func(call goja.FunctionCall) goja.Value {
			resp, err := r.fetchScriptCall(runCtx, vm, "GET", call, false)
			if err != nil && errors.Is(err, ErrMemoryBudget) {
				throwJS(vm, err)
			}
			return r.newScriptHTTPResponse(vm, resp, err)
		},
		"ajax": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return vm.ToValue("")
			}
			target := call.Argument(0).Export()
			if list, ok := target.([]any); ok {
				target = ""
				if len(list) > 0 {
					target = list[0]
				}
			}
			timeoutMS := optionalInt64(call, 1)
			resp, err := r.fetchScriptURL(runCtx, vm, fmt.Sprint(target), nil, timeoutMS)
			if err != nil {
				if errors.Is(err, ErrMemoryBudget) || errors.Is(err, ErrScriptTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					throwJS(vm, err)
				}
				return vm.ToValue(err.Error())
			}
			return vm.ToValue(string(resp.Body))
		},
		"ajaxAll": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return vm.NewArray()
			}
			urls := jsStringArrayCtx(runCtx.ctx, vm, call.Argument(0))
			skipRate := len(call.Arguments) > 1 && call.Argument(1).ToBoolean()
			return r.fetchBatchURLs(runCtx, vm, urls, 0, skipRate)
		},
		"ajaxTestAll": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return vm.NewArray()
			}
			urls := jsStringArrayCtx(runCtx.ctx, vm, call.Argument(0))
			timeoutMS := optionalInt64(call, 1)
			skipRate := len(call.Arguments) > 2 && call.Argument(2).ToBoolean()
			return r.fetchBatchURLs(runCtx, vm, urls, timeoutMS, skipRate)
		},
		"cacheContent": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 2 || r.cache == nil {
				return goja.Undefined()
			}
			key := strings.TrimSpace(call.Argument(0).String())
			val := call.Argument(1).String()
			if key != "" {
				r.cache.PutTTL(runCtx.sourceKey, "chapter_cache:"+key, val, 10*time.Minute)
			}
			return goja.Undefined()
		},
		"setContent": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || goja.IsUndefined(call.Argument(0)) || goja.IsNull(call.Argument(0)) {
				panic(vm.NewTypeError("content cannot be null"))
			}
			analyzerContent = call.Argument(0).Export()
			analyzerContentSet = true
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
				analyzerBaseURL = call.Argument(1).String()
			}
			return vm.ToValue(java)
		},
		"getString": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return vm.ToValue("")
			}
			input := currentAnalyzerContent()
			var fallback any
			if srcValue := vm.Get("src"); srcValue != nil && !goja.IsUndefined(srcValue) && !goja.IsNull(srcValue) {
				fallback = srcValue.Export()
			}
			unescape := true
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
				if enabled, ok := call.Argument(1).Export().(bool); ok {
					unescape = enabled
				} else {
					input = call.Argument(1).Export()
					fallback = nil
				}
			}
			value := r.scriptGetStringAt(runCtx.ctx, vm, input, fallback, call.Argument(0).String(), currentAnalyzerBaseURL())
			if unescape {
				value = html.UnescapeString(value)
			}
			if len(call.Arguments) > 2 && call.Argument(2).ToBoolean() {
				return vm.ToValue(urlrule.Absolute(currentAnalyzerBaseURL(), value))
			}
			return vm.ToValue(value)
		},
		"getStringList": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return goja.Null()
			}
			input := currentAnalyzerContent()
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
				input = call.Argument(1).Export()
			}
			values := r.scriptGetStringListAt(runCtx.ctx, vm, input, call.Argument(0).String(), currentAnalyzerBaseURL())
			if len(call.Arguments) > 2 && call.Argument(2).ToBoolean() {
				for i, value := range values {
					values[i] = urlrule.Absolute(currentAnalyzerBaseURL(), value)
				}
			}
			return vm.ToValue(values)
		},
		"getElements": func(ruleText any) goja.Value {
			return newElementCollection(vm, r.scriptGetElementsAt(runCtx.ctx, vm, currentAnalyzerContent(), fmt.Sprint(ruleText), currentAnalyzerBaseURL()))
		},
		"getElement": func(ruleText any) goja.Value {
			return r.scriptGetElementAt(runCtx.ctx, vm, currentAnalyzerContent(), fmt.Sprint(ruleText), currentAnalyzerBaseURL())
		},
		"getResponse":    func() goja.Value { return r.newScriptHTTPResponse(vm, currentBoundResponse(vm), nil) },
		"getStrResponse": func(_ ...any) goja.Value { return r.newScriptHTTPResponse(vm, currentBoundResponse(vm), nil) },
		"getCookie": func(call goja.FunctionCall) goja.Value {
			if key := optionalString(call, 1); key != "" {
				return vm.ToValue(r.cookie.GetKey(call.Argument(0).String(), key))
			}
			return vm.ToValue(r.cookie.GetCookie(call.Argument(0).String()))
		},
		"removeCookie": func(rawURL any) { r.cookie.RemoveCookie(fmt.Sprint(rawURL)) },
		"cacheFile": func(call goja.FunctionCall) goja.Value {
			var saveTime int64
			if len(call.Arguments) > 1 {
				saveTime = call.Argument(1).ToInteger()
			}
			text, err := r.cacheFile(runCtx, vm, call.Argument(0).String(), saveTime)
			if err != nil {
				throwJS(vm, err)
			}
			return vm.ToValue(text)
		},
		"importScript": func(path string) string {
			var text string
			var err error
			if strings.HasPrefix(path, "http") {
				text, err = r.cacheFile(runCtx, vm, path, 0)
			} else {
				text, err = newFileSandbox(r.policy.FileRoot, runCtx.sourceID, r.fileQuota).readText(path, "")
			}
			if err != nil {
				throwJS(vm, err)
			}
			if strings.TrimSpace(text) == "" {
				throwJS(vm, fmt.Errorf("%w: importScript empty: %s", ErrScriptFailed, path))
			}
			return text
		},
		"log": func(args ...any) any {
			r.log(fmt.Sprint(args...))
			if len(args) == 1 {
				return args[0]
			}
			return nil
		},
		"logType": func(value goja.Value) {
			if goja.IsUndefined(value) || goja.IsNull(value) {
				r.log("null")
				return
			}
			r.log(fmt.Sprintf("%T", value.Export()))
		},
		"queryTTF":       func(call goja.FunctionCall) goja.Value { return r.queryTTFValue(runCtx, vm, call) },
		"queryBase64TTF": func(call goja.FunctionCall) goja.Value { return r.queryTTFValue(runCtx, vm, call) },
		"replaceFont": func(call goja.FunctionCall) goja.Value {
			filter := len(call.Arguments) > 3 && call.Argument(3).ToBoolean()
			return vm.ToValue(replaceFont(call.Argument(0).String(), exportedTTF(call.Argument(1)), exportedTTF(call.Argument(2)), filter))
		},
		"reGetBook": func() bool {
			if reGetDepthFromContext(runCtx.ctx) >= maxReGetRecursionDepth {
				return false
			}
			if r.policy.OnReGetBook == nil {
				return false
			}
			bookPtr := boundBookPtr(vm)
			if bookPtr == nil {
				return false
			}
			nextCtx := withIncrementedReGetDepth(runCtx.ctx)
			return r.policy.OnReGetBook(nextCtx, bookPtr) == nil
		},
		"refreshTocUrl": func() string {
			if reGetDepthFromContext(runCtx.ctx) >= maxReGetRecursionDepth {
				return ""
			}
			if r.policy.OnRefreshTocURL == nil {
				return ""
			}
			bookPtr := boundBookPtr(vm)
			if bookPtr == nil {
				return ""
			}
			nextCtx := withIncrementedReGetDepth(runCtx.ctx)
			tocURL, err := r.policy.OnRefreshTocURL(nextCtx, bookPtr)
			if err != nil {
				return ""
			}
			return tocURL
		},
		"reUiView": func(args ...any) bool {
			deltaUp := true
			if len(args) > 0 {
				if b, ok := args[0].(bool); ok {
					deltaUp = b
				}
			}
			if r.policy.OnReUiView != nil {
				r.policy.OnReUiView(deltaUp)
			}
			return true
		},
		"upUiData": func(args ...any) bool {
			if r.policy.OnUpUiData != nil && len(args) > 0 {
				if m, ok := args[0].(map[string]any); ok {
					r.policy.OnUpUiData(m)
				}
			}
			return true
		},
	}
	for _, name := range []string{"webView", "webViewGetSource", "webViewGetOverrideUrl", "startBrowser", "startBrowserAwait", "getVerificationCode", "openUrl"} {
		java[name] = unsupportedAPI(vm, name)
	}
	for name, fn := range r.fileBindings(runCtx, vm) {
		java[name] = fn
	}
	return java
}
