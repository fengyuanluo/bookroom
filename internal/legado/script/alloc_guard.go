package script

import (
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"
)

const (
	maxJSAllocBytes           = 8 << 20  // 8 MiB per native JS string/buffer allocation
	maxJSCumulativeAllocBytes = 32 << 20 // 32 MiB cumulative guarded allocations per execution
	maxEvalHTTPResponseBytes  = 32 << 20 // 32 MiB total HTTP response bytes per single JS eval
	maxJSArrayOpLength        = 1 << 20  // 1M elements for Array.prototype.{join,fill}
	maxJSByteArrayLen         = 16 << 20 // 16 MiB cap for bytesFromJS
	maxJSStringArrayLen       = 4096     // max elements for jsStringArray
	maxJSCallStackSize        = 256      // call stack depth cap
	maxJSRegexTimeout         = 50 * time.Millisecond
	maxJSRegexPatternLen      = 64 << 10 // 64 KiB RegExp pattern cap
	jsRegexCacheCapacity      = 512
)

var safeAllocGuardProgram = goja.MustCompile("safe_alloc_guards.js", `
(function(maxBytes, maxArrayLen, maxSplitElems, maxInputBytes, recordAlloc, nativeRepeat, nativeJoin, rewriteCode){
  function rangeErr(msg){ return new RangeError(msg); }
  var globalObj = (function(){ return this; })();

  function brsAdd(a, b){
    if (typeof a === "string" && typeof b === "string") {
      var tot = a.length + b.length;
      if (tot > maxBytes) throw rangeErr("String concatenation limit exceeded");
      if (tot >= 4096) recordAlloc(tot);
      return a + b;
    }
    var r = a + b;
    if (typeof r === "string") {
      if (r.length > maxBytes) throw rangeErr("String concatenation limit exceeded");
      if (r.length >= 4096) recordAlloc(r.length);
    }
    return r;
  }
  function brsCat(){
    var total = 0;
    var parts = new Array(arguments.length);
    for (var i = 0; i < arguments.length; i++) {
      var s = String(arguments[i]);
      total += s.length;
      if (total > maxBytes) throw rangeErr("String concatenation limit exceeded");
      parts[i] = s;
    }
    if (total >= 4096) recordAlloc(total);
    return nativeJoin(parts, "");
  }
  function brsAddProp(obj, key, rhs){
    return obj[key] = brsAdd(obj[key], rhs);
  }
  Object.defineProperty(globalObj, "__brsAdd", { value: brsAdd, writable: false, configurable: false, enumerable: false });
  Object.defineProperty(globalObj, "__brsCat", { value: brsCat, writable: false, configurable: false, enumerable: false });
  Object.defineProperty(globalObj, "__brsAddProp", { value: brsAddProp, writable: false, configurable: false, enumerable: false });

  var origStrConcat = String.prototype.concat;
  Object.defineProperty(String.prototype, "concat", {
    value: function(){
      if (this == null) throw new TypeError("String.prototype.concat called on null or undefined");
      var str = String(this);
      var total = str.length;
      var args = new Array(arguments.length);
      for (var i = 0; i < arguments.length; i++) {
        var s = String(arguments[i]);
        total += s.length;
        if (total > maxBytes) throw rangeErr("String.prototype.concat allocation limit exceeded");
        args[i] = s;
      }
      if (total >= 4096) recordAlloc(total);
      return origStrConcat.apply(str, args);
    },
    writable: false,
    configurable: false
  });

  Object.defineProperty(String.prototype, "repeat", {
    value: function(count){
      if (this == null) throw new TypeError("String.prototype.repeat called on null or undefined");
      var str = String(this);
      var n = Number(count);
      if (n !== n) n = 0;
      if (n < 0 || !isFinite(n)) throw rangeErr("Invalid count value");
      n = Math.floor(n);
      if (n === 0 || str.length === 0) return "";
      var total = str.length * n;
      if (total > maxBytes) {
        throw rangeErr("String.prototype.repeat allocation limit exceeded");
      }
      recordAlloc(total);
      return nativeRepeat(str, n);
    },
    writable: false,
    configurable: false
  });

  var origPadStart = String.prototype.padStart;
  Object.defineProperty(String.prototype, "padStart", {
    value: function(maxLength, fillString){
      if (this == null) throw new TypeError("String.prototype.padStart called on null or undefined");
      var str = String(this);
      var n = Number(maxLength);
      if (isFinite(n) && n > maxBytes) {
        throw rangeErr("String.prototype.padStart allocation limit exceeded");
      }
      if (isFinite(n) && n > str.length) recordAlloc(Math.floor(n));
      return origPadStart.apply(str, arguments);
    },
    writable: false,
    configurable: false
  });

  var origPadEnd = String.prototype.padEnd;
  Object.defineProperty(String.prototype, "padEnd", {
    value: function(maxLength, fillString){
      if (this == null) throw new TypeError("String.prototype.padEnd called on null or undefined");
      var str = String(this);
      var n = Number(maxLength);
      if (isFinite(n) && n > maxBytes) {
        throw rangeErr("String.prototype.padEnd allocation limit exceeded");
      }
      if (isFinite(n) && n > str.length) recordAlloc(Math.floor(n));
      return origPadEnd.apply(str, arguments);
    },
    writable: false,
    configurable: false
  });

  var origSplit = String.prototype.split;
  Object.defineProperty(String.prototype, "split", {
    value: function(sep, limit){
      if (this == null) throw new TypeError("String.prototype.split called on null or undefined");
      if (sep !== undefined && sep !== null && typeof sep[Symbol.split] === "function") {
        return origSplit.apply(this, arguments);
      }
      var str = String(this);
      if (str.length > maxInputBytes) {
        throw rangeErr("String.prototype.split input exceeds size limit");
      }
      if (str.length > 0 && sep !== undefined && String(sep) === "") {
        var lim = limit === undefined ? maxSplitElems + 1 : (Number(limit) >>> 0);
        if (Math.min(str.length, lim) > maxSplitElems) {
          throw rangeErr("String.prototype.split element limit exceeded");
        }
      }
      recordAlloc(Math.min(str.length, 4096));
      var res = origSplit.apply(str, arguments);
      if (res && res.length > maxSplitElems) {
        throw rangeErr("String.prototype.split element limit exceeded");
      }
      if (res && res.length > 0) recordAlloc(res.length * 16);
      return res;
    },
    writable: false,
    configurable: false
  });

  Object.defineProperty(Array.prototype, "join", {
    value: function(sep){
      if (this == null) throw new TypeError("Array.prototype.join called on null or undefined");
      return nativeJoin(this, sep);
    },
    writable: false,
    configurable: false
  });

  var origArrConcat = Array.prototype.concat;
  if (typeof origArrConcat === "function") {
    Object.defineProperty(Array.prototype, "concat", {
      value: function(){
        if (this == null) throw new TypeError("Array.prototype.concat called on null or undefined");
        var total = Number(this.length) || 0;
        if (!isFinite(total) || total > maxArrayLen) throw rangeErr("Array.prototype.concat length limit exceeded");
        for (var i = 0; i < arguments.length; i++) {
          var a = arguments[i];
          var add = (Array.isArray(a) || (a && typeof a === "object" && a[Symbol.isConcatSpreadable])) ? (Number(a.length) || 0) : 1;
          total += add;
          if (!isFinite(total) || total > maxArrayLen) throw rangeErr("Array.prototype.concat length limit exceeded");
        }
        return origArrConcat.apply(this, arguments);
      },
      writable: false,
      configurable: false
    });
  }

  var origArrSlice = Array.prototype.slice;
  if (typeof origArrSlice === "function") {
    Object.defineProperty(Array.prototype, "slice", {
      value: function(start, end){
        if (this == null) throw new TypeError("Array.prototype.slice called on null or undefined");
        var len = Number(this.length);
        if (isFinite(len) && len > maxArrayLen) throw rangeErr("Array.prototype.slice length limit exceeded");
        return origArrSlice.apply(this, arguments);
      },
      writable: false,
      configurable: false
    });
  }

  var origFill = Array.prototype.fill;
  if (typeof origFill === "function") {
    Object.defineProperty(Array.prototype, "fill", {
      value: function(val, start, end){
        if (this == null) throw new TypeError("Array.prototype.fill called on null or undefined");
        var len = Number(this.length);
        if (isFinite(len) && len > maxArrayLen) {
          throw rangeErr("Array.prototype.fill length limit exceeded");
        }
        return origFill.apply(this, arguments);
      },
      writable: false,
      configurable: false
    });
  }

  // F-04: plain heap growth via array/object accumulation. Each pushed
  // element is charged a conservative 512 bytes against the cumulative
  // per-eval budget, so while(true) a.push({x:'aaaaaaaa'}) trips the
  // budget long before the worker RSS watchdog. (Goja has no per-VM heap
  // cap; the process heap watchdog in vm_guard.go is the backstop.)
  ["push", "unshift"].forEach(function(name){
    var orig = Array.prototype[name];
    if (typeof orig !== "function") return;
    Object.defineProperty(Array.prototype, name, {
      value: function(){
        var len = Number(this && this.length) || 0;
        if (len + arguments.length > maxArrayLen) throw rangeErr("Array.prototype." + name + " length limit exceeded");
        // Charge in batches of 64 to avoid a Go call per push in legit loops.
        // Charge at the *last* slot of each 64-element batch (len%64==63),
        // never at len=0, so creating many small arrays in a loop does not
        // charge 32 KiB per new array.
        if (arguments.length > 64) recordAlloc(arguments.length * 512);
        else if (arguments.length > 0 && (len & 63) === 63) recordAlloc(64 * 512);
        return orig.apply(this, arguments);
      },
      writable: false, configurable: false
    });
  });
  var origSplice = Array.prototype.splice;
  if (typeof origSplice === "function") {
    Object.defineProperty(Array.prototype, "splice", {
      value: function(){
        var inserted = Math.max(arguments.length - 2, 0);
        var len = Number(this && this.length) || 0;
        if (len + inserted > maxArrayLen) throw rangeErr("Array.prototype.splice length limit exceeded");
        if (inserted > 0) recordAlloc(inserted * 128);
        return origSplice.apply(this, arguments);
      },
      writable: false, configurable: false
    });
  }
  if (typeof Array.from === "function") {
    var origArrayFrom = Array.from;
    Object.defineProperty(Array, "from", {
      value: function(src){
        if (src && typeof src.length === "number") {
          if (src.length > maxArrayLen) throw rangeErr("Array.from length limit exceeded");
          if (src.length > 0) recordAlloc(src.length * 64);
        }
        return origArrayFrom.apply(Array, arguments);
      },
      writable: false, configurable: false
    });
  }
  if (typeof String.fromCharCode === "function") {
    var origFromCharCode = String.fromCharCode;
    Object.defineProperty(String, "fromCharCode", {
      value: function(){
        if (arguments.length > maxArrayLen) throw rangeErr("String.fromCharCode length limit exceeded");
        if (arguments.length >= 4096) recordAlloc(arguments.length * 2);
        return origFromCharCode.apply(String, arguments);
      },
      writable: false, configurable: false
    });
  }
  if (typeof JSON === "object" && JSON !== null && typeof JSON.stringify === "function") {
    var origJSONStringify = JSON.stringify;
    Object.defineProperty(JSON, "stringify", {
      value: function(){
        var out = origJSONStringify.apply(this, arguments);
        if (typeof out === "string") {
          if (out.length > maxBytes * 2) throw rangeErr("JSON.stringify allocation limit exceeded");
          if (out.length >= 4096) recordAlloc(out.length);
        }
        return out;
      },
      writable: false, configurable: false
    });
  }

  if (typeof JSON === "object" && JSON !== null && typeof JSON.parse === "function") {
    var origJSONParse = JSON.parse;
    Object.defineProperty(JSON, "parse", {
      value: function(text, reviver){
        var s = String(text);
        if (s.length > maxInputBytes) {
          throw rangeErr("JSON.parse input exceeds size limit");
        }
        recordAlloc(s.length);
        return origJSONParse.apply(this, arguments);
      },
      writable: false,
      configurable: false
    });
  }

  ["ArrayBuffer", "SharedArrayBuffer"].forEach(function(abName){
    var OrigAB = globalObj[abName];
    if (typeof OrigAB !== "function") return;
    var origABSlice = OrigAB.prototype && OrigAB.prototype.slice;
    if (typeof origABSlice === "function") {
      Object.defineProperty(OrigAB.prototype, "slice", {
        value: function(begin, end){
          var len = Number(this && this.byteLength);
          if (!isFinite(len) || len < 0) return origABSlice.apply(this, arguments);
          var s = begin === undefined ? 0 : Math.trunc(Number(begin) || 0);
          var e = end === undefined ? len : Math.trunc(Number(end) || 0);
          s = s < 0 ? Math.max(len + s, 0) : Math.min(s, len);
          e = e < 0 ? Math.max(len + e, 0) : Math.min(e, len);
          var alloc = Math.max(e - s, 0);
          if (alloc > maxBytes) throw rangeErr(abName + ".prototype.slice allocation limit exceeded");
          if (alloc > 0) recordAlloc(alloc);
          return origABSlice.apply(this, arguments);
        },
        writable: false,
        configurable: false
      });
    }
    var WrappedAB = function(byteLength){
      var n = arguments.length > 0 ? Number(byteLength) : 0;
      if (!isFinite(n) || n < 0 || n > maxBytes) {
        throw rangeErr(abName + " allocation limit exceeded");
      }
      if (n > 0) recordAlloc(Math.floor(n));
      return new OrigAB(n);
    };
    WrappedAB.prototype = OrigAB.prototype;
    if (typeof OrigAB.isView === "function") {
      WrappedAB.isView = OrigAB.isView;
    }
    try { Object.defineProperty(OrigAB.prototype, "constructor", { value: WrappedAB, writable: false, configurable: false }); } catch(e) {}
    Object.defineProperty(globalObj, abName, { value: WrappedAB, writable: false, configurable: false });
  });

  function isBufferInstance(v){
    if (v instanceof ArrayBuffer) return true;
    if (typeof SharedArrayBuffer === "function" && v instanceof SharedArrayBuffer) return true;
    return false;
  }

  var typedSliceGuarded = false;
  function wrapTypedArray(name){
    var Orig = globalObj[name];
    if (typeof Orig !== "function") return;
    var bpe = Orig.BYTES_PER_ELEMENT || 1;
    if (!typedSliceGuarded && Orig.prototype) {
      var taProto = Object.getPrototypeOf(Orig.prototype);
      if (taProto && taProto !== Object.prototype && typeof taProto.slice === "function") {
        typedSliceGuarded = true;
        var origTASlice = taProto.slice;
        Object.defineProperty(taProto, "slice", {
          value: function(begin, end){
            var len = Number(this && this.length);
            var elemBytes = (this && this.BYTES_PER_ELEMENT) || 1;
            if (isFinite(len) && len >= 0) {
              var s = begin === undefined ? 0 : Math.trunc(Number(begin) || 0);
              var e = end === undefined ? len : Math.trunc(Number(end) || 0);
              s = s < 0 ? Math.max(len + s, 0) : Math.min(s, len);
              e = e < 0 ? Math.max(len + e, 0) : Math.min(e, len);
              var alloc = Math.max(e - s, 0) * elemBytes;
              if (alloc > maxBytes) throw rangeErr("TypedArray.prototype.slice allocation limit exceeded");
              if (alloc > 0) recordAlloc(alloc);
            }
            return origTASlice.apply(this, arguments);
          },
          writable: false,
          configurable: false
        });
      }
    }
    var Wrapped = function(a, b, c){
      var allocBytes = 0;
      if (arguments.length > 0) {
        if (a !== null && typeof a === "object") {
          if (typeof a.byteLength === "number") {
            if (a.byteLength > maxBytes) throw rangeErr(name + " allocation limit exceeded");
            if (!isBufferInstance(a)) allocBytes = a.byteLength;
          } else if (typeof a.length === "number") {
            if (a.length * bpe > maxBytes) throw rangeErr(name + " allocation limit exceeded");
            allocBytes = a.length * bpe;
          }
        } else if (a !== undefined) {
          var n = Number(a);
          if (!isFinite(n) || n < 0 || n * bpe > maxBytes) {
            throw rangeErr(name + " allocation limit exceeded");
          }
          allocBytes = Math.floor(n * bpe);
        }
      }
      if (allocBytes > 0) recordAlloc(allocBytes);
      if (arguments.length === 0) return new Orig();
      if (arguments.length === 1) return new Orig(a);
      if (arguments.length === 2) return new Orig(a, b);
      return new Orig(a, b, c);
    };
    Wrapped.prototype = Orig.prototype;
    Wrapped.BYTES_PER_ELEMENT = bpe;
    if (typeof Orig.from === "function") {
      Wrapped.from = function(src){
        if (src && typeof src.length === "number") {
          var bytes = src.length * bpe;
          if (bytes > maxBytes) throw rangeErr(name + ".from allocation limit exceeded");
          if (bytes > 0) recordAlloc(bytes);
        }
        return Orig.from.apply(Orig, arguments);
      };
    }
    if (typeof Orig.of === "function") {
      Wrapped.of = function(){
        var bytes = arguments.length * bpe;
        if (bytes > maxBytes) throw rangeErr(name + ".of allocation limit exceeded");
        if (bytes > 0) recordAlloc(bytes);
        return Orig.of.apply(Orig, arguments);
      };
    }
    try { Object.defineProperty(Orig.prototype, "constructor", { value: Wrapped, writable: false, configurable: false }); } catch(e) {}
    Object.defineProperty(globalObj, name, { value: Wrapped, writable: false, configurable: false });
  }

  var typedNames = [
    "Int8Array", "Uint8Array", "Uint8ClampedArray",
    "Int16Array", "Uint16Array", "Int32Array", "Uint32Array",
    "Float32Array", "Float64Array", "BigInt64Array", "BigUint64Array"
  ];
  for (var i = 0; i < typedNames.length; i++) {
    wrapTypedArray(typedNames[i]);
  }

  var origEval = globalObj.eval;
  if (typeof origEval === "function") {
    var wrappedEval = function(code){
      if (typeof code !== "string") return origEval(code);
      return origEval(rewriteCode(code, false));
    };
    Object.defineProperty(globalObj, "eval", { value: wrappedEval, writable: false, configurable: false });
  }
  var OrigFunction = globalObj.Function;
  if (typeof OrigFunction === "function") {
    var WrappedFunction = function(){
      if (arguments.length === 0) return OrigFunction();
      var args = new Array(arguments.length);
      for (var j = 0; j < arguments.length - 1; j++) {
        args[j] = arguments[j];
      }
      args[arguments.length - 1] = rewriteCode(String(arguments[arguments.length - 1]), true);
      return OrigFunction.apply(this, args);
    };
    WrappedFunction.prototype = OrigFunction.prototype;
    try { Object.defineProperty(OrigFunction.prototype, "constructor", { value: WrappedFunction, writable: false, configurable: false }); } catch(e) {}
    Object.defineProperty(globalObj, "Function", { value: WrappedFunction, writable: false, configurable: false });
  }
  (function(){
    function disableDynamicFuncCtor(ctorName, probe) {
      var Orig = null;
      try { Orig = probe(); } catch (e) {}
      if (typeof Orig !== "function" || Orig === OrigFunction || Orig === WrappedFunction) return;
      var proto = Orig.prototype;
      var Disabled = function(){
        throw new TypeError(ctorName + " constructor is disabled in sandbox");
      };
      if (proto) {
        Disabled.prototype = proto;
        try { Object.defineProperty(proto, "constructor", { value: Disabled, writable: false, configurable: false }); } catch (e) {}
        try {
          var instProto = proto.prototype;
          if (instProto) Object.freeze(instProto);
        } catch (e) {}
        try { Object.freeze(proto); } catch (e) {}
      }
      try { Object.freeze(Disabled); } catch (e) {}
    }
    disableDynamicFuncCtor("GeneratorFunction", function(){ return (function*(){}).constructor; });
    disableDynamicFuncCtor("AsyncFunction", function(){ return (async function(){}).constructor; });
    if (typeof origEval === "function") {
      disableDynamicFuncCtor("AsyncGeneratorFunction", function(){ return origEval("(async function*(){}).constructor"); });
    }
  })();
})`, false)

