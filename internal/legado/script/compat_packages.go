package script

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"

	"bookroom/internal/legado/domain"
	urlrule "bookroom/internal/legado/rule/url"
)

func offsetMillisecondsDuration(ms int64) time.Duration {
	return time.Duration(ms) * time.Millisecond
}

func offsetSecondsDuration(sec int64) time.Duration {
	return time.Duration(sec) * time.Second
}

func throwJS(vm *goja.Runtime, err error) {
	panic(vm.NewGoError(err))
}

func unsupportedAPI(vm *goja.Runtime, name string) func(goja.FunctionCall) goja.Value {
	return func(goja.FunctionCall) goja.Value {
		throwJS(vm, domain.NewUnsupportedBrowserError("java."+name))
		return goja.Undefined()
	}
}

func optionalString(call goja.FunctionCall, index int) string {
	if len(call.Arguments) <= index {
		return ""
	}
	value := call.Argument(index)
	if goja.IsUndefined(value) || goja.IsNull(value) {
		return ""
	}
	return value.String()
}

func optionalInt64(call goja.FunctionCall, index int) int64 {
	if index < 0 || len(call.Arguments) <= index {
		return 0
	}
	value := call.Argument(index)
	if goja.IsUndefined(value) || goja.IsNull(value) {
		return 0
	}
	return value.ToInteger()
}

func scriptCallContext(parent context.Context, call goja.FunctionCall, timeoutIndex int) (context.Context, context.CancelFunc) {
	if ms := optionalInt64(call, timeoutIndex); ms > 0 {
		return context.WithTimeout(parent, time.Duration(ms)*time.Millisecond)
	}
	return context.WithCancel(parent)
}

func jsStringArrayCtx(ctx context.Context, vm *goja.Runtime, value goja.Value) []string {
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return nil
	}
	obj := value.ToObject(vm)
	if obj == nil {
		return nil
	}
	lv := obj.Get("length")
	if lv == nil || goja.IsUndefined(lv) || goja.IsNull(lv) {
		return nil
	}
	rawLen := lv.ToInteger()
	if rawLen < 0 || rawLen > maxJSStringArrayLen {
		if vm != nil {
			throwRangeError(vm, fmt.Sprintf("string array length %d out of bounds [0, %d]", rawLen, maxJSStringArrayLen))
		}
		return nil
	}
	length := int(rawLen)
	out := make([]string, 0, min(length, 256))
	for i := 0; i < length; i++ {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			if vm != nil {
				throwJS(vm, ctx.Err())
			}
			return nil
		}
		out = append(out, obj.Get(strconv.Itoa(i)).String())
	}
	return out
}

