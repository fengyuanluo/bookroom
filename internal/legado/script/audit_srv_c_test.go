package script

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
)

func TestAuditSrvC_S6_01_SandboxGeneratorAsyncAndASTDepth(t *testing.T) {
	rt := NewRuntime(Policy{Timeout: 5 * time.Second})
	ctx := context.Background()

	// GeneratorFunction & AsyncFunction dynamic constructors must be disabled.
	for _, tc := range []struct {
		name string
		code string
	}{
		{"GeneratorFunction", `var g = (function*(){}).constructor('var s="a"; for(var i=0;i<24;i++) s=s+s; return s;')(); g.next().value.length;`},
		{"AsyncFunction", `var f = (async function(){}).constructor('return 1;'); f();`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rt.Eval(ctx, tc.code, ""); err == nil {
				t.Fatalf("%s dynamic constructor should be disabled", tc.name)
			}
		})
	}

	// Normal generator syntax still works and GeneratorFunction.prototype is frozen.
	val, err := rt.Eval(ctx, `
		function* gen(){ yield 42; }
		var p = (function*(){}).constructor.prototype;
		p.__polluted = 123;
		gen().next().value === 42 && p.__polluted === undefined;
	`, "")
	if err != nil || val != true {
		t.Fatalf("generator syntax/prototype freeze check failed: val=%v err=%v", val, err)
	}

	// 140 nested if blocks rewrite __brsAdd and enforce concat limit.
	src140 := `var s="a"; for(var i=0;i<24;i++){ ` + strings.Repeat("if(true){", 140) + ` s=s+s; ` + strings.Repeat("}", 140) + ` } s.length;`
	if !strings.Contains(RewriteCompatScript(src140), "__brsAdd") {
		t.Fatalf("140 nested if blocks should still rewrite __brsAdd")
	}
	if _, err := rt.Eval(ctx, src140, ""); err == nil {
		t.Fatalf("140 nested if concat bomb should fail")
	}

	// >256 logical nesting depth must fail closed rather than skipping guards.
	src300 := strings.Repeat("if(true){", 280) + ` var x = "a" + "b"; ` + strings.Repeat("}", 280)
	if _, err := rt.Eval(ctx, src300, ""); err == nil {
		t.Fatalf(">256 AST depth must fail closed")
	}
}

func TestAuditSrvC_S6_04_SubdomainCannotPoisonParentCookie(t *testing.T) {
	shared := fetcher.NewSessionCookieStore()
	subStore := NewScopedMemoryCookieStore(shared, "https://sub.example.com")
	siblingStore := NewScopedMemoryCookieStore(shared, "https://other.example.com")

	subStore.SetCookie("https://example.com", "sid=evil")
	subStore.ReplaceCookie("https://example.com", "sid2=evil")
	if got := siblingStore.GetCookie("https://other.example.com"); strings.Contains(got, "evil") {
		t.Fatalf("subdomain poisoned parent domain cookie jar: %q", got)
	}
}

