package script

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/fetcher"
)

var (
	ErrScriptFailed      = errors.New("script_failed")
	ErrScriptTimeout     = errors.New("script_timeout")
	ErrUnsafeGlobal      = errors.New("unsafe global access")
	ErrScriptUnsupported = errors.New("script_unsupported")
)

const (
	defaultWebViewUserAgent = "Mozilla/5.0 (Linux; Android 10; K; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.0.0 Mobile Safari/537.36"
	legadoAndroidID         = "reader0000000000"
	defaultScriptTimeout    = 10 * time.Second
	defaultMaxConcurrentVMs = 32
	maxEvalHTTPSubreqs      = 25
	// Operation-level caps (F-04/F-42): per-eval counters reset every
	// element eval, so a Runtime (one engine operation) also carries
	// cumulative subrequest/HTTP-byte budgets across all its evals.
	maxOperationHTTPSubreqs = 2000
	maxOperationHTTPBytes   = 256 << 20
	maxBatchURLs            = 20
	maxBatchConcurrency     = 4
	maxReGetRecursionDepth  = 1
)

type Bindings map[string]any

// Policy configures Runtime sandbox limits, repositories, and callbacks.
type Policy struct {
	AllowLog         bool
	Timeout          time.Duration
	MaxConcurrentVMs int
	SourceKey        string
	BaseURL          string
	Fetcher          domain.Fetcher
	Source           *domain.BookSource
	Cookie           *fetcher.SessionCookieStore
	Cache            *NamespacedCache
	FileCache        *FileCache
	Variables        domain.VariableRepository
	FileRoot         string
	FileQuota        *FileQuota
	InfoMap          *InfoMap
	MemoryBudget     *MemoryBudget
	ProgramCache     *ProgramCache
	RewriteCache     *RewriteCache
	OnReUiView       func(deltaUp bool)
	OnUpUiData       func(data map[string]any)
	OnReGetBook      func(ctx context.Context, book *domain.Book) error
	OnRefreshTocURL  func(ctx context.Context, book *domain.Book) (string, error)
}

// Runtime executes sandboxed Legado JS via Goja with bounded VM concurrency and zero global GC mutation.
type Runtime struct {
	policy       Policy
	timeout      time.Duration
	vmSem        chan struct{}
	cache        *NamespacedCache
	fileCache    *FileCache
	cookie       *MemoryCookieStore
	variables    domain.VariableRepository
	fileQuota    *FileQuota
	programs     *ProgramCache
	callSites    *ProgramCache
	rewriteCache *RewriteCache
	budget       *MemoryBudget
	opSubreqs    atomic.Int32
	opHTTPBytes  atomic.Int64
	logs         *logBuffer
	ttfCache     *ttfCache
	tempMu       sync.Mutex
	tempVars     map[string]map[string]string
}

type evalContext struct {
	ctx           context.Context
	stage         string
	sourceKey     string
	sourceID      string
	src           *domain.BookSource
	subreqs       *atomic.Int32
	refreshLib    func() error
	budget        *MemoryBudget
	budgetCharged *atomic.Int64
	httpBytes     *atomic.Int64
	opSubreqs     *atomic.Int32
	opHTTPBytes   *atomic.Int64
}

func (c evalContext) acquireBytes(n int64) error {
	if n <= 0 || c.budget == nil {
		return nil
	}
	if err := c.budget.Acquire(n); err != nil {
		return err
	}
	if c.budgetCharged != nil {
		c.budgetCharged.Add(n)
	}
	return nil
}

func (c evalContext) releaseBytes(n int64) {
	if n <= 0 || c.budget == nil {
		return
	}
	if c.budgetCharged != nil {
		c.budgetCharged.Add(-n)
	}
	c.budget.Release(n)
}

func (c evalContext) releaseBudget() {
	if c.budget == nil || c.budgetCharged == nil {
		return
	}
	if n := c.budgetCharged.Swap(0); n > 0 {
		c.budget.Release(n)
	}
}

