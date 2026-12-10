package script

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/dop251/goja"
)

func makeSafeRegExpReplace(vm *goja.Runtime, origReplaceSym goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		rxObj, pattern, flags, _, isRx := extractStdRegExpMeta(vm, call.This)
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if !isRx {
			if origReplaceSym != nil {
				res, err := origReplaceSym(call.This, call.Arguments...)
				if err != nil {
					panic(err)
				}
				return res
			}
			panic(vm.NewTypeError("RegExp.prototype[Symbol.replace] called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		replaceArg := call.Argument(1)
		replFn, isCallable := goja.AssertFunction(replaceArg)
		replaceStr := ""
		var tplU16 []uint16
		tplHasDollar := false
		if !isCallable {
			replaceStr = replaceArg.String()
			if len(replaceStr) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace template exceeds size limit", ErrScriptFailed)))
			}
			tplHasDollar = strings.ContainsRune(replaceStr, '$')
			if tplHasDollar {
				tplU16 = utf16.Encode([]rune(replaceStr))
			}
		}
		if !isCallable && !tplHasDollar && len(replaceStr) <= 64 &&
			len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, 0) && origReplaceSym != nil {
			res, err := origReplaceSym(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			if resStr := res.String(); len(resStr) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			} else if len(resStr) >= 4096 {
				chargeVMAlloc(vm, int64(len(resStr)))
			}
			return res
		}

		global := strings.ContainsRune(flags, 'g')
		sticky := strings.ContainsRune(flags, 'y')
		if !isCallable && !sticky {
			if reNative, reNamed, ok := compileNativeRE2(pattern, flags); ok && isASCIIString(input) {
				return replaceWithNativeRE2(vm, rxObj, reNative, reNamed, input, replaceStr, tplU16, tplHasDollar, global)
			}
		}

		fullUnicode := strings.ContainsRune(flags, 'u')
		re, named := prepareRegexp2Match(vm, pattern, flags)
		if len(input) > 1<<20 {
			chargeVMAlloc(vm, int64(len(input)))
		}
		txt := prepareRuneUTF16Text(input)

		var out strings.Builder
		writeReplacement := func(md safeMatchData) {
			if isCallable {
				args := make([]goja.Value, 0, len(md.captures)+3)
				for i := range md.captures {
					if md.hasCapture[i] {
						args = append(args, vm.ToValue(md.captures[i]))
					} else {
						args = append(args, goja.Undefined())
					}
				}
				args = append(args, vm.ToValue(md.startUTF16), vm.ToValue(input))
				if len(md.named) > 0 {
					groups := vm.NewObject()
					for name, idx := range md.named {
						if idx >= 0 && idx < len(md.captures) && md.hasCapture[idx] {
							_ = groups.Set(name, md.captures[idx])
						} else {
							_ = groups.Set(name, goja.Undefined())
						}
					}
					args = append(args, groups)
				}
				ret, err := replFn(goja.Undefined(), args...)
				if err != nil {
					panic(err)
				}
				out.WriteString(ret.String())
			} else if !tplHasDollar {
				if out.Len()+len(replaceStr) > maxJSAllocBytes {
					panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
				}
				out.WriteString(replaceStr)
			} else {
				applyJSReplaceTemplate(vm, &out, maxJSAllocBytes, txt, md, tplU16)
			}
		}

		if !global {
			start := int64(0)
			if sticky {
				if li := rxObj.Get("lastIndex"); li != nil && !goja.IsUndefined(li) && !goja.IsNull(li) {
					start = li.ToInteger()
				}
				if start < 0 {
					start = 0
				}
			}
			md := execPreparedRegexp2Match(vm, re, named, txt, int(start), sticky)
			if !md.matched {
				if sticky {
					_ = rxObj.Set("lastIndex", 0)
				}
				return vm.ToValue(input)
			}
			if sticky {
				_ = rxObj.Set("lastIndex", md.endUTF16)
			}
			out.Grow(min(len(input), 64<<10))
			prefix := txt.sliceUTF16(0, md.startUTF16)
			if len(prefix) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
			out.WriteString(prefix)
			writeReplacement(md)
			if md.endUTF16 < txt.utf16Len() {
				tail := txt.sliceUTF16(md.endUTF16, txt.utf16Len())
				if out.Len()+len(tail) > maxJSAllocBytes {
					panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
				}
				out.WriteString(tail)
			}
			if out.Len() > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
			chargeVMAlloc(vm, int64(out.Len()))
			return vm.ToValue(out.String())
		}

		_ = rxObj.Set("lastIndex", 0)
		nextPos := 0
		pos := 0
		matchCount := 0
		for pos <= txt.utf16Len() {
			checkVMGuard(vm)
			md := execPreparedRegexp2Match(vm, re, named, txt, pos, sticky)
			if !md.matched {
				break
			}
			matchCount++
			if matchCount > maxJSRegexMatches {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp match count exceeds cap %d", ErrScriptFailed, maxJSRegexMatches)))
			}
			if md.startUTF16 >= nextPos {
				if matchCount == 1 {
					out.Grow(min(len(input), 64<<10))
				}
				prefix := txt.sliceUTF16(nextPos, md.startUTF16)
				if out.Len()+len(prefix) > maxJSAllocBytes {
					panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
				}
				out.WriteString(prefix)
				writeReplacement(md)
				if out.Len() > maxJSAllocBytes {
					panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
				}
				nextPos = md.endUTF16
			}
			if md.endUTF16 == md.startUTF16 {
				pos = txt.advanceUTF16(md.endUTF16, fullUnicode)
			} else {
				pos = md.endUTF16
			}
		}
		_ = rxObj.Set("lastIndex", 0)
		if matchCount == 0 {
			return vm.ToValue(input)
		}
		if nextPos < txt.utf16Len() {
			tail := txt.sliceUTF16(nextPos, txt.utf16Len())
			if out.Len()+len(tail) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
			out.WriteString(tail)
		}
		if out.Len() > maxJSAllocBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
		}
		chargeVMAlloc(vm, int64(out.Len()))
		return vm.ToValue(out.String())
	}
}