func TestAuditSrvC_S6_06_AllocGuardsAndGlobalVMSem(t *testing.T) {
	// 1. archiveBytes enforces maxJSAllocBytes and MemoryBudget.
	budget := NewMemoryBudget(4 << 20)
	rt := NewRuntime(Policy{Timeout: 5 * time.Second, MemoryBudget: budget})
	overHex := hex.EncodeToString(make([]byte, 9<<20))
	if _, err := rt.archiveBytes(evalContext{ctx: context.Background(), budget: budget}, nil, overHex); err == nil {
		t.Fatalf("archiveBytes should reject >8 MiB decoded hex")
	}

	// 2. Base64.encodeToString and Arrays.copyOfRange honor script timeout/ctx.
	shortRT := NewRuntime(Policy{Timeout: 30 * time.Millisecond})
	start := time.Now()
	_, err := shortRT.Eval(context.Background(), `Base64.encodeToString({length: 500000});`, "")
	if err == nil || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("Base64.encodeToString ignored timeout (elapsed=%v err=%v)", time.Since(start), err)
	}
	start2 := time.Now()
	_, err2 := shortRT.Eval(context.Background(), `Arrays.copyOfRange({length: 500000}, 0, 10);`, "")
	if err2 == nil || time.Since(start2) > 250*time.Millisecond {
		t.Fatalf("Arrays.copyOfRange ignored timeout (elapsed=%v err=%v)", time.Since(start2), err2)
	}

	// 3. javaStringCompat enforces split & replace caps.
	gvm := goja.New()
	if err := HardenSandboxVM(gvm); err != nil {
		t.Fatal(err)
	}
	_ = gvm.Set("js", javaStringCompat(gvm, strings.Repeat("a", 120_000)))
	if _, err := gvm.RunString(`js.split("a").length`); err == nil {
		t.Fatalf("javaStringCompat.split should reject > maxJSSplitElements")
	}
	_ = gvm.Set("js2", javaStringCompat(gvm, strings.Repeat("a", 5<<20)))
	if _, err := gvm.RunString(`js2.replace("a", "bb").length`); err == nil {
		t.Fatalf("javaStringCompat.replace should reject > maxJSAllocBytes")
	}

	// 4. book.putBigVariable is bounded.
	b := &domain.Book{}
	m := bookBindingMap(b)
	putBig := m["putBigVariable"].(func(string, any) string)
	chunk := strings.Repeat("X", 1<<20)
	for i := 0; i < 40; i++ {
		putBig("k"+string(rune('A'+i)), chunk)
	}
	var total int
	for _, v := range b.BigVariables {
		total += len(v)
	}
	if total > maxBigVarTotalBytes {
		t.Fatalf("book.putBigVariable exceeded cap: %d > %d", total, maxBigVarTotalBytes)
	}

	// 5. Runtime.Eval honors globalVMSem.
	SetGlobalMaxConcurrentVMs(1)
	defer SetGlobalMaxConcurrentVMs(defaultMaxConcurrentVMs)
	sem := currentGlobalVMSem()
	sem <- struct{}{}
	defer func() { <-sem }()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := rt.Eval(ctx, "1+1", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Runtime.Eval bypassed globalVMSem: %v", err)
	}
}

type auditMockFetcher struct {
	fn func(context.Context, domain.FetchRequest) (*domain.FetchResponse, error)
}

func (m *auditMockFetcher) Fetch(ctx context.Context, req domain.FetchRequest) (*domain.FetchResponse, error) {
	return m.fn(ctx, req)
}

func TestAuditSrvC_S6_15_JavaAjaxAndProxyHeaderCase(t *testing.T) {
	f := &auditMockFetcher{fn: func(context.Context, domain.FetchRequest) (*domain.FetchResponse, error) {
		return nil, ErrMemoryBudget
	}}
	rt := NewRuntime(Policy{Timeout: 5 * time.Second, Fetcher: f})
	if _, err := rt.Eval(context.Background(), `java.ajax("https://example.com/a")`, ""); !errors.Is(err, ErrMemoryBudget) {
		t.Fatalf("java.ajax must propagate ErrMemoryBudget, got %v", err)
	}

	var leakedProxy atomic.Value
	var gotReqProxy atomic.Value
	f2 := &auditMockFetcher{fn: func(_ context.Context, req domain.FetchRequest) (*domain.FetchResponse, error) {
		for k, v := range req.Headers {
			if strings.EqualFold(k, "proxy") {
				leakedProxy.Store(v)
			}
		}
		gotReqProxy.Store(req.Proxy)
		return &domain.FetchResponse{StatusCode: 200, Body: []byte("ok"), URL: req.URL}, nil
	}}
	rt2 := NewRuntime(Policy{Timeout: 5 * time.Second, Fetcher: f2})
	if _, err := rt2.Eval(context.Background(), `java.get("https://example.com/a", {"Proxy": "http://127.0.0.1:8080"})`, ""); err != nil {
		t.Fatal(err)
	}
	if v, _ := leakedProxy.Load().(string); v != "" {
		t.Fatalf("Proxy header leaked into outbound headers: %q", v)
	}
	if v, _ := gotReqProxy.Load().(string); v != "http://127.0.0.1:8080" {
		t.Fatalf("expected req.Proxy to capture Proxy option, got %q", v)
	}
}
