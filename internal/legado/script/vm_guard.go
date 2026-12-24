package script

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/redact"
	"bookroom/internal/legado/rule"
)

const (
	maxJSRegexMatches            = 100_000
	maxJSRegexInputBytes         = maxJSAllocBytes // 8 MiB
	maxNativeFastRegexInputBytes = 16 << 10        // 16 KiB
	maxJSSplitElements           = 100_000
	maxScriptErrorBytes          = 1024
)

type vmGuardEntry struct {
	id    uint64
	ptr   weak.Pointer[goja.Runtime]
	state *vmGuardState
}

type vmGuardState struct {
	mu              sync.Mutex
	ctx             context.Context
	deadline        time.Time
	allocBytes      int64
	maxAlloc        int64
	budget          *MemoryBudget
	budgetCharged   int64
	boundBook       *domain.Book              // host-side book pointer, never exposed to JS (F-46)
	fetchObjects    map[*goja.Object]struct{} // response objects registered by this VM's evals
	selectionTokens map[string]struct{}       // registry tokens created by this VM's bindings
}

const vmGuardShardCount = 32

type vmGuardShard struct {
	mu      sync.Mutex
	entries map[uintptr]vmGuardEntry
}

var (
	vmGuardShards [vmGuardShardCount]vmGuardShard
	nextGuardID   atomic.Uint64
)

func vmGuardShardFor(addr uintptr) *vmGuardShard {
	// Mix the pointer bits so sequential allocations spread across shards.
	h := uint64(addr)
	h ^= h >> 17
	h *= 0x9e3779b97f4a7c15
	return &vmGuardShards[h&(vmGuardShardCount-1)]
}

func getOrCreateVMGuardState(vm *goja.Runtime) *vmGuardState {
	if vm == nil {
		return &vmGuardState{maxAlloc: maxJSCumulativeAllocBytes}
	}
	addr := reflect.ValueOf(vm).Pointer()
	shard := vmGuardShardFor(addr)
	shard.mu.Lock()
	if entry, ok := shard.entries[addr]; ok && entry.ptr.Value() == vm {
		st := entry.state
		shard.mu.Unlock()
		return st
	}
	if shard.entries == nil {
		shard.entries = make(map[uintptr]vmGuardEntry)
	}
	id := nextGuardID.Add(1)
	st := &vmGuardState{maxAlloc: maxJSCumulativeAllocBytes}
	shard.entries[addr] = vmGuardEntry{
		id:    id,
		ptr:   weak.Make(vm),
		state: st,
	}
	shard.mu.Unlock()

	runtime.AddCleanup(vm, func(k struct {
		addr uintptr
		id   uint64
	}) {
		sh := vmGuardShardFor(k.addr)
		sh.mu.Lock()
		var cleaned *vmGuardState
		if entry, ok := sh.entries[k.addr]; ok && entry.id == k.id {
			cleaned = entry.state
			delete(sh.entries, k.addr)
		}
		sh.mu.Unlock()
		if cleaned != nil {
			cleaned.releaseRegistries()
		}
	}, struct {
		addr uintptr
		id   uint64
	}{addr: addr, id: id})

	return st
}

// releaseRegistries drops any live registry entries owned by this VM.
func (s *vmGuardState) releaseRegistries() {
	s.mu.Lock()
	objs := s.fetchObjects
	s.fetchObjects = nil
	tokens := s.selectionTokens
	s.selectionTokens = nil
	s.mu.Unlock()
	for obj := range objs {
		unregisterFetchResponse(obj)
	}
	for token := range tokens {
		rule.UnregisterSelectionToken(token)
	}
}

func getVMGuardState(vm *goja.Runtime) *vmGuardState {
	if vm == nil {
		return nil
	}
	addr := reflect.ValueOf(vm).Pointer()
	shard := vmGuardShardFor(addr)
	shard.mu.Lock()
	entry, ok := shard.entries[addr]
	shard.mu.Unlock()
	if ok && entry.ptr.Value() == vm {
		return entry.state
	}
	return nil
}