func (c evalContext) chargeHTTPResponse(n int64) error {
	if n <= 0 {
		return nil
	}
	if c.budget != nil {
		if err := c.acquireBytes(n); err != nil {
			return err
		}
	}
	if c.opHTTPBytes != nil {
		for {
			cur := c.opHTTPBytes.Load()
			if cur+n > maxOperationHTTPBytes {
				if c.budget != nil {
					c.releaseBytes(n)
				}
				return fmt.Errorf("%w: %w: per-operation HTTP response bytes exceeded (%d > %d)",
					ErrScriptFailed, ErrMemoryBudget, cur+n, maxOperationHTTPBytes)
			}
			if c.opHTTPBytes.CompareAndSwap(cur, cur+n) {
				break
			}
		}
	}
	if c.httpBytes != nil {
		for {
			cur := c.httpBytes.Load()
			if cur+n > maxEvalHTTPResponseBytes {
				if c.opHTTPBytes != nil {
					c.opHTTPBytes.Add(-n)
				}
				if c.budget != nil {
					c.releaseBytes(n)
				}
				return fmt.Errorf("%w: %w: per-evaluation HTTP response bytes exceeded (%d > %d)",
					ErrScriptFailed, ErrMemoryBudget, cur+n, maxEvalHTTPResponseBytes)
			}
			if c.httpBytes.CompareAndSwap(cur, cur+n) {
				break
			}
		}
	}
	return nil
}

func (c evalContext) nextSubreq() error {
	if c.opSubreqs != nil {
		if n := c.opSubreqs.Add(1); n > maxOperationHTTPSubreqs {
			return fmt.Errorf("%w: exceeded %d HTTP subrequests per operation", ErrScriptFailed, maxOperationHTTPSubreqs)
		}
	}
	if c.subreqs == nil {
		return nil
	}
	if n := c.subreqs.Add(1); n > maxEvalHTTPSubreqs {
		return fmt.Errorf("%w: exceeded %d HTTP subrequests per evaluation", ErrScriptFailed, maxEvalHTTPSubreqs)
	}
	return nil
}

// reserveHTTPBytes pre-charges n against per-eval/per-operation HTTP caps
// and the shared MemoryBudget BEFORE a fetch reads its body, so batch
// fetches account bytes as they arrive instead of after all bodies are
// resident (F-04). On success the charge stands for the eval; call
// releaseHTTPReservation only when no body is retained.
func (c evalContext) reserveHTTPBytes(n int64) error {
	return c.chargeHTTPResponse(n)
}

func (c evalContext) releaseHTTPReservation(n int64) {
	if n <= 0 {
		return
	}
	if c.httpBytes != nil {
		c.httpBytes.Add(-n)
	}
	if c.opHTTPBytes != nil {
		c.opHTTPBytes.Add(-n)
	}
	c.releaseBytes(n)
}

// httpBytesRemaining reports how many more HTTP response bytes this eval
// may charge, for sizing per-request MaxBodyBytes before fetching.
func (c evalContext) httpBytesRemaining() int64 {
	remaining := int64(maxEvalHTTPResponseBytes)
	if c.httpBytes != nil {
		remaining -= c.httpBytes.Load()
	}
	if c.opHTTPBytes != nil {
		if opRemaining := int64(maxOperationHTTPBytes) - c.opHTTPBytes.Load(); opRemaining < remaining {
			remaining = opRemaining
		}
	}
	if c.budget != nil {
		if budgetRemaining := c.budget.Remaining(); budgetRemaining >= 0 && budgetRemaining < remaining {
			remaining = budgetRemaining
		}
	}
	if remaining < 0 {
		return 0
	}
	return remaining
}