func makeSafeRegExpSplit(vm *goja.Runtime, origSplitSym goja.Callable) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		checkVMGuard(vm)
		_, pattern, flags, _, isRx := extractStdRegExpMeta(vm, call.This)
		input := call.Argument(0).String()
		if len(input) > maxJSRegexInputBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp input exceeds size limit", ErrScriptFailed)))
		}
		if !isRx {
			if origSplitSym != nil {
				res, err := origSplitSym(call.This, call.Arguments...)
				if err != nil {
					panic(err)
				}
				return res
			}
			panic(vm.NewTypeError("RegExp.prototype[Symbol.split] called on incompatible receiver"))
		}
		if len(pattern) > maxJSRegexPatternLen {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
		}
		if len(input) <= maxNativeFastRegexInputBytes && canUseNativeRE2(pattern, flags, input, 0) && origSplitSym != nil {
			res, err := origSplitSym(call.This, call.Arguments...)
			if err != nil {
				panic(err)
			}
			return res
		}
		limit := int64(1<<32 - 1)
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) {
			limit = int64(uint32(call.Argument(1).ToInteger()))
		}
		if limit == 0 {
			return vm.NewArray()
		}
		fullUnicode := strings.ContainsRune(flags, 'u')
		re, named := prepareRegexp2Match(vm, pattern, flags)
		txt := prepareRuneUTF16Text(input)
		size := txt.utf16Len()
		if size == 0 {
			md := execPreparedRegexp2Match(vm, re, named, txt, 0, false)
			if md.matched {
				return vm.NewArray()
			}
			return vm.NewArray("")
		}

		var out []any
		p := 0
		q := 0
		for q < size {
			checkVMGuard(vm)
			md := execPreparedRegexp2Match(vm, re, named, txt, q, false)
			if !md.matched {
				break
			}
			if md.endUTF16 == p {
				q = txt.advanceUTF16(q, fullUnicode)
				continue
			}
			if len(out) >= maxJSSplitElements {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp split element count exceeds cap %d", ErrScriptFailed, maxJSSplitElements)))
			}
			out = append(out, txt.sliceUTF16(p, md.startUTF16))
			if int64(len(out)) == limit {
				return vm.NewArray(out...)
			}
			p = min(md.endUTF16, size)
			for i := 1; i < len(md.captures); i++ {
				if len(out) >= maxJSSplitElements {
					panic(vm.NewGoError(fmt.Errorf("%w: RegExp split element count exceeds cap %d", ErrScriptFailed, maxJSSplitElements)))
				}
				if md.hasCapture[i] {
					out = append(out, md.captures[i])
				} else {
					out = append(out, goja.Undefined())
				}
				if int64(len(out)) == limit {
					return vm.NewArray(out...)
				}
			}
			q = p
		}
		if len(out) >= maxJSSplitElements {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp split element count exceeds cap %d", ErrScriptFailed, maxJSSplitElements)))
		}
		out = append(out, txt.sliceUTF16(p, size))
		chargeVMAlloc(vm, int64(len(out)*16))
		return vm.NewArray(out...)
	}
}

