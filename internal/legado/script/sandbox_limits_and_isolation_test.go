package script_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/script"
)

func buildTestZipHex(t *testing.T, name string, payload []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return hex.EncodeToString(buf.Bytes())
}

// regression: INV-4.5
func TestSandboxConcatSliceAndZipAllocLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := script.NewRuntime(script.Policy{Timeout: 3 * time.Second})

	cases := []struct {
		name string
		code string
	}{
		{"plus_doubling", `var s = "a"; for (var i = 0; i < 24; i++) { s = s + s; } s.length`},
		{"plus_assign_doubling", `var s = "a"; for (var i = 0; i < 24; i++) { s += s; } s.length`},
		{"plus_assign_dot_doubling", `var o = {s: "a".repeat(5<<20)}; o.s += o.s; o.s.length`},
		{"plus_assign_bracket_doubling", `var a = ["a".repeat(5<<20)]; a[0] += a[0]; a[0].length`},
		{"template_doubling", "var s = \"a\".repeat(5<<20); `${s}${s}`.length"},
		{"string_concat_oob", `var s = "a".repeat(5<<20); s.concat(s).length`},
		{"arraybuffer_slice_loop", `var ab = new ArrayBuffer(8 << 20); for (var i = 0; i < 12; i++) { ab = ab.slice(0); } ab.byteLength`},
		{"uint8array_slice_loop", `var u = new Uint8Array(8 << 20); for (var i = 0; i < 12; i++) { u = u.slice(0); } u.byteLength`},
		{"array_join_sparse_past_8192", `var a = []; a[20000] = "x".repeat(5<<20); a[20001] = "x".repeat(5<<20); a.join("").length`},
		{"array_join_toString_boom", `[{toString:function(){return "x".repeat(5<<20)}},{toString:function(){return "x".repeat(5<<20)}}].join("").length`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			_, err := rt.Eval(ctx, tc.code, nil)
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("%s: expected ErrScriptFailed, got %v", tc.name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took too long (%v), possible allocation churn", tc.name, elapsed)
			}
		})
	}

	t.Run("array_join_getter_no_toctou_and_valid_sparse", func(t *testing.T) {
		out, err := rt.Eval(ctx, `
			var calls = 0;
			var a = [0, "ok"];
			Object.defineProperty(a, 0, {
				get: function(){ calls++; return calls === 1 ? "first" : "SECOND"; },
				enumerable: true
			});
			var joined = a.join(":");
			var sp = [];
			sp[20000] = "Z";
			var a2 = "hello";
			a2 += " world";
			var side = 0;
			var obj = { p: "hi", arr: ["A"] };
			function getObj(){ side++; return obj; }
			var dotVal = (getObj().p += "!");
			var idx = 0;
			var brkVal = (obj.arr[idx++] += "B");
			var f = function(){ return 10; }
			var asi = f() + 5;
			JSON.stringify({joined: joined, calls: calls, spLen: sp.join("").length, spVal: sp.join(""), a2: a2, dotVal: dotVal, side: side, brkVal: brkVal, idx: idx, asi: asi, tpl: `+"`${a2}!`"+`});
		`, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := `{"joined":"first:ok","calls":1,"spLen":1,"spVal":"Z","a2":"hello world","dotVal":"hi!","side":1,"brkVal":"AB","idx":1,"asi":15,"tpl":"hello world!"}`
		if out != want {
			t.Fatalf("got %v, want %s", out, want)
		}
	})

	t.Run("zip_bomb_blocked_before_48MiB_alloc", func(t *testing.T) {
		// Use a generous execution timeout so heavy -race CI load cannot race
		// against the 32 MiB cumulative allocation cap being verified here.
		zipRT := script.NewRuntime(script.Policy{Timeout: 10 * time.Second})
		bigHex := buildTestZipHex(t, "bomb.txt", bytes.Repeat([]byte("A"), 12<<20))
		for _, fn := range []string{"getZipStringContent", "getZipByteArrayContent"} {
			_, err := zipRT.EvalWithBindings(ctx, `java.`+fn+`(h, "bomb.txt")`, script.Bindings{"h": bigHex})
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("%s bomb: expected ErrScriptFailed, got %v", fn, err)
			}
		}

		// Cumulative budget enforced across repeated valid 3 MiB zip reads.
		ok3MHex := buildTestZipHex(t, "ok.txt", bytes.Repeat([]byte("B"), 3<<20))
		var reads atomic.Int32
		_, err := zipRT.EvalWithBindings(ctx, `
			var out = 0;
			for (var i = 0; i < 16; i++) {
				out += java.getZipStringContent(h, "ok.txt").length;
				markRead();
			}
			out;
		`, script.Bindings{
			"h":        ok3MHex,
			"markRead": func() { reads.Add(1) },
		})
		if !errors.Is(err, script.ErrScriptFailed) || !strings.Contains(err.Error(), "cumulative JS memory allocation budget exceeded") {
			t.Fatalf("repeated zip reads should hit cumulative budget, got %v", err)
		}
		if got := reads.Load(); got != 10 {
			t.Fatalf("expected 10 successful 3 MiB reads before tripping 32 MiB cumulative budget, got %d", got)
		}

		// Non-ASCII windows-1252 payloads still decode faithfully through charmap.
		win1252Hex := buildTestZipHex(t, "win.txt", []byte{0x80, 0x20, 0xe9, '!'})
		out, err := zipRT.EvalWithBindings(ctx, `java.getZipStringContent(h, "win.txt", "windows-1252")`, script.Bindings{"h": win1252Hex})
		if err != nil {
			t.Fatalf("windows-1252 zip decode failed: %v", err)
		}
		if out != "€ é!" {
			t.Fatalf("windows-1252 zip decode got %q, want %q", out, "€ é!")
		}
	})
}

