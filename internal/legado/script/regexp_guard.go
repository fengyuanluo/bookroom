package script

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

var safeRegExpWrapProgram = goja.MustCompile("safe_regexp_wrap.js", `
(function(OrigRegExp, maxPatLen){
  var WrappedRegExp = function(pattern, flags){
    var p = pattern;
    var f = flags;
    if (p !== undefined && p !== null) {
      if (typeof p === "string" && p.length > maxPatLen) {
        throw new RangeError("RegExp pattern exceeds size limit");
      }
    }
    if (typeof f === "string" && f.length > 16) {
      throw new SyntaxError("Invalid RegExp flags");
    }
    if (this instanceof WrappedRegExp) {
      if (arguments.length === 0) return new OrigRegExp();
      if (arguments.length === 1) return new OrigRegExp(p);
      return new OrigRegExp(p, f);
    }
    if (arguments.length === 0) return OrigRegExp();
    if (arguments.length === 1) return OrigRegExp(p);
    return OrigRegExp(p, f);
  };
  WrappedRegExp.prototype = OrigRegExp.prototype;
  try {
    Object.defineProperty(OrigRegExp.prototype, "constructor", {
      value: WrappedRegExp,
      writable: true,
      configurable: true
    });
  } catch (e) {}
  return WrappedRegExp;
})`, false)