func NewRuntime(policy Policy) *Runtime {
	timeout := policy.Timeout
	if timeout <= 0 {
		timeout = defaultScriptTimeout
	}
	maxVMs := policy.MaxConcurrentVMs
	if maxVMs <= 0 {
		maxVMs = defaultMaxConcurrentVMs
	}
	cache := policy.Cache
	if cache == nil {
		cache = NewNamespacedCache()
	}
	fc := policy.FileCache
	if fc == nil {
		fc = NewFileCache("")
	}
	vars := policy.Variables
	if vars == nil {
		vars = newMemoryVariableRepository()
	}
	quota := policy.FileQuota
	if quota == nil {
		quota = SharedFileQuota(policy.FileRoot)
	}
	var allowedCookieURLs []string
	if strings.TrimSpace(policy.SourceKey) != "" {
		allowedCookieURLs = append(allowedCookieURLs, policy.SourceKey)
	}
	if strings.TrimSpace(policy.BaseURL) != "" {
		allowedCookieURLs = append(allowedCookieURLs, policy.BaseURL)
	}
	if policy.Source != nil && strings.TrimSpace(policy.Source.BookSourceURL) != "" {
		allowedCookieURLs = append(allowedCookieURLs, policy.Source.BookSourceURL)
	}
	rewrite := policy.RewriteCache
	if rewrite == nil {
		rewrite = defaultRewriteCache
	}
	programs := policy.ProgramCache
	if programs == nil {
		programs = NewProgramCacheWithRewrite(defaultProgramCacheSize, rewrite)
	}
	callSites := policy.ProgramCache
	if callSites == nil {
		callSites = NewProgramCacheWithRewrite(defaultProgramCacheSize, rewrite)
	}
	return &Runtime{
		policy:       policy,
		timeout:      timeout,
		vmSem:        make(chan struct{}, maxVMs),
		cache:        cache,
		fileCache:    fc,
		cookie:       NewScopedMemoryCookieStore(policy.Cookie, allowedCookieURLs...),
		variables:    vars,
		fileQuota:    quota,
		programs:     programs,
		callSites:    callSites,
		rewriteCache: rewrite,
		budget:       policy.MemoryBudget,
		logs:         newLogBuffer(defaultLogMaxEntries, defaultLogMaxBytes),
		ttfCache:     newTTFCache(defaultTTFCacheSize),
		tempVars:     make(map[string]map[string]string),
	}
}

type stageContextKey struct{}
type reGetDepthKey struct{}

func WithStage(ctx context.Context, stage string) context.Context {
	return context.WithValue(ctx, stageContextKey{}, stage)
}

func WithSubStage(ctx context.Context, sub string) context.Context {
	if parent := StageFromContext(ctx); parent != "" {
		return WithStage(ctx, parent+"."+sub)
	}
	return WithStage(ctx, sub)
}

func StageFromContext(ctx context.Context) string {
	stage, _ := ctx.Value(stageContextKey{}).(string)
	return stage
}

func reGetDepthFromContext(ctx context.Context) int {
	if v, ok := ctx.Value(reGetDepthKey{}).(int); ok {
		return v
	}
	return 0
}

func withIncrementedReGetDepth(ctx context.Context) context.Context {
	return context.WithValue(ctx, reGetDepthKey{}, reGetDepthFromContext(ctx)+1)
}

// PageSession reuses a single Goja VM (with jsLib compiled/executed once) across rules
// on one source page. The VM is created lazily on the first Eval so pure CSS/JSONPath/
// XPath/Regex sources never instantiate goja or harden a sandbox.
type PageSession struct {
	r              *Runtime
	src            *domain.BookSource
	vm             *goja.Runtime
	mu             sync.Mutex
	closed         bool
	tainted        bool
	slotHeld       bool
	globalSlotHeld bool
	globalSemRef   chan struct{}
}

// globalVMSem bounds live PageSession VMs across ALL Runtimes (F-42:
// vmSem alone is per-Runtime, so concurrent operations each got their
// own allowance). Sized to the worker concurrency ceiling via SetGlobalMaxConcurrentVMs.
var (
	globalVMSemMu sync.Mutex
	globalVMSem   = make(chan struct{}, defaultMaxConcurrentVMs)
)