// --- Process heap watchdog (F-04 backstop) ---
// Goja has no per-VM heap limit and plain JS allocation (object/array
// growth) cannot be fully charged through recordAlloc. One shared
// watchdog samples process heap while any VM executes; if heap grows far
// beyond the baseline captured when execution started, it interrupts the
// active VMs with ErrMemoryBudget instead of letting the supervisor
// SIGKILL the whole worker (which fails every in-flight RPC). Collateral
// interruption of co-resident evals is deliberate: it is strictly better
// than process death, and only triggers at heap levels that would
// otherwise approach the RSS hard limit.
const (
	heapWatchdogInterval  = 20 * time.Millisecond
	heapWatchdogGrowthCap = 160 << 20 // growth above execution baseline
	heapWatchdogFloor     = 256 << 20 // never interrupt below this heap size
)

var heapWatchdog = struct {
	sync.Mutex
	active   map[*goja.Runtime]int // refcount: nested executions share a VM
	baseline uint64
	running  bool
}{active: map[*goja.Runtime]int{}}

func heapLimitFor(baseline uint64) uint64 {
	limit := baseline + heapWatchdogGrowthCap
	if limit < heapWatchdogFloor {
		limit = heapWatchdogFloor
	}
	return limit
}

func heapWatchdogEnter(vm *goja.Runtime) {
	if vm == nil {
		return
	}
	heapWatchdog.Lock()
	if len(heapWatchdog.active) == 0 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		heapWatchdog.baseline = ms.HeapAlloc
	}
	heapWatchdog.active[vm]++
	start := !heapWatchdog.running
	heapWatchdog.running = true
	heapWatchdog.Unlock()
	if start {
		go heapWatchdogLoop()
	}
}

func heapWatchdogExit(vm *goja.Runtime) {
	heapWatchdog.Lock()
	if heapWatchdog.active[vm] <= 1 {
		delete(heapWatchdog.active, vm)
	} else {
		heapWatchdog.active[vm]--
	}
	heapWatchdog.Unlock()
}

func heapWatchdogLoop() {
	ticker := time.NewTicker(heapWatchdogInterval)
	defer ticker.Stop()
	for range ticker.C {
		heapWatchdog.Lock()
		if len(heapWatchdog.active) == 0 {
			heapWatchdog.running = false
			heapWatchdog.Unlock()
			return
		}
		baseline := heapWatchdog.baseline
		vms := make([]*goja.Runtime, 0, len(heapWatchdog.active))
		for vm := range heapWatchdog.active {
			vms = append(vms, vm)
		}
		heapWatchdog.Unlock()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > heapLimitFor(baseline) {
			err := fmt.Errorf("%w: %w: process heap %d bytes exceeds watchdog limit %d", ErrScriptFailed, ErrMemoryBudget, ms.HeapAlloc, heapLimitFor(baseline))
			for _, vm := range vms {
				vm.Interrupt(err)
			}
			// Re-baseline so a heap that stays high (retained caches)
			// does not interrupt every subsequent eval forever; the
			// next growth spurt is what matters.
			heapWatchdog.Lock()
			heapWatchdog.baseline = ms.HeapAlloc
			heapWatchdog.Unlock()
		}
	}
}

// trackFetchResponse records obj against vm's guard state. When the outermost
// execution ends, all tracked objects are unregistered from the global registry
// so dead VMs are not pinned; nested executions share the outer scope.
func trackFetchResponse(vm *goja.Runtime, obj *goja.Object) {
	if vm == nil || obj == nil {
		return
	}
	st := getOrCreateVMGuardState(vm)
	st.mu.Lock()
	if st.fetchObjects == nil {
		st.fetchObjects = make(map[*goja.Object]struct{})
	}
	st.fetchObjects[obj] = struct{}{}
	st.mu.Unlock()
}

// untrackSelectionTokens unregisters all selection tokens recorded for a VM.
// Called when an eval (outermost execution) or PageSession ends.
func untrackSelectionTokens(vm *goja.Runtime) {
	if vm == nil {
		return
	}
	st := getVMGuardState(vm)
	if st == nil {
		return
	}
	st.mu.Lock()
	tokens := st.selectionTokens
	st.selectionTokens = nil
	st.mu.Unlock()
	for tok := range tokens {
		rule.UnregisterSelectionToken(tok)
	}
}

func untrackFetchResponses(vm *goja.Runtime) {
	if vm == nil {
		return
	}
	st := getVMGuardState(vm)
	if st == nil {
		return
	}
	st.mu.Lock()
	objs := st.fetchObjects
	st.fetchObjects = nil
	st.mu.Unlock()
	for obj := range objs {
		unregisterFetchResponse(obj)
	}
}

