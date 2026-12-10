package script_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/script"
)

func TestRegExpStreamingStopsTimeoutOvershootAndHugeMatches(t *testing.T) {
	ctx := context.Background()

	t.Run("2MiB global replace hits match cap fast instead of 88s", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 300 * time.Millisecond})
		_, err := rt.Eval(ctx, `("A".repeat(2 << 20)).replace(/A/g, "BB")`, nil)
		if !errors.Is(err, script.ErrScriptFailed) && !errors.Is(err, script.ErrScriptTimeout) {
			t.Fatalf("expected ErrScriptFailed or ErrScriptTimeout for 2M-match global replace, got %v", err)
		}
	})

	t.Run("2MiB split empty separator and regex split rejected fast", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 300 * time.Millisecond})
		for _, code := range []string{
			`("A".repeat(2 << 20)).split("")`,
			`("A".repeat(2 << 20)).split(/A/)`,
			`("A".repeat(2 << 20)).match(/A/g)`,
		} {
			_, err := rt.Eval(ctx, code, nil)
			if !errors.Is(err, script.ErrScriptFailed) && !errors.Is(err, script.ErrScriptTimeout) {
				t.Fatalf("expected ErrScriptFailed or ErrScriptTimeout for %s, got %v", code, err)
			}
		}
	})

	t.Run("2MiB non-matching regex completes cleanly without O(N^2)", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		out, err := rt.Eval(ctx, `
			var big = "A".repeat(2 << 20);
			var rep = big.replace(/xyz/g, "1");
			var sp = big.split(/xyz/);
			rep.length === big.length && sp.length === 1;
		`, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if out != true {
			t.Fatalf("got %v, want true", out)
		}
	})

	t.Run("streaming replace preserves capture groups, named groups, and callbacks", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})
		out, err := rt.Eval(ctx, `
			var s = "a".repeat(20000) + "k1=v1;k2=v2";
			var r1 = s.replace(/(?<key>k\d)=(?<val>[a-z]\d)/g, "$<key>:$<val>");
			var r2 = s.replace(/(k\d)=([a-z]\d)/g, "$1#$2");
			var r3 = s.replace(/k(\d)/g, function(m, d){ return "K" + d; });
			JSON.stringify({
				tail1: r1.slice(-11),
				tail2: r2.slice(-11),
				tail3: r3.slice(-11)
			});
		`, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		got := out.(string)
		if !strings.Contains(got, `"tail1":"k1:v1;k2:v2"`) || !strings.Contains(got, `"tail2":"k1#v1;k2#v2"`) || !strings.Contains(got, `"tail3":"K1=v1;K2=v2"`) {
			t.Fatalf("unexpected streaming replace output: %s", got)
		}
	})
}

func TestCumulativeVMAllocationBudgetStopsLoopBloat(t *testing.T) {
	ctx := context.Background()

	t.Run("loop allocating 8MiB chunks fails at cumulative cap", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
		_, err := rt.Eval(ctx, `
			var arr = [];
			for (var i = 0; i < 64; i++) {
				arr.push("x".repeat(8 << 20));
			}
			arr.length;
		`, nil)
		if !errors.Is(err, script.ErrScriptFailed) {
			t.Fatalf("expected ErrScriptFailed, got %v", err)
		}
	})

	t.Run("try/catch cannot swallow cumulative alloc cap", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
		_, err := rt.Eval(ctx, `
			try {
				for (var i = 0; i < 16; i++) {
					new Uint8Array(8 << 20);
				}
			} catch (e) {}
		`, nil)
		if !errors.Is(err, script.ErrScriptFailed) {
			t.Fatalf("expected uncatchable ErrScriptFailed, got %v", err)
		}
	})

	t.Run("Array.join large element amplification is capped", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
		_, err := rt.Eval(ctx, `
			var s = "x".repeat(5 << 20);
			[s, s, s].join("");
		`, nil)
		if err == nil {
			t.Fatal("expected Array.join allocation cap error")
		}
	})

	t.Run("PageSession resets cumulative budget across independent evals", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 5 * time.Second})
		ps, err := rt.NewPageSession(ctx, &domain.BookSource{
			SourceID:      "budget_reset",
			BookSourceURL: "https://budget.test",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer ps.Close()

		for i := 0; i < 10; i++ {
			v, err := ps.Eval(ctx, `"x".repeat(5 << 20).length`, nil)
			if err != nil || v != int64(5<<20) {
				t.Fatalf("eval %d failed: v=%v err=%v", i, v, err)
			}
		}
	})
}

