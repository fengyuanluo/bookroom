package script_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"bookroom/internal/legado/script"
)

// regression: regexp2 ReDoS protection times out deterministically while preserving JS RegExp semantics
func TestScriptRegExpReDoSProtectionAndSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := script.NewRuntime(script.Policy{Timeout: 3 * time.Second})

	redosScripts := []struct {
		name string
		code string
	}{
		{"lookahead_literal_test", `/(?=a)(a+)+b/.test("a".repeat(35) + "c")`},
		{"lookahead_new_regexp", `(new RegExp("(?=a)(a+)+b")).test("a".repeat(35) + "c")`},
		{"global_nonzero_lastIndex", `var r = /(a+)+b/g; r.lastIndex = 1; r.exec("a".repeat(35) + "c")`},
		{"non_ascii_global_match", `("中文" + "a".repeat(35) + "c").match(/(a+)+b/g)`},
		{"lookahead_replace", `("a".repeat(35) + "c").replace(/(?=a)(a+)+b/g, "x")`},
		{"lookahead_search", `("a".repeat(35) + "c").search(/(?=a)(a+)+b/)`},
		{"lookahead_split", `("a".repeat(35) + "c").split(/(?=a)(a+)+b/)`},
		{"lookahead_matchAll", `Array.from(("a".repeat(35) + "c").matchAll(/(?=a)(a+)+b/g))`},
	}

	for _, tc := range redosScripts {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := rt.Eval(ctx, tc.code, nil)
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("expected ErrScriptFailed for %s, got %v", tc.name, err)
			}
		})
	}

	out, err := rt.Eval(ctx, `
		var g = /\d+/g;
		var m1 = g.exec("a12b34");
		var m2 = g.exec("a12b34");
		var m3 = g.exec("a12b34");
		var lb = /(?<=id=)\d+/.exec("id=99");
		var br = /(a)\1/.test("aa");
		var sl = /a\/b/.test("a/b");
		var rep = "k1v2".replace(/([a-z])(\d)/g, "$1:$2;");
		var repFn = "ab".replace(/[a-z]/g, function(ch){ return ch.toUpperCase(); });
		var sp = "a,b;c".split(/[,;]/);
		var uni = "😀a😀b".match(/😀./g);
		JSON.stringify({
			m1: m1[0], i1: g.lastIndex,
			m2: m2[0], m3: m3,
			lb: lb[0], br: br, sl: sl,
			rep: rep, repFn: repFn, sp: sp, uni: uni
		});
	`, nil)
	if err != nil {
		t.Fatalf("valid regexes failed: %v", err)
	}
	for _, sub := range []string{`"m1":"12"`, `"m2":"34"`, `"m3":null`, `"lb":"99"`, `"br":true`, `"sl":true`, `"rep":"k:1;v:2;"`, `"repFn":"AB"`, `"sp":["a","b","c"]`, `"uni":["😀a","😀b"]`} {
		if !strings.Contains(fmt.Sprint(out), sub) {
			t.Fatalf("expected %s in %v", sub, out)
		}
	}
}