func installJavaImporterCompat(vm *goja.Runtime) error {
	if err := vm.Set("__readerStringBytes", func(value any, charset ...any) []byte {
		cs := ""
		if len(charset) > 0 {
			cs = fmt.Sprint(charset[0])
		}
		return encodeStringBytes(fmt.Sprint(value), cs)
	}); err != nil {
		return err
	}
	if _, err := vm.RunProgram(precompiledPrograms.stringProto); err != nil {
		return err
	}
	if err := vm.Set("JavaImporter", func(call goja.ConstructorCall) *goja.Object {
		obj := vm.NewObject()
		proto := vm.NewObject()
		_ = proto.Set("importPackage", func(args ...any) {})
		_ = proto.Set("importClass", func(args ...any) {})
		_ = obj.SetPrototype(proto)
		return obj
	}); err != nil {
		return err
	}
	packages := vm.NewObject()
	javaPkg := vm.NewObject()
	javaLangPkg := vm.NewObject()
	javaNetPkg := vm.NewObject()
	javaUtilPkg := vm.NewObject()
	javaUtilUUIDPkg := vm.NewObject()
	javaxPkg := vm.NewObject()
	javaxCryptoPkg := vm.NewObject()
	javaxCryptoSpecPkg := vm.NewObject()
	androidPkg := vm.NewObject()
	androidUtilPkg := vm.NewObject()
	androidOsPkg := vm.NewObject()
	androidBuildPkg := vm.NewObject()
	cnPkg := vm.NewObject()
	hutoolPkg := vm.NewObject()
	hutoolCorePkg := vm.NewObject()
	hutoolCryptoPkg := vm.NewObject()
	hutoolCryptoSymmetricPkg := vm.NewObject()
	orgPkg := vm.NewObject()
	orgJsoupPkg := vm.NewObject()

	_ = javaLangPkg.Set("String", func(value any, charset ...any) *goja.Object {
		cs := ""
		if len(charset) > 0 {
			cs = fmt.Sprint(charset[0])
		}
		return javaStringCompat(vm, stringFromJavaValue(value, cs))
	})
	urlEncoder := map[string]any{
		"encode": func(value any, charset ...any) string {
			cs := ""
			if len(charset) > 0 {
				cs = fmt.Sprint(charset[0])
			}
			return urlrule.EncodeURI(fmt.Sprint(value), cs)
		},
	}
	_ = javaNetPkg.Set("URLEncoder", urlEncoder)
	_ = javaUtilUUIDPkg.Set("randomUUID", func() *goja.Object { return javaStringCompat(vm, randomUUIDString()) })
	_ = javaUtilPkg.Set("UUID", javaUtilUUIDPkg)
	_ = javaPkg.Set("lang", javaLangPkg)
	_ = javaPkg.Set("net", javaNetPkg)
	_ = javaPkg.Set("util", javaUtilPkg)
	_ = javaxCryptoPkg.Set("spec", javaxCryptoSpecPkg)
	_ = javaxPkg.Set("crypto", javaxCryptoPkg)
	_ = androidBuildPkg.Set("MODEL", "Reader")
	_ = androidBuildPkg.Set("MANUFACTURER", "Reader")
	_ = androidOsPkg.Set("Build", androidBuildPkg)
	_ = androidPkg.Set("util", androidUtilPkg)
	_ = androidPkg.Set("os", androidOsPkg)
	_ = hutoolCryptoPkg.Set("symmetric", hutoolCryptoSymmetricPkg)
	_ = hutoolPkg.Set("core", hutoolCorePkg)
	_ = hutoolPkg.Set("crypto", hutoolCryptoPkg)
	_ = cnPkg.Set("hutool", hutoolPkg)
	_ = packages.Set("android", androidPkg)
	_ = packages.Set("java", javaPkg)
	_ = packages.Set("javax", javaxPkg)
	_ = packages.Set("cn", cnPkg)

	jsoupClass := jsoupClassBindings(vm)
	_ = orgJsoupPkg.Set("Jsoup", jsoupClass)
	_ = orgPkg.Set("jsoup", orgJsoupPkg)
	_ = packages.Set("org", orgPkg)

	_ = vm.Set("Packages", packages)
	_ = vm.Set("android", androidPkg)
	_ = vm.Set("URLEncoder", urlEncoder)
	_ = vm.Set("Jsoup", jsoupClass)
	_ = vm.Set("importClass", func(args ...any) {})
	_ = vm.Set("DigestUtil", map[string]any{
		"md5Hex": func(v any) string { sum := md5.Sum([]byte(fmt.Sprint(v))); return hex.EncodeToString(sum[:]) },
	})
	_ = vm.Set("StrUtil", map[string]any{
		"reverse": func(v any) string {
			in := []rune(fmt.Sprint(v))
			for i, j := 0, len(in)-1; i < j; i, j = i+1, j-1 {
				in[i], in[j] = in[j], in[i]
			}
			return string(in)
		},
	})
	_ = vm.Set("ZipUtil", map[string]any{
		"gzip": func(v any, _ any) []byte {
			var buf bytes.Buffer
			w := gzip.NewWriter(&buf)
			_, _ = w.Write([]byte(fmt.Sprint(v)))
			_ = w.Close()
			return buf.Bytes()
		},
	})
	base64Compat := map[string]any{
		"DEFAULT":    0,
		"NO_PADDING": 1,
		"NO_WRAP":    2,
		"CRLF":       4,
		"URL_SAFE":   8,
		"encodeToString": func(call goja.FunctionCall) goja.Value {
			raw := bytesFromJSVMCtx(vmContext(vm), vm, call.Argument(0))
			flags := int(optionalInt64(call, 1))
			enc := androidBase64Encoding(flags)
			outLen := enc.EncodedLen(len(raw))
			if outLen > maxJSAllocBytes {
				throwRangeError(vm, "Base64.encodeToString allocation limit exceeded")
			}
			if outLen > 0 {
				chargeVMAlloc(vm, int64(outLen))
			}
			return vm.ToValue(enc.EncodeToString(raw))
		},
		"decode": func(call goja.FunctionCall) goja.Value {
			flags := int(optionalInt64(call, 1))
			enc := androidBase64Encoding(flags)
			raw := bytesFromJSVMCtx(vmContext(vm), vm, call.Argument(0))
			decoded, err := enc.DecodeString(strings.TrimSpace(string(raw)))
			if err != nil {
				decoded = decodeBase64Bytes(strings.TrimSpace(string(raw)))
			}
			if len(decoded) > maxJSAllocBytes {
				throwRangeError(vm, "Base64.decode allocation limit exceeded")
			}
			if len(decoded) > 0 {
				chargeVMAlloc(vm, int64(len(decoded)))
			}
			return vm.ToValue(decoded)
		},
		"getDecoder": func() map[string]any {
			return map[string]any{"decode": func(value any) []byte {
				decoded := decodeBase64Bytes(fmt.Sprint(value))
				if len(decoded) > maxJSAllocBytes {
					throwRangeError(vm, "Base64.decode allocation limit exceeded")
				}
				if len(decoded) > 0 {
					chargeVMAlloc(vm, int64(len(decoded)))
				}
				return decoded
			}}
		},
	}
	_ = vm.Set("Base64", base64Compat)
	_ = androidUtilPkg.Set("Base64", base64Compat)
	_ = vm.Set("Arrays", map[string]any{
		"copyOfRange": func(value goja.Value, start, end int) []byte {
			data := bytesFromJSVMCtx(vmContext(vm), vm, value)
			start = max(0, start)
			end = min(len(data), end)
			if start > end {
				start = end
			}
			return append([]byte(nil), data[start:end]...)
		},
	})
	secretKeySpec := func(value goja.Value, alg any) map[string]any {
		return map[string]any{"key": bytesFromJSVMCtx(vmContext(vm), vm, value), "algorithm": fmt.Sprint(alg)}
	}
	_ = vm.Set("SecretKeySpec", secretKeySpec)
	_ = javaxCryptoSpecPkg.Set("SecretKeySpec", secretKeySpec)
	desKeySpec := func(value goja.Value) map[string]any {
		return map[string]any{"key": bytesFromJSVMCtx(vmContext(vm), vm, value), "algorithm": "DES"}
	}
	_ = vm.Set("DESKeySpec", desKeySpec)
	_ = javaxCryptoSpecPkg.Set("DESKeySpec", desKeySpec)
	ivSpec := func(value goja.Value) map[string]any {
		return map[string]any{"iv": bytesFromJSVMCtx(vmContext(vm), vm, value)}
	}
	_ = vm.Set("IvParameterSpec", ivSpec)
	_ = javaxCryptoSpecPkg.Set("IvParameterSpec", ivSpec)
	skf := map[string]any{"getInstance": func(_ any) map[string]any {
		return map[string]any{"generateSecret": func(spec any) any { return spec }}
	}}
	_ = vm.Set("SecretKeyFactory", skf)
	_ = javaxCryptoPkg.Set("SecretKeyFactory", skf)
	macCompat := map[string]any{"getInstance": func(alg any) map[string]any {
		st := &javaMacCompat{algorithm: fmt.Sprint(alg)}
		return map[string]any{"init": st.init, "doFinal": st.doFinal}
	}}
	_ = vm.Set("Mac", macCompat)
	_ = javaxCryptoPkg.Set("Mac", macCompat)
	cipherCompat := map[string]any{
		"ENCRYPT_MODE": 1,
		"DECRYPT_MODE": 2,
		"getInstance": func(trans any) map[string]any {
			st := &javaCipherCompat{transformation: fmt.Sprint(trans)}
			return map[string]any{"init": st.init, "doFinal": st.doFinal}
		},
	}
	_ = vm.Set("Cipher", cipherCompat)
	_ = javaxCryptoPkg.Set("Cipher", cipherCompat)
	newHutoolCipher := func(alg string) func(any, any, any, ...any) map[string]any {
		return func(mode, padding, key any, iv ...any) map[string]any {
			var ivVal any
			if len(iv) > 0 {
				ivVal = iv[0]
			}
			return newSymmetricCryptoCompat(fmt.Sprintf("%s/%s/%s", alg, mode, padding), key, ivVal)
		}
	}
	_ = hutoolCryptoSymmetricPkg.Set("AES", newHutoolCipher("AES"))
	_ = hutoolCryptoSymmetricPkg.Set("DES", newHutoolCipher("DES"))
	_ = vm.Set("ByteArrayInputStream", func(v goja.Value) map[string]any {
		return map[string]any{"data": bytesFromJSVMCtx(vmContext(vm), vm, v), "close": func() {}}
	})
	_ = vm.Set("ByteArrayOutputStream", func() map[string]any {
		s := &javaByteArrayOutputStream{vm: vm}
		return map[string]any{"write": s.write, "close": s.close, "toString": s.String}
	})
	_ = vm.Set("GZIPInputStream", func(in any) map[string]any {
		s := newJavaGZIPInputStream(vm, in)
		return map[string]any{"read": s.read, "close": s.close}
	})
	_, err := vm.RunProgram(precompiledPrograms.byteArrayPkg)
	return err
}

