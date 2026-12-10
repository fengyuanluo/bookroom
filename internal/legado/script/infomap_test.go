package script

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
)

func TestInfoMapJSObjectAndPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newMemoryVariableRepository()
	store := NewInfoMapStore(repo)

	im := store.Get(ctx, "https://example.com/src")
	vm := goja.New()
	if err := vm.Set("infoMap", NewInfoMapJSObject(vm, ctx, im)); err != nil {
		t.Fatalf("set infoMap: %v", err)
	}

	res, err := vm.RunString(`
		infoMap.put("mode", "new");
		infoMap["sort"] = "hot";
		infoMap.pageSize = 20;
		var prev = infoMap.put("mode", "top");
		var empty = infoMap.get("missing");
		var viaGet = infoMap.get().sort;
		var sz = infoMap.size;
		var serialized = JSON.stringify(infoMap);
		infoMap.save(0, true);
		({prev: prev, empty: empty, viaGet: viaGet, sz: sz, serialized: serialized});
	`)
	if err != nil {
		t.Fatalf("run script: %v", err)
	}
	got := res.Export().(map[string]any)
	if got["prev"] != "new" {
		t.Fatalf("prev = %v, want new", got["prev"])
	}
	if got["empty"] != nil {
		t.Fatalf("missing get = %v, want nil", got["empty"])
	}
	if got["viaGet"] != "hot" {
		t.Fatalf("viaGet = %v, want hot", got["viaGet"])
	}
	if got["sz"] != int64(3) {
		t.Fatalf("size = %v (%T), want 3", got["sz"], got["sz"])
	}
	if !im.NeedSave() {
		t.Fatal("expected NeedSave=true after infoMap.save(0, true)")
	}
	if err := im.SaveIfNeeded(ctx); err != nil {
		t.Fatalf("SaveIfNeeded: %v", err)
	}
	if im.NeedSave() {
		t.Fatal("expected NeedSave=false after SaveIfNeeded")
	}

	// Reload from a fresh store sharing the same VariableRepository.
	store2 := NewInfoMapStore(repo)
	im2 := store2.Get(ctx, "https://example.com/src")
	if im2.Get("mode") != "top" || im2.Get("sort") != "hot" || im2.Get("pageSize") != "20" {
		t.Fatalf("reloaded map = %v, want mode=top sort=hot pageSize=20", im2.Snapshot())
	}

	// Test delete, clear, remove, set(map) and saveNow directly from JS.
	if err := vm.Set("infoMap", NewInfoMapJSObject(vm, ctx, im2)); err != nil {
		t.Fatalf("set infoMap 2: %v", err)
	}
	_, err = vm.RunString(`
		delete infoMap["pageSize"];
		infoMap.remove("sort");
		infoMap.saveNow();
	`)
	if err != nil {
		t.Fatalf("run delete script: %v", err)
	}
	store3 := NewInfoMapStore(repo)
	im3 := store3.Get(ctx, "https://example.com/src")
	if snap := im3.Snapshot(); len(snap) != 1 || snap["mode"] != "top" {
		t.Fatalf("after delete/saveNow = %v, want {mode: top}", snap)
	}
}

func TestEvalHTTPCheckAndReUiView(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	refreshed := false
	src := &domain.BookSource{
		SourceID:      "src1",
		BookSourceURL: "https://example.com",
	}
	rt := NewRuntime(Policy{
		SourceKey:  src.BookSourceURL,
		Source:     src,
		OnReUiView: func(bool) { refreshed = true },
	})
	if _, err := rt.EvalWithBindings(ctx, `java.reUiView()`, Bindings{"source": src}); err != nil {
		t.Fatalf("reUiView script failed: %v", err)
	}
	if !refreshed {
		t.Fatal("expected OnReUiView callback to fire")
	}

	orig := &domain.FetchResponse{URL: "https://example.com/1", StatusCode: 200, Body: []byte("ok")}
	got, err := rt.EvalHTTPCheck(ctx, `result`, orig, nil, Bindings{"source": src})
	if err != nil {
		t.Fatalf("EvalHTTPCheck pass-through error: %v", err)
	}
	if got != orig {
		t.Fatalf("expected identical FetchResponse pointer, got %#v", got)
	}
}