var lockBuiltinsProgram = goja.MustCompile("lock_sandbox_builtins.js", `
(function(){
  var g = (function(){ return this; })();
  ["Object", "Array", "String", "Number", "Boolean", "RegExp", "JSON", "Math", "RangeError", "TypeError", "SyntaxError"].forEach(function(k){
    if (g[k] !== undefined) {
      try { Object.defineProperty(g, k, { writable: false, configurable: false }); } catch (e) {}
    }
  });
  [Object.prototype, Array.prototype, RegExp.prototype, Number.prototype, Boolean.prototype, Function.prototype, ArrayBuffer.prototype, JSON].forEach(function(p){
    if (p) { try { Object.freeze(p); } catch (e) {} }
  });
  [
    function(){ return Object.getPrototypeOf(function*(){}); },
    function(){ return Object.getPrototypeOf((function*(){})()); },
    function(){ return Object.getPrototypeOf(async function(){}); }
  ].forEach(function(probe){
    try {
      var p = probe();
      if (p && p !== Object.prototype && p !== Function.prototype) Object.freeze(p);
    } catch (e) {}
  });
  if (typeof Int8Array === "function") {
    try {
      var taProto = Object.getPrototypeOf(Int8Array.prototype);
      if (taProto && taProto !== Object.prototype) Object.freeze(taProto);
    } catch (e) {}
  }
})()`, false)