// BeginVMExecution binds ctx and resets the per-execution cumulative allocation counter on vm.
// Callers should defer the returned cleanup function.
func BeginVMExecution(vm *goja.Runtime, ctx context.Context) func() {
	st := getOrCreateVMGuardState(vm)
	var deadline time.Time
	if ctx != nil {
		if d, ok := ctx.Deadline(); ok {
			deadline = d
		}
	}
	budget := memoryBudgetFromContext(ctx)
	heapWatchdogEnter(vm)
	st.mu.Lock()
	prevCtx := st.ctx
	prevDeadline := st.deadline
	prevBudget := st.budget
	prevCharged := st.budgetCharged
	st.ctx = ctx
	st.deadline = deadline
	st.budget = budget
	if prevCtx == nil {
		st.allocBytes = 0
		st.budgetCharged = 0
	}
	st.mu.Unlock()

	return func() {
		heapWatchdogExit(vm)
		st.mu.Lock()
		var release int64
		if prevCtx == nil {
			release = st.budgetCharged
			st.budgetCharged = prevCharged
		}
		st.ctx = prevCtx
		st.deadline = prevDeadline
		st.budget = prevBudget
		if prevCtx == nil {
			st.allocBytes = 0
		}
		st.mu.Unlock()
		if prevCtx == nil {
			untrackFetchResponses(vm)
			untrackSelectionTokens(vm)
		}
		if budget != nil && release > 0 {
			budget.Release(release)
		}
	}
}

func vmContext(vm *goja.Runtime) context.Context {
	st := getVMGuardState(vm)
	if st == nil {
		return context.Background()
	}
	st.mu.Lock()
	ctx := st.ctx
	st.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func checkVMGuard(vm *goja.Runtime) {
	st := getVMGuardState(vm)
	if st == nil {
		return
	}
	st.check(vm)
}

func chargeVMAlloc(vm *goja.Runtime, bytes int64) {
	st := getVMGuardState(vm)
	if st == nil {
		return
	}
	st.chargeAlloc(vm, bytes)
}

func (s *vmGuardState) check(vm *goja.Runtime) {
	s.mu.Lock()
	ctx := s.ctx
	deadline := s.deadline
	s.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		if vm != nil {
			vm.Interrupt(ErrScriptTimeout)
		}
		panic(ErrScriptTimeout)
	}
	if !deadline.IsZero() && time.Now().After(deadline) {
		if vm != nil {
			vm.Interrupt(ErrScriptTimeout)
		}
		panic(ErrScriptTimeout)
	}
}

func (s *vmGuardState) chargeAlloc(vm *goja.Runtime, bytes int64) {
	if bytes <= 0 {
		s.check(vm)
		return
	}
	s.mu.Lock()
	ctx := s.ctx
	deadline := s.deadline
	if ctx != nil && ctx.Err() != nil {
		s.mu.Unlock()
		if vm != nil {
			vm.Interrupt(ErrScriptTimeout)
		}
		panic(ErrScriptTimeout)
	}
	if !deadline.IsZero() && time.Now().After(deadline) {
		s.mu.Unlock()
		if vm != nil {
			vm.Interrupt(ErrScriptTimeout)
		}
		panic(ErrScriptTimeout)
	}
	s.allocBytes += bytes
	over := s.maxAlloc > 0 && s.allocBytes > s.maxAlloc
	maxAlloc := s.maxAlloc
	budget := s.budget
	s.mu.Unlock()

	if over {
		err := fmt.Errorf("%w: cumulative JS memory allocation budget exceeded (%d bytes)", ErrScriptFailed, maxAlloc)
		if vm != nil {
			vm.Interrupt(err)
		}
		panic(err)
	}
	if budget != nil {
		if err := budget.Acquire(bytes); err != nil {
			if vm != nil {
				vm.Interrupt(err)
			}
			panic(err)
		}
		s.mu.Lock()
		s.budgetCharged += bytes
		s.mu.Unlock()
	}
}