func applyJSReplaceTemplate(vm *goja.Runtime, b *strings.Builder, maxOut int, txt runeUTF16Text, md safeMatchData, u16 []uint16) {
	rl := len(u16)
	matched := ""
	if len(md.captures) > 0 {
		matched = md.captures[0]
	}
	checkAppend := func(n int) {
		if b.Len()+n > maxOut {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
		}
	}
	for i := 0; i < rl; i++ {
		if u16[i] == '$' && i < rl-1 {
			ch := u16[i+1]
			switch ch {
			case '$':
				checkAppend(1)
				b.WriteByte('$')
			case '&':
				checkAppend(len(matched))
				b.WriteString(matched)
			case '`':
				s := txt.sliceUTF16(0, md.startUTF16)
				checkAppend(len(s))
				b.WriteString(s)
			case '\'':
				s := txt.sliceUTF16(md.endUTF16, txt.utf16Len())
				checkAppend(len(s))
				b.WriteString(s)
			case '<':
				end := -1
				for j := i + 2; j < rl; j++ {
					if u16[j] == '>' {
						end = j
						break
					}
				}
				if end >= 0 && len(md.named) > 0 {
					name := string(utf16.Decode(u16[i+2 : end]))
					if idx, ok := md.named[name]; ok {
						if idx >= 0 && idx < len(md.captures) && md.hasCapture[idx] {
							s := md.captures[idx]
							checkAppend(len(s))
							b.WriteString(s)
						}
						i = end
						continue
					}
				}
				checkAppend(2)
				b.WriteString("$<")
			default:
				if ch >= '0' && ch <= '9' {
					idx := 0
					j := i + 1
					lim := min(j+2, rl)
					for ; j < lim; j++ {
						c := u16[j]
						if c < '0' || c > '9' {
							break
						}
						next := idx*10 + int(c-'0')
						if next >= len(md.captures) {
							break
						}
						idx = next
					}
					if idx > 0 {
						if md.hasCapture[idx] {
							s := md.captures[idx]
							checkAppend(len(s))
							b.WriteString(s)
						}
						i = j - 1
						continue
					}
				}
				checkAppend(5)
				b.WriteByte('$')
				b.WriteRune(rune(ch))
			}
			i++
		} else {
			if utf16.IsSurrogate(rune(u16[i])) && i+1 < rl && utf16.IsSurrogate(rune(u16[i+1])) {
				checkAppend(4)
				b.WriteRune(utf16.DecodeRune(rune(u16[i]), rune(u16[i+1])))
				i++
			} else {
				checkAppend(4)
				b.WriteRune(rune(u16[i]))
			}
		}
	}
}