// HardenSandboxVM configures stack limits, native allocation caps, and ReDoS-safe RegExp guards on vm.
func HardenSandboxVM(vm *goja.Runtime) error {
	return hardenSandboxVM(vm, rewriteDefaultErr)
}

func hardenSandboxVM(vm *goja.Runtime, rewrite func(string) (string, error)) error {
	if vm == nil {
		return nil
	}
	getOrCreateVMGuardState(vm)
	vm.SetMaxCallStackSize(maxJSCallStackSize)
	if rewrite == nil {
		rewrite = rewriteDefaultErr
	}
	if err := installSafeAllocGuards(vm, rewrite); err != nil {
		return err
	}
	if err := installSafeRegExp(vm); err != nil {
		return err
	}
	_, err := vm.RunProgram(lockBuiltinsProgram)
	return err
}

func installSafeAllocGuards(vm *goja.Runtime, rewrite func(string) (string, error)) error {
	state := getOrCreateVMGuardState(vm)
	val, err := vm.RunProgram(safeAllocGuardProgram)
	if err != nil {
		return err
	}
	fn, ok := goja.AssertFunction(val)
	if !ok {
		return fmt.Errorf("%w: failed to initialize alloc guards", ErrScriptFailed)
	}
	recordAlloc := vm.ToValue(func(bytes int64) {
		state.chargeAlloc(vm, bytes)
	})
	nativeRepeat := vm.ToValue(func(s string, count int) string {
		if count <= 0 || s == "" {
			return ""
		}
		return strings.Repeat(s, count)
	})
	nativeJoin := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return safeArrayJoin(vm, state, call.Argument(0), call.Argument(1))
	})
	rewriteCode := vm.ToValue(func(code string, asFuncBody bool) string {
		if len(code) > maxScriptSourceBytes {
			throwRangeError(vm, "script source exceeds size limit")
		}
		if asFuncBody {
			const prefix, suffix = "function __brsFn(){\n", "\n}"
			rewritten, rerr := rewrite(prefix + code + suffix)
			if rerr != nil {
				throwRangeError(vm, rerr.Error())
			}
			if strings.HasPrefix(rewritten, prefix) && strings.HasSuffix(rewritten, suffix) {
				return rewritten[len(prefix) : len(rewritten)-len(suffix)]
			}
			return rewritten
		}
		rewritten, rerr := rewrite(code)
		if rerr != nil {
			throwRangeError(vm, rerr.Error())
		}
		return rewritten
	})
	_, err = fn(
		goja.Undefined(),
		vm.ToValue(maxJSAllocBytes),
		vm.ToValue(maxJSArrayOpLength),
		vm.ToValue(maxJSSplitElements),
		vm.ToValue(maxJSRegexInputBytes),
		recordAlloc,
		nativeRepeat,
		nativeJoin,
		rewriteCode,
	)
	return err
}

// RewriteCompatScript applies compatibility and RegExpLiteral safety rewrites for sandboxed JS execution.
func RewriteCompatScript(source string) string {
	return rewriteDefault(source)
}

func throwRangeError(vm *goja.Runtime, msg string) {
	if vm == nil {
		return
	}
	if ctor := vm.Get("RangeError"); ctor != nil && !goja.IsUndefined(ctor) {
		if obj, err := vm.New(ctor, vm.ToValue(msg)); err == nil && obj != nil {
			panic(obj)
		}
	}
	panic(vm.NewGoError(fmt.Errorf("RangeError: %s", msg)))
}