var rhinoLetConditionPattern = regexp.MustCompile(`\blet\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*([^)]*?)\s*\)\s*([^)\r\n]+)`)

func rewriteJavaCompatScript(script string) string {
	out, err := rewriteJavaCompatScriptErr(script)
	if err != nil {
		return `throw new RangeError("script AST nesting depth limit exceeded");`
	}
	return out
}

func rewriteJavaCompatScriptErr(script string) (string, error) {
	out := rewriteRhinoCompat(script)
	return rewriteRegExpAndConcatErr(out)
}

func rewriteRhinoCompat(script string) string {
	program, err := parser.ParseFile(nil, "", script, 0)
	if err != nil {
		return rhinoLetConditionPattern.ReplaceAllString(script, `($1 = $2, $3)`)
	}
	type span struct {
		start, end  int
		replacement string
	}
	var spans []span
	for _, stmt := range program.Body {
		if lexical, ok := stmt.(*ast.LexicalDeclaration); ok && lexical.Token == token.LET && len(lexical.List) == 1 {
			start, end := int(lexical.Idx0())-1, int(lexical.Idx1())-1
			if start >= 0 && end <= len(script) && start < end {
				if m := rhinoLetConditionPattern.FindStringSubmatchIndex(script[start:end]); m != nil {
					frag := script[start:end]
					rep := "(" + frag[m[2]:m[3]] + " = " + frag[m[4]:m[5]] + ", " + frag[m[6]:m[7]] + ")"
					spans = append(spans, span{start: start, end: end, replacement: rep})
				}
			}
		}
		with, ok := stmt.(*ast.WithStatement)
		if !ok {
			continue
		}
		block, ok := with.Body.(*ast.BlockStatement)
		if !ok {
			continue
		}
		for _, inner := range block.List {
			decl, ok := inner.(*ast.FunctionDeclaration)
			if !ok || decl.Function == nil || decl.Function.Name == nil {
				continue
			}
			ns, ne, be := int(decl.Function.Function)-1, int(decl.Function.Name.Idx1())-1, int(decl.Function.Idx1())-1
			if ns < 0 || ns >= ne || ne > be || be > len(script) {
				return script
			}
			spans = append(spans, span{
				start: ns, end: be,
				replacement: string(decl.Function.Name.Name) + " = function" + script[ne:be] + ";",
			})
		}
	}
	if len(spans) == 0 {
		return script
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var b strings.Builder
	b.Grow(len(script))
	last := 0
	for _, s := range spans {
		if s.start < last || s.end > len(script) {
			return script
		}
		b.WriteString(script[last:s.start])
		b.WriteString(s.replacement)
		last = s.end
	}
	b.WriteString(script[last:])
	return b.String()
}