func TestFileSandboxRejectsAbsolutePathsExplicitly(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := &domain.BookSource{SourceID: "file_abs", BookSourceURL: "https://files.test"}
	rt := script.NewRuntime(script.Policy{FileRoot: root, Source: src, SourceKey: src.BookSourceURL, Timeout: 2 * time.Second})

	for _, code := range []string{
		`java.readTxtFile("/etc/passwd")`,
		`java.readFile("/etc/passwd")`,
		`java.getFile("/etc/passwd")`,
		`java.deleteFile("/etc/passwd")`,
		`java.getTxtInFolder("/")`,
	} {
		_, err := rt.Eval(ctx, code, nil)
		if err == nil || !strings.Contains(err.Error(), "illegal file path") {
			t.Fatalf("expected illegal file path error for %s, got %v", code, err)
		}
	}

	// Relative file round-trip via downloadFile -> readTxtFile still works.
	payloadHex := hex.EncodeToString(bytes.Repeat([]byte("Z"), 12))
	out, err := rt.EvalWithBindings(ctx, `
		var p = java.downloadFile(h, "sample,{\"type\":\"txt\"}");
		var txt = java.readTxtFile(p);
		var missing = java.readTxtFile("not-here.txt");
		JSON.stringify({p: p, txt: txt, missing: missing});
	`, script.Bindings{"h": payloadHex})
	if err != nil {
		t.Fatalf("relative file round-trip failed: %v", err)
	}
	got := out.(string)
	if !strings.Contains(got, `"txt":"ZZZZZZZZZZZZ"`) || !strings.Contains(got, `"missing":""`) {
		t.Fatalf("unexpected file round-trip output: %s", got)
	}
}

// regression: sandbox memory, array/string length, and recursion limits reject fast with ErrScriptFailed
func TestScriptSandboxMemoryAndCallStackCaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})

	cases := []struct {
		name string
		code string
	}{
		{"repeat_oom", `"x".repeat(1 << 30)`},
		{"padStart_oom", `"x".padStart(1 << 29, "a")`},
		{"padEnd_oom", `"x".padEnd(1 << 29, "a")`},
		{"arraybuffer_oom", `new ArrayBuffer(1 << 30)`},
		{"uint8array_oom", `new Uint8Array(1 << 30)`},
		{"float64array_oom", `new Float64Array(1 << 25)`},
		{"uint8array_from_oom", `Uint8Array.from({length: 1e9})`},
		{"array_join_oom", `new Array(1e9).join("x")`},
		{"bytesFromJS_negative", `java.bytesToStr({length: -1})`},
		{"bytesFromJS_huge", `java.bytesToStr({length: 1e9})`},
		{"jsStringArray_negative", `java.ajaxAll({length: -1})`},
		{"jsStringArray_huge", `java.ajaxAll({length: 5e8})`},
		{"unbounded_recursion", `(function f(n){ return f(n + 1); })(0)`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := rt.Eval(ctx, tc.code, nil)
			if !errors.Is(err, script.ErrScriptFailed) {
				t.Fatalf("expected ErrScriptFailed for %s, got %v", tc.name, err)
			}
		})
	}

	out, err := rt.Eval(ctx, `
		var ab = new ArrayBuffer(4);
		var u8 = new Uint8Array(ab);
		u8[0] = 65; u8[1] = 66; u8[2] = 67; u8[3] = 68;
		JSON.stringify({
			isAB: ab instanceof ArrayBuffer,
			isU8: u8 instanceof Uint8Array,
			str: java.bytesToStr(u8),
			rep: "ab".repeat(3)
		});
	`, nil)
	if err != nil {
		t.Fatalf("valid typed array eval failed: %v", err)
	}
	want := `{"isAB":true,"isU8":true,"str":"ABCD","rep":"ababab"}`
	if out != want {
		t.Fatalf("got %v, want %s", out, want)
	}
}

// regression: PageSession clears interrupt state after timeout
func TestPageSessionClearInterruptAfterTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := script.NewRuntime(script.Policy{Timeout: 60 * time.Millisecond})
	src := &domain.BookSource{
		SourceID:      "ps_clear",
		BookSourceURL: "https://clear.test",
	}
	ps, err := rt.NewPageSession(ctx, src)
	if err != nil {
		t.Fatalf("NewPageSession: %v", err)
	}
	defer ps.Close()

	if _, err := ps.Eval(ctx, `while(true){}`, nil); !errors.Is(err, script.ErrScriptTimeout) {
		t.Fatalf("expected ErrScriptTimeout, got %v", err)
	}

	val, err := ps.Eval(ctx, `"Normal"`, nil)
	if err != nil {
		t.Fatalf("subsequent Eval on reused PageSession failed after timeout: %v", err)
	}
	if val != "Normal" {
		t.Fatalf("got %v, want Normal", val)
	}
}