// SetGlobalMaxConcurrentVMs resizes the shared PageSession VM semaphore so
// Goja VM concurrency aligns with the worker's LegadoMaxConcurrency setting.
func SetGlobalMaxConcurrentVMs(n int) {
	if n < 1 {
		n = defaultMaxConcurrentVMs
	}
	globalVMSemMu.Lock()
	globalVMSem = make(chan struct{}, n)
	globalVMSemMu.Unlock()
}

func currentGlobalVMSem() chan struct{} {
	globalVMSemMu.Lock()
	ch := globalVMSem
	globalVMSemMu.Unlock()
	return ch
}

func (ps *PageSession) releaseSlotsLocked() {
	if ps.slotHeld {
		<-ps.r.vmSem
		ps.slotHeld = false
	}
	if ps.globalSlotHeld && ps.globalSemRef != nil {
		<-ps.globalSemRef
		ps.globalSlotHeld = false
		ps.globalSemRef = nil
	}
}

// NewPageSession creates a lazily initialized reusable page session for one source page.
func (r *Runtime) NewPageSession(_ context.Context, src *domain.BookSource) (*PageSession, error) {
	if src != nil {
		if feat, ok := domain.DetectBrowserFeatureInText(src.JSLib); ok {
			return nil, domain.NewUnsupportedBrowserError(feat)
		}
	}
	return &PageSession{r: r, src: src}, nil
}

func (r *Runtime) initPageSessionVM(ctx context.Context, src *domain.BookSource) (*goja.Runtime, error) {
	vm := goja.New()
	vm.SetMaxCallStackSize(maxJSCallStackSize)
	initCtx, cancel := context.WithTimeout(ctx, r.timeout)
	if r.budget != nil {
		initCtx = WithMemoryBudget(initCtx, r.budget)
	}
	defer cancel()
	endExec := BeginVMExecution(vm, initCtx)
	defer endExec()
	var intMu sync.Mutex
	initFinished := false
	vm.ClearInterrupt()
	stopInterrupt := context.AfterFunc(initCtx, func() {
		intMu.Lock()
		defer intMu.Unlock()
		if !initFinished {
			vm.Interrupt(ErrScriptTimeout)
		}
	})
	defer func() {
		stopInterrupt()
		intMu.Lock()
		initFinished = true
		intMu.Unlock()
		vm.ClearInterrupt()
	}()

	runCtx := r.newEvalContext(initCtx, src, nil)
	defer runCtx.releaseBudget()
	if err := r.installSafeGlobals(vm, runCtx); err != nil {
		return nil, runCtx.wrapRunError(err)
	}
	if err := r.loadSourceJSLib(vm, runCtx); err != nil {
		return nil, err
	}
	return vm, nil
}

