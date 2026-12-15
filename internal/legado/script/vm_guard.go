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

	"bookroom/internal/legado/platform/redact"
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
	mu            sync.Mutex
	ctx           context.Context
	deadline      time.Time
	allocBytes    int64
	maxAlloc      int64
	budget        *MemoryBudget
	budgetCharged int64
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
		if entry, ok := sh.entries[k.addr]; ok && entry.id == k.id {
			delete(sh.entries, k.addr)
		}
		sh.mu.Unlock()
	}, struct {
		addr uintptr
		id   uint64
	}{addr: addr, id: id})

	return st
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
		if budget != nil && release > 0 {
			budget.Release(release)
		}
	}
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