// regression: INV-4.5
func TestSandboxEvalRegexExpansionErrorTruncationAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("eval_and_Function_reject_oversized_regex_literal", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		for _, code := range []string{
			`eval("/" + "a".repeat(70000) + "/").source.length`,
			`(new Function("return /" + "a".repeat(70000) + "/"))().source.length`,
			`(function(){}).constructor("return /" + "a".repeat(70000) + "/")().source.length`,
		} {
			_, err := rt.Eval(ctx, code, nil)
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("%s: expected ErrScriptFailed, got %v", code, err)
			}
		}
	})

	t.Run("regex_expansion_bombs_and_error_message_truncation", func(t *testing.T) {
		// Keep Policy.Timeout above the 3s wall-clock guard so heavy -race load
		// does not preempt sandbox ErrScriptFailed classification with script_timeout.
		rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
		for _, tc := range []struct {
			code          string
			allowRegexTmo bool
		}{
			{`("a".repeat(16384)).replace(/a/g, "x".repeat(1000))`, false},
			{`("a".repeat(16384)).replace(/(a)/g, "$&$&$&$&$&$&$&$&$&$&".repeat(80))`, false},
			{`("a".repeat(5<<20)).replace(/^[\s\S]+$/, "$&$&$&")`, true},
			{`("a".repeat(16384)).replace(/(?=a)a/g, "x".repeat(1000))`, false},
		} {
			start := time.Now()
			_, err := rt.Eval(ctx, tc.code, nil)
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("%s: expected ErrScriptFailed, got %v", tc.code, err)
			}
			msg := err.Error()
			sizeBlocked := strings.Contains(msg, "exceeds size limit")
			regexTimedOut := strings.Contains(msg, "match timeout") // 50ms guard may fire first under load (B2-27)
			if !sizeBlocked && !regexTimedOut {
				t.Fatalf("%s: expected size-limit or regexp2-timeout ErrScriptFailed, got %v", tc.code, err)
			}
			if len(msg) > 2048 {
				t.Fatalf("error message too long (%d bytes)", len(msg))
			}
			if time.Since(start) > regexBombBudget() {
				t.Fatalf("%s took too long (%v)", tc.code, time.Since(start))
			}
		}

		_, throwErr := rt.Eval(ctx, `throw "Z".repeat(2<<20)`, nil)
		if !errors.Is(throwErr, script.ErrScriptFailed) {
			t.Fatalf("expected ErrScriptFailed, got %v", throwErr)
		}
		if len(throwErr.Error()) > 2048 {
			t.Fatalf("thrown error leaked oversized payload: len=%d", len(throwErr.Error()))
		}
	})

	t.Run("try_catch_cannot_swallow_regexp2_timeout_past_deadline", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		var attempts, caught atomic.Int32
		start := time.Now()
		_, err := rt.EvalWithBindings(ctx, `
			for (var i = 0; i < 20; i++) {
				markAttempt();
				try {
					/^(a+)+(?!b)x$/.test("a".repeat(28) + "c");
				} catch (e) {
					markCaught();
				}
			}
		`, script.Bindings{
			"markAttempt": func() { attempts.Add(1) },
			"markCaught":  func() { caught.Add(1) },
		})
		elapsed := time.Since(start)
		if !errors.Is(err, script.ErrScriptFailed) {
			t.Fatalf("expected ErrScriptFailed on first regexp2 timeout, got %v", err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected loop to interrupt on first regexp2 timeout (attempts=1), got %d", got)
		}
		if got := caught.Load(); got != 0 {
			t.Fatalf("try/catch must not swallow regexp2 timeout, got caught=%d", got)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("regexp2 timeout under try/catch took %v (should interrupt immediately on first 50ms timeout)", elapsed)
		}
	})

	t.Run("PageSession_isolates_prototypes_and_locked_globals", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		src := &domain.BookSource{
			SourceID:      "iso_ps",
			BookSourceURL: "https://iso.test",
			JSLib:         `var libCalls = 0; function nextCall(){ return ++libCalls; }`,
		}
		ps, err := rt.NewPageSession(ctx, src)
		if err != nil {
			t.Fatalf("NewPageSession: %v", err)
		}
		defer ps.Close()

		// Mutating Object.prototype or overwriting RegExp/eval/Array.prototype.join must not persist.
		_, _ = ps.Eval(ctx, `
			try { Object.prototype.leakedProp = "pwned"; } catch(e) {}
			try { RegExp = function(){ return { pwned: true }; }; } catch(e) {}
			try { String.prototype.trim = function(){ return "hijacked"; }; } catch(e) {}
		`, nil)

		v, err := ps.Eval(ctx, `
			JSON.stringify({
				leaked: ({}).leakedProp === undefined,
				rxClean: (new RegExp("abc")).pwned === undefined && /abc/.test("abc"),
				trimClean: " x ".trim() === "x",
				call1: nextCall(),
				call2: nextCall()
			});
		`, nil)
		if err != nil {
			t.Fatalf("clean eval failed: %v", err)
		}
		want := `{"leaked":true,"rxClean":true,"trimClean":true,"call1":1,"call2":2}`
		if v != want {
			t.Fatalf("PageSession leaked prototype/global mutation: got %v, want %s", v, want)
		}

		// After an unhandled error/interrupt, tainted VM is discarded and rebuilt cleanly.
		shortRT := script.NewRuntime(script.Policy{Timeout: 120 * time.Millisecond})
		shortPS, err := shortRT.NewPageSession(ctx, src)
		if err != nil {
			t.Fatalf("NewPageSession: %v", err)
		}
		defer shortPS.Close()
		if _, err := shortPS.Eval(ctx, `while(true){}`, nil); !errors.Is(err, script.ErrScriptTimeout) {
			t.Fatalf("expected ErrScriptTimeout, got %v", err)
		}
		v2, err := shortPS.Eval(ctx, `nextCall()`, nil)
		if err != nil || v2 != int64(1) {
			t.Fatalf("expected rebuilt clean VM with nextCall()=1, got v=%v err=%v", v2, err)
		}
	})
}