func (ps *PageSession) ensureVMLocked(ctx context.Context) (*goja.Runtime, error) {
	if ps.vm != nil && !ps.tainted {
		return ps.vm, nil
	}
	if !ps.globalSlotHeld {
		gsem := currentGlobalVMSem()
		select {
		case gsem <- struct{}{}:
			ps.globalSlotHeld = true
			ps.globalSemRef = gsem
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !ps.slotHeld {
		select {
		case ps.r.vmSem <- struct{}{}:
			ps.slotHeld = true
		case <-ctx.Done():
			ps.releaseSlotsLocked()
			return nil, ctx.Err()
		}
	}
	fresh, err := ps.r.initPageSessionVM(ctx, ps.src)
	if err != nil {
		ps.vm = nil
		ps.tainted = true
		ps.releaseSlotsLocked()
		return nil, err
	}
	ps.vm = fresh
	ps.tainted = false
	return ps.vm, nil
}

// Close releases the VM concurrency slot (if acquired) and discards the per-page VM.
func (ps *PageSession) Close() {
	if ps == nil {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if !ps.closed {
		ps.closed = true
		ps.vm = nil
		ps.releaseSlotsLocked()
	}
}

func (ps *PageSession) Eval(ctx context.Context, script string, input any) (any, error) {
	return ps.EvalWithBindings(ctx, script, Bindings{"result": input})
}

func (ps *PageSession) EvalWithBindings(ctx context.Context, script string, bindings Bindings) (any, error) {
	return ps.evalRawWithBindings(ctx, script, bindings, nil)
}

func (r *Runtime) evalRawWithBindings(ctx context.Context, script string, bindings Bindings, initVM bool, onValue func(goja.Value) (any, error)) (any, error) {
	if feat, ok := domain.DetectBrowserFeatureInText(script); ok {
		return nil, domain.NewUnsupportedBrowserError(feat)
	}
	gsem := currentGlobalVMSem()
	select {
	case gsem <- struct{}{}:
		defer func() { <-gsem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case r.vmSem <- struct{}{}:
		defer func() { <-r.vmSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	vm := goja.New()
	vm.SetMaxCallStackSize(maxJSCallStackSize)
	src := sourceFromBindings(r.policy.Source, bindings)
	val, err := r.evalRawInVM(ctx, vm, src, script, bindings, initVM)
	if err != nil {
		return nil, err
	}
	if onValue != nil {
		return onValue(val)
	}
	return val.Export(), nil
}

func (ps *PageSession) evalRawWithBindings(ctx context.Context, script string, bindings Bindings, onValue func(goja.Value) (any, error)) (any, error) {
	if ps == nil {
		return nil, ErrScriptFailed
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.closed {
		return nil, ErrScriptFailed
	}
	vm, err := ps.ensureVMLocked(ctx)
	if err != nil {
		return nil, err
	}
	if bindings == nil {
		bindings = Bindings{}
	}
	if ps.src != nil {
		if _, ok := bindings["source"]; !ok {
			bindings["source"] = ps.src
		}
	}
	val, err := ps.r.evalRawInVM(ctx, vm, ps.src, script, bindings, false)
	if err != nil {
		// F-42: only timeout/interrupt/allocation failures taint the VM.
		// An ordinary JS exception (per-element field errors are routine)
		// must not force a full VM + jsLib rebuild for the next element.
		if isTaintingScriptError(err) {
			ps.tainted = true
			if ps.vm != nil {
				untrackFetchResponses(ps.vm)
				untrackSelectionTokens(ps.vm)
			}
			ps.vm = nil
		}
		return nil, err
	}
	if onValue != nil {
		return onValue(val)
	}
	return val.Export(), nil
}

func isTaintingScriptError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrScriptTimeout) || errors.Is(err, ErrMemoryBudget) {
		return true
	}
	msg := err.Error()
	for _, marker := range []string{"script_timeout", "memory_budget_exceeded", "cumulative JS memory", "allocation limit exceeded", "allocation budget exceeded"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (r *Runtime) Eval(ctx context.Context, script string, input any) (any, error) {
	return r.EvalWithBindings(ctx, script, Bindings{"result": input})
}

func (r *Runtime) EvalWithBindings(ctx context.Context, script string, bindings Bindings) (any, error) {
	return r.evalRawWithBindings(ctx, script, bindings, true, nil)
}

func (r *Runtime) evalInVM(ctx context.Context, vm *goja.Runtime, src *domain.BookSource, script string, bindings Bindings, initVM bool) (any, error) {
	val, err := r.evalRawInVM(ctx, vm, src, script, bindings, initVM)
	if err != nil {
		return nil, err
	}
	return val.Export(), nil
}

func (r *Runtime) evalRawInVM(ctx context.Context, vm *goja.Runtime, src *domain.BookSource, script string, bindings Bindings, initVM bool) (out goja.Value, err error) {
	if feat, ok := domain.DetectBrowserFeatureInText(script); ok {
		return nil, domain.NewUnsupportedBrowserError(feat)
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	if r.budget != nil {
		ctx = WithMemoryBudget(ctx, r.budget)
	}
	defer cancel()
	endExec := BeginVMExecution(vm, ctx)
	defer endExec()
	var intMu sync.Mutex
	evalFinished := false
	vm.ClearInterrupt()
	stopInterrupt := context.AfterFunc(ctx, func() {
		intMu.Lock()
		defer intMu.Unlock()
		if !evalFinished {
			vm.Interrupt(ErrScriptTimeout)
		}
	})
	defer func() {
		stopInterrupt()
		intMu.Lock()
		evalFinished = true
		intMu.Unlock()
		vm.ClearInterrupt()
	}()

	runCtx := r.newEvalContext(ctx, src, bindings)
	defer runCtx.releaseBudget()
	runCtx.refreshLib = func() error {
		return r.loadSourceJSLib(vm, runCtx)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if ae := domain.ClassifyAppError(errors.New(formatBoundedScriptErr(recovered))); ae.Code == "unsupported_browser_capability" || ae.Code == "challenge_required" {
				err = ae
			} else if recoveredErr, ok := recovered.(error); ok && errors.Is(recoveredErr, ErrScriptTimeout) {
				err = runCtx.wrap(ErrScriptTimeout, recovered)
			} else {
				err = runCtx.wrap(ErrScriptFailed, recovered)
			}
			out = nil
		}
	}()

	if initVM {
		if err := r.installSafeGlobals(vm, runCtx); err != nil {
			return nil, runCtx.wrapRunError(err)
		}
	} else {
		// Refresh ctx-bound java/cache/cookie bindings for this eval inside a reused PageSession.
		_ = vm.Set("java", r.javaBindings(vm, runCtx))
		_ = vm.Set("cache", r.cacheBindings(vm, runCtx))
		if r.policy.InfoMap != nil {
			_ = vm.Set("infoMap", NewInfoMapJSObject(vm, runCtx.ctx, r.policy.InfoMap))
		}
	}

	prevBindings := make(map[string]goja.Value, len(bindings))
	for key, value := range bindings {
		if isForbiddenBinding(key) {
			return nil, fmt.Errorf("%w: %s", ErrUnsafeGlobal, key)
		}
		if !initVM {
			prev := vm.Get(key)
			if prev == nil {
				prev = goja.Undefined()
			}
			prevBindings[key] = prev
		}
		if key == "source" {
			if srcVal, ok := value.(*domain.BookSource); ok {
				value = r.SourceBindings(runCtx.ctx, srcVal, runCtx.refreshLib)
			}
		}
		if err := vm.Set(key, r.prepareBindingValue(vm, runCtx, key, value)); err != nil {
			return nil, runCtx.wrap(ErrScriptFailed, err)
		}
	}
	if !initVM {
		defer func() {
			for k, v := range prevBindings {
				_ = vm.Set(k, v)
			}
		}()
	}
	if initVM {
		if err := r.loadSourceJSLib(vm, runCtx); err != nil {
			return nil, err
		}
	}
	value, err := r.runScriptCached(vm, "eval.main", script)
	if err != nil {
		return nil, runCtx.wrapRunError(err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, runCtx.wrap(ErrScriptTimeout, ctxErr)
	}
	return value, nil
}

func (r *Runtime) newEvalContext(ctx context.Context, src *domain.BookSource, bindings Bindings) evalContext {
	runCtx := evalContext{
		ctx:           ctx,
		stage:         StageFromContext(ctx),
		sourceKey:     r.sourceKeyForBindings(src, bindings),
		src:           src,
		subreqs:       &atomic.Int32{},
		budget:        r.budget,
		budgetCharged: &atomic.Int64{},
		httpBytes:     &atomic.Int64{},
		opSubreqs:     &r.opSubreqs,
		opHTTPBytes:   &r.opHTTPBytes,
	}
	if src != nil {
		runCtx.sourceID = src.SourceID
	}
	if runCtx.sourceID == "" {
		runCtx.sourceID = runCtx.sourceKey
	}
	return runCtx
}

func (c evalContext) wrapRunError(err error) error {
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		if inner, ok := interrupted.Value().(error); ok {
			if errors.Is(inner, ErrMemoryBudget) {
				return c.wrapWithBudget(inner)
			}
			if errors.Is(inner, ErrScriptFailed) {
				return c.wrap(ErrScriptFailed, inner)
			}
		}
		return c.wrap(ErrScriptTimeout, err)
	}
	if errors.Is(err, ErrMemoryBudget) || strings.Contains(err.Error(), ErrMemoryBudget.Error()) {
		return c.wrapWithBudget(err)
	}
	if strings.Contains(err.Error(), ErrScriptTimeout.Error()) {
		return c.wrap(ErrScriptTimeout, err)
	}
	if ae := domain.ClassifyAppError(err); ae.Code == "unsupported_browser_capability" || ae.Code == "challenge_required" {
		return ae
	}
	return c.wrap(ErrScriptFailed, err)
}

func (c evalContext) wrapWithBudget(err any) error {
	message := formatBoundedScriptErr(err)
	stage := c.stage
	if stage == "" {
		stage = "unknown"
	}
	if c.sourceID != "" {
		return fmt.Errorf("%w: %w: stage=%s source=%s: %s", ErrScriptFailed, ErrMemoryBudget, stage, c.sourceID, message)
	}
	return fmt.Errorf("%w: %w: stage=%s: %s", ErrScriptFailed, ErrMemoryBudget, stage, message)
}

func (c evalContext) wrap(kind error, err any) error {
	message := formatBoundedScriptErr(err)
	stage := c.stage
	if stage == "" {
		stage = "unknown"
	}
	if c.sourceID != "" {
		return fmt.Errorf("%w: stage=%s source=%s: %s", kind, stage, c.sourceID, message)
	}
	return fmt.Errorf("%w: stage=%s: %s", kind, stage, message)
}

// sourceKeyForBindings returns the per-source isolation namespace (F-23),
// not the stripped rate-limit key. Policy.SourceKey carries the full
// source URL (or SourceID via src); suffix variants stay isolated.
func (r *Runtime) sourceKeyForBindings(src *domain.BookSource, bindings Bindings) string {
	if src != nil && (src.SourceID != "" || src.BookSourceURL != "") {
		return SourceNamespaceKey(src.SourceID, src.BookSourceURL)
	}
	if key := strings.TrimSpace(r.policy.SourceKey); key != "" {
		return SourceNamespaceKey("", key)
	}
	return SourceNamespaceKey("", sourceKeyFromBindings(src, bindings))
}

func sourceFromBindings(fallback *domain.BookSource, bindings Bindings) *domain.BookSource {
	if fallback != nil {
		return fallback
	}
	for _, key := range []string{"__source", "source"} {
		if src, ok := bindings[key].(*domain.BookSource); ok && src != nil {
			return src
		}
	}
	return nil
}

func (r *Runtime) loadSourceJSLib(vm *goja.Runtime, runCtx evalContext) error {
	src := runCtx.src
	if src == nil || strings.TrimSpace(src.JSLib) == "" {
		return nil
	}
	program, err := r.programs.compile(src.JSLib)
	if err != nil {
		return runCtx.wrap(ErrScriptFailed, err)
	}
	if _, err := vm.RunProgram(program); err != nil {
		return runCtx.wrapRunError(err)
	}
	return nil
}

func (r *Runtime) runScriptCached(vm *goja.Runtime, site, script string) (goja.Value, error) {
	program, err := r.callSites.compileScript(site, script)
	if err != nil {
		return nil, err
	}
	return vm.RunProgram(program)
}

func (r *Runtime) Logs() []string {
	return r.logs.Snapshot()
}

func (r *Runtime) log(message string) {
	if r.policy.AllowLog {
		r.logs.Append(message)
	}
}