func formatBoundedScriptErr(v any) string {
	var raw string
	switch x := v.(type) {
	case string:
		raw = x
	case error:
		raw = x.Error()
	default:
		raw = fmt.Sprint(x)
	}
	// regexp2 timeout errors embed the whole input; strip it (B2-27).
	if i := strings.Index(raw, " on input `"); i >= 0 {
		raw = raw[:i] + " on input [redacted]"
	}
	if len(raw) > maxScriptErrorBytes*4 {
		raw = truncateUTF8Bytes(raw, maxScriptErrorBytes*4)
	}
	redacted := redact.String(raw)
	if len(redacted) <= maxScriptErrorBytes {
		return redacted
	}
	return truncateUTF8Bytes(redacted, maxScriptErrorBytes) + "...(truncated)"
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var freezeStringProtoProgram = goja.MustCompile("freeze_string_proto.js", `try { Object.freeze(String.prototype); } catch (e) {}`, false)

func freezeStringPrototype(vm *goja.Runtime) error {
	if vm == nil {
		return nil
	}
	_, err := vm.RunProgram(freezeStringProtoProgram)
	return err
}

func safeArrayJoin(vm *goja.Runtime, state *vmGuardState, target, sepVal goja.Value) goja.Value {
	obj := target.ToObject(vm)
	if obj == nil {
		return vm.ToValue("")
	}
	lv := obj.Get("length")
	var rawLen int64
	if lv != nil && !goja.IsUndefined(lv) && !goja.IsNull(lv) {
		rawLen = lv.ToInteger()
	}
	if rawLen < 0 || rawLen > maxJSArrayOpLength {
		throwRangeError(vm, "Array.prototype.join length limit exceeded")
	}
	sep := ","
	if sepVal != nil && !goja.IsUndefined(sepVal) {
		sep = sepVal.String()
	}
	if int64(len(sep)) > maxJSAllocBytes {
		throwRangeError(vm, "Array.prototype.join allocation limit exceeded")
	}
	if rawLen == 0 {
		return vm.ToValue("")
	}
	sepTotal := (rawLen - 1) * int64(len(sep))
	if sepTotal > maxJSAllocBytes {
		throwRangeError(vm, "Array.prototype.join allocation limit exceeded")
	}
	elemStr := func(v goja.Value) string {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			return ""
		}
		return v.String()
	}
	n := int(rawLen)
	if n <= 8192 {
		pieces := make([]string, n)
		total := sepTotal
		for i := 0; i < n; i++ {
			if i&255 == 0 {
				checkVMGuard(vm)
			}
			s := elemStr(obj.Get(strconv.Itoa(i)))
			total += int64(len(s))
			if total > maxJSAllocBytes {
				throwRangeError(vm, "Array.prototype.join allocation limit exceeded")
			}
			pieces[i] = s
		}
		if total > 0 {
			state.chargeAlloc(vm, total)
		}
		var b strings.Builder
		b.Grow(int(total))
		for i, s := range pieces {
			if i > 0 && sep != "" {
				b.WriteString(sep)
			}
			b.WriteString(s)
		}
		return vm.ToValue(b.String())
	}
	byIdx := make(map[int]string)
	var keys []int
	total := sepTotal
	for cur := obj; cur != nil; cur = cur.Prototype() {
		for _, k := range cur.Keys() {
			idx, err := strconv.Atoi(k)
			if err != nil || idx < 0 || idx >= n {
				continue
			}
			if _, seen := byIdx[idx]; seen {
				continue
			}
			s := elemStr(cur.Get(k))
			total += int64(len(s))
			if total > maxJSAllocBytes {
				throwRangeError(vm, "Array.prototype.join allocation limit exceeded")
			}
			byIdx[idx] = s
			keys = append(keys, idx)
		}
	}
	if total > 0 {
		state.chargeAlloc(vm, total)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.Grow(int(total))
	pos := 0
	for _, idx := range keys {
		if sep != "" && idx > pos {
			gap := idx - pos
			if pos > 0 {
				b.WriteString(strings.Repeat(sep, gap))
			} else if gap > 1 {
				b.WriteString(strings.Repeat(sep, gap-1))
			}
		}
		if idx > 0 && sep != "" {
			b.WriteString(sep)
		}
		b.WriteString(byIdx[idx])
		pos = idx + 1
	}
	if sep != "" && pos < n {
		tail := n - pos
		if pos > 0 {
			b.WriteString(strings.Repeat(sep, tail))
		} else if tail > 1 {
			b.WriteString(strings.Repeat(sep, tail-1))
		}
	}
	return vm.ToValue(b.String())
}