func installSafeRegExp(vm *goja.Runtime) error {
	origRegExpVal := vm.Get("RegExp")
	origRegExpObj, ok := origRegExpVal.(*goja.Object)
	if !ok {
		return nil
	}
	protoVal := origRegExpObj.Get("prototype")
	protoObj, ok := protoVal.(*goja.Object)
	if !ok {
		return nil
	}

	origExec, _ := goja.AssertFunction(protoObj.Get("exec"))
	origTest, _ := goja.AssertFunction(protoObj.Get("test"))
	origCompile, _ := goja.AssertFunction(protoObj.Get("compile"))
	origMatchSym, _ := goja.AssertFunction(protoObj.GetSymbol(goja.SymMatch))
	origMatchAllSym, _ := goja.AssertFunction(protoObj.GetSymbol(goja.SymMatchAll))
	origReplaceSym, _ := goja.AssertFunction(protoObj.GetSymbol(goja.SymReplace))
	origSearchSym, _ := goja.AssertFunction(protoObj.GetSymbol(goja.SymSearch))
	origSplitSym, _ := goja.AssertFunction(protoObj.GetSymbol(goja.SymSplit))

	execWithRegexp2 := func(rxObj *goja.Object, pattern, flags, input string) goja.Value {
		checkVMGuard(vm)
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		global := strings.ContainsRune(flags, 'g')
		sticky := strings.ContainsRune(flags, 'y')
		start := int64(0)
		if global || sticky {
			if li := rxObj.Get("lastIndex"); li != nil && !goja.IsUndefined(li) && !goja.IsNull(li) {
				start = li.ToInteger()
			}
			if start < 0 {
				start = 0
			}
		}
		txt := prepareRuneUTF16Text(input)
		if start > int64(txt.utf16Len()) {
			if global || sticky {
				_ = rxObj.Set("lastIndex", 0)
			}
			return goja.Null()
		}
		md := runRegexp2Match(vm, pattern, flags, txt, int(start), sticky)
		if !md.matched {
			if global || sticky {
				_ = rxObj.Set("lastIndex", 0)
			}
			return goja.Null()
		}
		if global || sticky {
			_ = rxObj.Set("lastIndex", md.endUTF16)
		}
		return matchDataToJSArray(vm, input, md)
	}

	safeExecFn := func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		rxObj, pattern, flags, lastIndex, isRx := extractStdRegExpMeta(vm, call.This)
		if !isRx {
			panic(vm.NewTypeError("Method RegExp.prototype.exec called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, lastIndex) && origExec != nil {
			res, err := origExec(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		return execWithRegexp2(rxObj, pattern, flags, input)
	}

	safeTestFn := func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		rxObj, pattern, flags, lastIndex, isRx := extractStdRegExpMeta(vm, call.This)
		if !isRx {
			obj := call.This.ToObject(vm)
			if execFn, ok := goja.AssertFunction(obj.Get("exec")); ok {
				res, err := execFn(call.This, call.Argument(0))
				if err != nil {
					panic(err)
				}
				return vm.ToValue(!goja.IsNull(res))
			}
			panic(vm.NewTypeError("Method RegExp.prototype.test called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, lastIndex) && origTest != nil {
			res, err := origTest(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		res := execWithRegexp2(rxObj, pattern, flags, input)
		return vm.ToValue(!goja.IsNull(res))
	}

	safeCompileFn := func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Argument(0)) && !goja.IsNull(call.Argument(0)) {
			if len(call.Argument(0).String()) > maxJSRegexPatternLen {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
			}
		}
		if origCompile != nil {
			res, err := origCompile(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		return call.This
	}

	safeMatchFn := func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		rxObj, pattern, flags, _, isRx := extractStdRegExpMeta(vm, call.This)
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if !isRx {
			if origMatchSym != nil {
				res, err := origMatchSym(call.This, call.Arguments...)
				if err != nil {
					panic(err)
				}
				return res
			}
			panic(vm.NewTypeError("RegExp.prototype[Symbol.match] called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		if len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, 0) && origMatchSym != nil {
			res, err := origMatchSym(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		global := strings.ContainsRune(flags, 'g')
		if !global {
			return execWithRegexp2(rxObj, pattern, flags, input)
		}
		sticky := strings.ContainsRune(flags, 'y')
		fullUnicode := strings.ContainsRune(flags, 'u')
		re, named := prepareRegexp2Match(vm, pattern, flags)
		txt := prepareRuneUTF16Text(input)
		_ = rxObj.Set("lastIndex", 0)
		var matches []any
		var totalBytes int64
		pos := 0
		for pos <= txt.utf16Len() {
			checkVMGuard(vm)
			md := execPreparedRegexp2Match(vm, re, named, txt, pos, sticky)
			if !md.matched {
				break
			}
			if len(matches) >= maxJSRegexMatches {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp match count exceeds cap %d", ErrScriptFailed, maxJSRegexMatches)))
			}
			matches = append(matches, md.captures[0])
			totalBytes += int64(len(md.captures[0]) + 16)
			if totalBytes > maxJSAllocBytes*2 {
				chargeVMAlloc(vm, totalBytes)
				totalBytes = 0
			}
			if md.endUTF16 == md.startUTF16 {
				pos = txt.advanceUTF16(md.endUTF16, fullUnicode)
			} else {
				pos = md.endUTF16
			}
			if sticky {
				_ = rxObj.Set("lastIndex", pos)
			}
		}
		_ = rxObj.Set("lastIndex", 0)
		if totalBytes > 0 {
			chargeVMAlloc(vm, totalBytes)
		}
		if len(matches) == 0 {
			return goja.Null()
		}
		return vm.NewArray(matches...)
	}

	safeMatchAllFn := func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		if origMatchAllSym != nil {
			// stdMatcherAll clones via speciesConstructor and invokes exec() on each iteration,
			// which already routes through our safeExecFn.
			res, err := origMatchAllSym(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		return goja.Undefined()
	}

	safeSearchFn := func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		rxObj, pattern, flags, _, isRx := extractStdRegExpMeta(vm, call.This)
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if !isRx {
			if origSearchSym != nil {
				res, err := origSearchSym(call.This, call.Arguments...)
				if err != nil {
					panic(err)
				}
				return res
			}
			panic(vm.NewTypeError("RegExp.prototype[Symbol.search] called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		if len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, 0) && origSearchSym != nil {
			res, err := origSearchSym(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		prevLI := rxObj.Get("lastIndex")
		txt := prepareRuneUTF16Text(input)
		md := runRegexp2Match(vm, pattern, flags, txt, 0, strings.ContainsRune(flags, 'y'))
		_ = rxObj.Set("lastIndex", prevLI)
		if !md.matched {
			return vm.ToValue(-1)
		}
		return vm.ToValue(md.startUTF16)
	}

	safeReplaceFn := makeSafeRegExpReplace(vm, origReplaceSym)
	safeSplitFn := makeSafeRegExpSplit(vm, origSplitSym)

	defineProtoMethod := func(name string, fn func(goja.FunctionCall) goja.Value) error {
		return protoObj.DefineDataProperty(name, vm.ToValue(fn), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	for name, fn := range map[string]func(goja.FunctionCall) goja.Value{
		"exec":    safeExecFn,
		"test":    safeTestFn,
		"compile": safeCompileFn,
	} {
		if err := defineProtoMethod(name, fn); err != nil {
			return err
		}
	}
	defineProtoSymbol := func(sym *goja.Symbol, fn func(goja.FunctionCall) goja.Value) error {
		return protoObj.DefineDataPropertySymbol(sym, vm.ToValue(fn), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	for sym, fn := range map[*goja.Symbol]func(goja.FunctionCall) goja.Value{
		goja.SymMatch:    safeMatchFn,
		goja.SymMatchAll: safeMatchAllFn,
		goja.SymReplace:  safeReplaceFn,
		goja.SymSearch:   safeSearchFn,
		goja.SymSplit:    safeSplitFn,
	} {
		if err := defineProtoSymbol(sym, fn); err != nil {
			return err
		}
	}

	wrapVal, err := vm.RunProgram(safeRegExpWrapProgram)
	if err != nil {
		return err
	}
	wrapFn, ok := goja.AssertFunction(wrapVal)
	if !ok {
		return fmt.Errorf("%w: failed to initialize RegExp guard", ErrScriptFailed)
	}
	wrappedCtor, err := wrapFn(goja.Undefined(), origRegExpVal, vm.ToValue(maxJSRegexPatternLen))
	if err != nil {
		return err
	}
	return vm.Set("RegExp", wrappedCtor)
}