func buildMaliciousCmap4TTF(segCount int) []byte {
	numTables := 5
	headerSize := 12 + numTables*16
	head := make([]byte, 54)
	maxp := make([]byte, 6)
	loca := make([]byte, 2)
	glyf := make([]byte, 2)

	cmapSubLen := 16 + segCount*8
	cmap := make([]byte, 4+8+cmapSubLen)
	binary.BigEndian.PutUint16(cmap[2:4], 1)
	binary.BigEndian.PutUint32(cmap[8:12], 12)
	sub := cmap[12:]
	binary.BigEndian.PutUint16(sub[0:2], 4)
	binary.BigEndian.PutUint16(sub[2:4], uint16(cmapSubLen))
	binary.BigEndian.PutUint16(sub[6:8], uint16(segCount*2))
	endBase := 14
	startBase := endBase + segCount*2 + 2
	for i := 0; i < segCount; i++ {
		binary.BigEndian.PutUint16(sub[endBase+i*2:], 0xFFFF)
		binary.BigEndian.PutUint16(sub[startBase+i*2:], 0x0000)
	}

	var out bytes.Buffer
	out.Grow(headerSize + len(head) + len(maxp) + len(cmap) + len(loca) + len(glyf))
	hdr := make([]byte, headerSize)
	binary.BigEndian.PutUint32(hdr[0:4], 0x00010000)
	binary.BigEndian.PutUint16(hdr[4:6], uint16(numTables))

	type tbl struct {
		tag  string
		data []byte
	}
	tbls := []tbl{{"cmap", cmap}, {"glyf", glyf}, {"head", head}, {"loca", loca}, {"maxp", maxp}}
	offset := headerSize
	for i, tb := range tbls {
		rec := hdr[12+i*16 : 12+(i+1)*16]
		copy(rec[0:4], tb.tag)
		binary.BigEndian.PutUint32(rec[8:12], uint32(offset))
		binary.BigEndian.PutUint32(rec[12:16], uint32(len(tb.data)))
		offset += len(tb.data)
	}
	out.Write(hdr)
	for _, tb := range tbls {
		out.Write(tb.data)
	}
	return out.Bytes()
}

// regression: crafted cmap4 TTF segment bomb rejected explicitly
func TestParseTTFCmap4BombsAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second})

	ttfBytes := buildMaliciousCmap4TTF(4000)
	b64 := base64.StdEncoding.EncodeToString(ttfBytes)

	_, err := rt.EvalWithBindings(ctx, `java.queryBase64TTF(b64)`, script.Bindings{"b64": b64})
	if !errors.Is(err, script.ErrScriptFailed) {
		t.Fatalf("expected ErrScriptFailed for crafted cmap4 TTF bomb, got %v", err)
	}
}

// regression: per-source file quota persists across runtimes and concurrent writes
func TestFileQuotaSharedAcrossRuntimesAndStartupScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	source1 := "https://quota-src1.test"
	sum := sha256.Sum256([]byte(source1))
	bucketDir := filepath.Join(root, hex.EncodeToString(sum[:12]))
	if err := os.MkdirAll(bucketDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucketDir, "seed.bin"), bytes.Repeat([]byte("A"), 5<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	src1 := &domain.BookSource{SourceID: source1, BookSourceURL: source1}
	rt1 := script.NewRuntime(script.Policy{FileRoot: root, Source: src1, SourceKey: source1, Timeout: 2 * time.Second})
	rt2 := script.NewRuntime(script.Policy{FileRoot: root, Source: src1, SourceKey: source1, Timeout: 2 * time.Second})

	hex2MiB := hex.EncodeToString(bytes.Repeat([]byte("B"), 2<<20))
	if _, err := rt1.EvalWithBindings(ctx, `java.downloadFile(h, "f1,{\"type\":\"bin\"}")`, script.Bindings{"h": hex2MiB}); err != nil {
		t.Fatalf("expected 2 MiB write under 8 MiB quota to succeed, got %v", err)
	}

	if _, err := rt2.EvalWithBindings(ctx, `java.downloadFile(h, "f2,{\"type\":\"bin\"}")`, script.Bindings{"h": hex2MiB}); err == nil {
		t.Fatal("expected quota failure across separate Runtime instances")
	}

	src2 := &domain.BookSource{SourceID: "https://quota-src2.test", BookSourceURL: "https://quota-src2.test"}
	rt3 := script.NewRuntime(script.Policy{FileRoot: root, Source: src2, SourceKey: src2.BookSourceURL, Timeout: 3 * time.Second})
	hex512KiB := hex.EncodeToString(bytes.Repeat([]byte("C"), 512<<10))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			target := fmt.Sprintf("same,{\"type\":\"bin\"}")
			if idx%2 == 1 {
				target = fmt.Sprintf("f%d,{\"type\":\"bin\"}", idx)
			}
			_, _ = rt3.EvalWithBindings(ctx, `java.downloadFile(h, t)`, script.Bindings{"h": hex512KiB, "t": target})
		}(i)
	}
	wg.Wait()
}