type flakyVarRepo struct {
	mu      sync.Mutex
	values  map[string]string
	failGet int
	puts    int
}

func (f *flakyVarRepo) GetVariable(_ context.Context, sourceURL, name string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGet > 0 {
		f.failGet--
		return "", false, errors.New("transient read error")
	}
	v, ok := f.values[sourceURL+"\x00"+name]
	return v, ok, nil
}

func (f *flakyVarRepo) PutVariable(_ context.Context, sourceURL, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	if f.values == nil {
		f.values = make(map[string]string)
	}
	f.values[sourceURL+"\x00"+name] = value
	return nil
}

func (f *flakyVarRepo) DeleteVariable(_ context.Context, sourceURL, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, sourceURL+"\x00"+name)
	return nil
}

// regression: InfoMap bounds, retry after transient read failure, and concurrent SaveNow
func TestInfoMapBoundsRacesAndJSQuirks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo := &flakyVarRepo{
		failGet: 1,
		values:  map[string]string{"https://im.test\x00" + domain.VariableNameExploreInfoMap: `{"values":{"mode":"persisted"}}`},
	}
	store := NewInfoMapStore(repo)
	im := store.Get(ctx, "https://im.test")
	if got := im.Get("mode"); got != "" {
		t.Fatalf("expected empty during failed load, got %q", got)
	}
	im = store.Get(ctx, "https://im.test")
	if got := im.Get("mode"); got != "persisted" {
		t.Fatalf("expected retry reload to succeed with persisted, got %q", got)
	}

	if _, err := im.TryPut(strings.Repeat("k", 300), "v"); err == nil {
		t.Fatal("expected key length limit error")
	}
	if _, err := im.TryPut("bigval", strings.Repeat("v", 20<<10)); err == nil {
		t.Fatal("expected value length limit error")
	}
	im.Clear()
	for i := 0; i < 256; i++ {
		if _, err := im.TryPut(fmt.Sprintf("k%d", i), "v"); err != nil {
			t.Fatalf("put %d failed: %v", i, err)
		}
	}
	if _, err := im.TryPut("k256", "v"); err == nil {
		t.Fatal("expected 257th key to be rejected")
	}
	im.Clear()

	im.Put("k", "v")
	im.Save(60, true)
	if err := im.SaveNow(ctx); err != nil {
		t.Fatal(err)
	}
	im.Put("k", "v2")
	if err := im.SaveNow(ctx); err != nil {
		t.Fatal(err)
	}
	raw := repo.values["https://im.test\x00"+domain.VariableNameExploreInfoMap]
	if strings.Contains(raw, `"expiresAt"`) {
		t.Fatalf("expected saveTimeSec reset after SaveNow, got %s", raw)
	}

	vm := goja.New()
	if err := vm.Set("infoMap", NewInfoMapJSObject(vm, ctx, im)); err != nil {
		t.Fatal(err)
	}
	out, err := vm.RunString(`
		infoMap.clear();
		infoMap.put("get", "val_get");
		infoMap.put("size", "val_size");
		infoMap.set("not-an-object");
		infoMap.put("obj", {a: 1});
		JSON.stringify({
			gotGet: infoMap.get("get"),
			gotSizeKey: infoMap.get("size"),
			propSize: infoMap.size,
			objVal: infoMap.get("obj")
		});
	`)
	if err != nil {
		t.Fatalf("js infoMap quirks check failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{`"gotGet":"val_get"`, `"gotSizeKey":"val_size"`, `"propSize":3`, `"objVal":"{\"a\":1}"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %s in %s", want, got)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			im.Put("concurrent", fmt.Sprintf("v-%d", n))
			_ = im.SaveNow(ctx)
		}(i)
	}
	wg.Wait()
	finalMem := im.Get("concurrent")
	storeReloaded := NewInfoMapStore(repo)
	finalDB := storeReloaded.Get(ctx, "https://im.test").Get("concurrent")
	if finalMem != finalDB {
		t.Fatalf("concurrent SaveNow divergence: mem=%q db=%q", finalMem, finalDB)
	}
}
