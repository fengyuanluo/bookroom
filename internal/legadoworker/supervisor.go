package legadoworker

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

// Options configures the parent Supervisor managing the legado-worker child process.
type Options struct {
	BinaryPath     string   // defaults to os.Executable()
	Args           []string // defaults to ["legado-worker"]
	ExtraEnv       []string // explicit additions; secret-looking keys are stripped (F-27)
	TrustedHosts   []string
	MemLimitMiB    int           // soft GOMEMLIMIT inside worker (default 384)
	HardRSSMiB     int           // hard parent RSS watchdog kill ceiling (default 512)
	MaxConcurrency int           // in-flight RPC ceiling inside worker (clamped 16..64, default 32)
	PollInterval   time.Duration // RSS watchdog poll cadence (default 50ms)
	// OnStateChange is invoked serially in delta-arrival order; it must be
	// fast and must not call back into the Supervisor (production enqueues).
	OnStateChange func(ctx context.Context, sourceID string, state legado.SourceState)
}

type workerResult struct {
	resp rpcResponse
	err  error
}

type skipStateChangeKey struct{}

// WithSkipStateChange disables OnStateChange callbacks for RPCs made with the returned context
// (used by read-only source checks).
func WithSkipStateChange(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipStateChangeKey{}, true)
}

func skipStateChange(ctx context.Context) bool {
	v, _ := ctx.Value(skipStateChangeKey{}).(bool)
	return v
}

const (
	workerWriteTimeout   = 5 * time.Second
	priorityAdmissionCap = 16
	priorityWriteQueue   = 32
	cancelWriteQueue     = 64
)

// admission is a bounded semaphore: at most cap holders and at most maxWait
// waiters; beyond that Acquire fails immediately with ErrWorkerBusy instead of
// piling up unbounded goroutines (F-06). Waiting respects ctx and supervisor Close.
type admission struct {
	sem     chan struct{}
	mu      sync.Mutex
	waiting int
	maxWait int
	closed  <-chan struct{}
}

func newAdmission(capacity int, closed <-chan struct{}) *admission {
	return &admission{sem: make(chan struct{}, capacity), maxWait: capacity, closed: closed}
}

func (a *admission) acquire(ctx context.Context) (func(), error) {
	select {
	case a.sem <- struct{}{}:
		return a.releaseFunc(), nil
	default:
	}
	a.mu.Lock()
	if a.waiting >= a.maxWait {
		a.mu.Unlock()
		return nil, ErrWorkerBusy
	}
	a.waiting++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.waiting--
		a.mu.Unlock()
	}()
	select {
	case a.sem <- struct{}{}:
		return a.releaseFunc(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.closed:
		return nil, ErrWorkerClosed
	}
}

func (a *admission) releaseFunc() func() {
	var once sync.Once
	return func() { once.Do(func() { <-a.sem }) }
}

// writeRequest is one NDJSON frame handed to the proc's single writer goroutine.
// State machine (mu): pending -> started (writer owns the frame) or cancelled
// (caller gave up before the writer touched it; writer skips it, stream intact).
type writeRequest struct {
	payload []byte
	done    chan error
	mu      sync.Mutex
	started bool
	skipped bool
}

func (w *writeRequest) begin() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.skipped {
		return false
	}
	w.started = true
	return true
}

// trySkip reports whether the frame had already started writing. If it had, the
// caller must send a cancel frame after it; if not, no frame will ever be sent.
func (w *writeRequest) trySkip() (alreadyStarted bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return true
	}
	w.skipped = true
	return false
}

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

type workerProc struct {
	cmd       *exec.Cmd
	pid       int
	startedAt time.Time
	workDir   string
	removeDir bool

	stdin    io.WriteCloser
	writeCh  chan *writeRequest // normal frames
	prioCh   chan *writeRequest // ping/probe + cancel frames, drained first
	writerWG sync.WaitGroup

	pendingMu  sync.Mutex
	pending    map[string]chan workerResult
	pendingCap int
	closed     bool

	killedByRSS   atomic.Bool
	rssPaused     atomic.Bool
	rssOverCount  atomic.Int32
	sentSourcesMu sync.Mutex
	sentSources   map[string]struct{}
	terminateOne  sync.Once
	stopWatch     chan struct{}
	done          chan struct{}
}

func (p *workerProc) hasSentSource(key string) bool {
	if p == nil || key == "" {
		return false
	}
	p.sentSourcesMu.Lock()
	_, ok := p.sentSources[key]
	p.sentSourcesMu.Unlock()
	return ok
}

func (p *workerProc) markSentSource(key string) {
	if p == nil || key == "" {
		return
	}
	p.sentSourcesMu.Lock()
	if p.sentSources == nil {
		p.sentSources = make(map[string]struct{})
	} else if len(p.sentSources) >= workerSourceCacheCap*2 {
		clear(p.sentSources)
	}
	p.sentSources[key] = struct{}{}
	p.sentSourcesMu.Unlock()
}

func (p *workerProc) clearSentSource(key string) {
	if p == nil || key == "" {
		return
	}
	p.sentSourcesMu.Lock()
	delete(p.sentSources, key)
	p.sentSourcesMu.Unlock()
}

func (p *workerProc) isRSSPaused() bool {
	return p.rssPaused.Load() && p.rssOverCount.Load() >= 2
}

func (p *workerProc) registerPriority(id string, priority bool) (chan workerResult, bool) {
	ch := make(chan workerResult, 1)
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	if p.closed || (!priority && p.isRSSPaused()) || len(p.pending) >= p.pendingCap {
		return nil, false
	}
	p.pending[id] = ch
	return ch, true
}

func (p *workerProc) register(id string) (chan workerResult, bool) {
	return p.registerPriority(id, false)
}

func (p *workerProc) unregister(id string) {
	p.pendingMu.Lock()
	delete(p.pending, id)
	p.pendingMu.Unlock()
}

func (p *workerProc) deliver(resp rpcResponse) {
	p.pendingMu.Lock()
	ch, ok := p.pending[resp.ID]
	if ok {
		delete(p.pending, resp.ID)
	}
	p.pendingMu.Unlock()
	if ok {
		ch <- workerResult{resp: resp}
	}
	// Unknown IDs are late replies to cancelled requests: drop them.
}

func (p *workerProc) failAll(err error) {
	p.pendingMu.Lock()
	if p.closed {
		p.pendingMu.Unlock()
		return
	}
	p.closed = true
	all := p.pending
	p.pending = nil
	p.pendingMu.Unlock()
	for _, ch := range all {
		ch <- workerResult{err: err}
	}
}

func (p *workerProc) isClosed() bool {
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	return p.closed
}

// terminate kills the worker exactly once and fails every pending caller with err.
// It never blocks on the writer: after any partial/timed-out frame write the NDJSON
// stream is untrustworthy, so the only safe recovery is a fresh process (F-05).
func (p *workerProc) terminate(err error) {
	p.terminateOne.Do(func() {
		if err == nil {
			err = ErrWorkerCrashed
		}
		p.failAll(err)
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Signal(syscall.SIGKILL)
		}
	})
}

func (p *workerProc) kill() { p.terminate(ErrWorkerCrashed) }

// enqueueWrite hands a frame to the single writer goroutine without ever blocking
// the caller on a full queue: a full queue is ErrWorkerBusy (F-05/F-06).
func (p *workerProc) enqueueWrite(w *writeRequest, priority bool) error {
	if p.isClosed() {
		return ErrWorkerCrashed
	}
	ch := p.writeCh
	if priority {
		ch = p.prioCh
	}
	select {
	case ch <- w:
		return nil
	default:
		return ErrWorkerBusy
	}
}

// writerLoop is the only goroutine that writes to worker stdin, so frames can
// never interleave. Cancel/priority frames overtake queued normal frames.
// Any write error or partial write terminates the proc immediately (F-05):
// a half frame left in the pipe would corrupt every following frame.
func (p *workerProc) writerLoop() {
	defer p.writerWG.Done()
	defer p.failQueuedWrites()
	for {
		// Drain priority first whenever anything is waiting there.
		select {
		case w := <-p.prioCh:
			if !p.writeFrame(w) {
				return
			}
			continue
		default:
		}
		select {
		case w := <-p.prioCh:
			if !p.writeFrame(w) {
				return
			}
		case w := <-p.writeCh:
			if !p.writeFrame(w) {
				return
			}
		case <-p.done:
			return
		}
	}
}

// failQueuedWrites unblocks every caller whose frame never got written.
func (p *workerProc) failQueuedWrites() {
	for {
		select {
		case w := <-p.prioCh:
			w.done <- ErrWorkerCrashed
			continue
		default:
		}
		select {
		case w := <-p.writeCh:
			w.done <- ErrWorkerCrashed
		default:
			return
		}
	}
}

// writeFrame writes one whole frame; it returns false when the writer must exit.
func (p *workerProc) writeFrame(w *writeRequest) bool {
	if !w.begin() {
		w.done <- nil // skipped before start: nothing was sent
		return true
	}
	if dl, ok := p.stdin.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(workerWriteTimeout))
	}
	n, err := writeAll(p.stdin, w.payload)
	if dl, ok := p.stdin.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Time{})
	}
	if err == nil && n != len(w.payload) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.done <- err
		p.terminate(fmt.Errorf("%w: write: %v", ErrWorkerCrashed, err))
		return false
	}
	w.done <- nil
	return true
}

func writeAll(w io.Writer, payload []byte) (int, error) {
	total := 0
	for total < len(payload) {
		n, err := w.Write(payload[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func isWriteTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// Supervisor owns a respawnable, concurrently multiplexed legado-worker child process
// and enforces a persistent 50ms /proc/<pid>/statm RSS SIGKILL watchdog.
// Individual request timeouts cancel ONLY that request inside the worker (via cancel RPC)
// instead of killing the entire worker process.
type Supervisor struct {
	opts Options

	mu         sync.Mutex
	proc       *workerProc
	closed     bool
	rapidExits int
	nextSpawn  time.Time

	closedCh  chan struct{}
	closeOnce sync.Once
	reqSeq    atomic.Uint64

	normalAdm   *admission
	priorityAdm *admission

	// stateMu serializes snapshot-clone and delta-merge of a shared *BookSource
	// so concurrent RPCs on the same source never race on its maps (F-01).
	// Only the clone/merge critical sections hold it; Marshal and RPC run unlocked
	// on per-call copies. Deltas merge in response-arrival order.
	stateMu sync.Mutex
}

// NewSupervisor creates a Supervisor (child process is spawned lazily on first call).
func NewSupervisor(opts Options) *Supervisor {
	opts.MemLimitMiB = clampWorkerMemLimit(opts.MemLimitMiB)
	if opts.HardRSSMiB <= 0 {
		opts.HardRSSMiB = 512
	}
	if opts.HardRSSMiB < 128 {
		opts.HardRSSMiB = 128
	}
	if opts.HardRSSMiB > 8192 {
		opts.HardRSSMiB = 8192
	}
	if opts.HardRSSMiB <= opts.MemLimitMiB {
		opts.HardRSSMiB = min(8192, opts.MemLimitMiB+128)
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 50 * time.Millisecond
	}
	if len(opts.Args) == 0 {
		opts.Args = []string{"legado-worker"}
	}
	opts.MaxConcurrency = clampWorkerConcurrency(opts.MaxConcurrency)
	s := &Supervisor{opts: opts, closedCh: make(chan struct{})}
	// Admission aligns with worker capacity: maxConc executing + 2*maxConc queued.
	s.normalAdm = newAdmission(3*opts.MaxConcurrency, s.closedCh)
	s.priorityAdm = newAdmission(priorityAdmissionCap, s.closedCh)
	return s
}

// MaxConcurrency reports the configured worker RPC concurrency ceiling.
func (s *Supervisor) MaxConcurrency() int {
	if s == nil || s.opts.MaxConcurrency <= 0 {
		return defaultMaxWorkerConcurrency
	}
	return s.opts.MaxConcurrency
}

// Close terminates the child worker, prevents any respawn (F-19), and waits a
// bounded time for its goroutines. Safe to call multiple times and concurrently
// with in-flight calls, which fail with ErrWorkerClosed.
func (s *Supervisor) Close() {
	s.closeOnce.Do(func() { close(s.closedCh) })
	s.mu.Lock()
	s.closed = true
	p := s.proc
	s.proc = nil
	s.mu.Unlock()
	if p != nil {
		p.terminate(ErrWorkerClosed)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
		// Bound the writerWG drain so a stuck pipe write cannot hang Close.
		done := make(chan struct{})
		go func() { p.writerWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Supervisor) isClosed() bool {
	select {
	case <-s.closedCh:
		return true
	default:
		return false
	}
}

// activeProc returns the live worker, spawning one if needed. Repeated rapid
// crashes arm an exponential respawn backoff (F-30); waiting respects ctx/Close.
func (s *Supervisor) activeProc(ctx context.Context) (*workerProc, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, ErrWorkerClosed
		}
		if s.proc != nil && !s.proc.isClosed() {
			p := s.proc
			s.mu.Unlock()
			return p, nil
		}
		if wait := time.Until(s.nextSpawn); wait > 0 {
			s.mu.Unlock()
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-s.closedCh:
				timer.Stop()
				return nil, ErrWorkerClosed
			}
		}
		p, err := s.spawnLocked()
		if err != nil {
			s.noteRapidExitLocked()
			s.mu.Unlock()
			return nil, err
		}
		s.proc = p
		s.mu.Unlock()
		return p, nil
	}
}

// noteRapidExitLocked arms respawn backoff after >=3 consecutive rapid exits:
// 200ms doubling to a 5s cap. A single OOM/crash still respawns immediately.
func (s *Supervisor) noteRapidExitLocked() {
	s.rapidExits++
	if s.rapidExits >= 3 {
		backoff := 200 * time.Millisecond << min(s.rapidExits-3, 5)
		if backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
		s.nextSpawn = time.Now().Add(backoff)
	}
}

func (s *Supervisor) noteProcExit(p *workerProc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == p {
		s.proc = nil
	}
	if s.closed {
		return
	}
	if time.Since(p.startedAt) < 2*time.Second {
		s.noteRapidExitLocked()
	} else {
		s.rapidExits = 0
		s.nextSpawn = time.Time{}
	}
}

// setEnv replaces an existing KEY=... entry in place so the child never inherits a stale
// first-match value from the parent process (exec preserves duplicates; getenv takes the first).
func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// workerEnvAllowlist is the only parent environment the worker inherits (F-27):
// locale/timezone, TLS roots, proxy settings and GOMAXPROCS. Everything else —
// JWT/storage secrets, admin password, scrape tokens — stays in the parent.
var workerEnvAllowlist = map[string]bool{
	"PATH": true, "TZ": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "GOMAXPROCS": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true,
}

func isSecretEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, frag := range []string{"SECRET", "PASSWORD", "PASSWD", "TOKEN", "API_KEY", "APIKEY", "PRIVATE", "CREDENTIAL", "_KEY"} {
		if strings.Contains(upper, frag) {
			return true
		}
	}
	return false
}

// buildWorkerEnv assembles the child environment from the allowlist, explicit
// ExtraEnv (secret-looking keys stripped even there), and supervisor-controlled
// variables, which always win.
func buildWorkerEnv(parentEnv, extraEnv []string, memLimitMiB, maxConcurrency int, trustedHosts []string, workDir string) []string {
	var env []string
	for _, kv := range parentEnv {
		key, _, ok := strings.Cut(kv, "=")
		if ok && workerEnvAllowlist[key] {
			env = append(env, kv)
		}
	}
	for _, kv := range extraEnv {
		key, _, ok := strings.Cut(kv, "=")
		if ok && !isSecretEnvKey(key) {
			env = setEnv(env, key, kv[len(key)+1:])
		}
	}
	env = setEnv(env, "BOOKROOM_LEGADO_MEM_LIMIT_MIB", strconv.Itoa(memLimitMiB))
	env = setEnv(env, "BOOKROOM_LEGADO_MAX_CONCURRENCY", strconv.Itoa(maxConcurrency))
	env = setEnv(env, "BOOKROOM_TRUSTED_SOURCE_HOSTS", strings.Join(trustedHosts, ","))
	if workDir != "" {
		env = setEnv(env, "HOME", workDir)
		env = setEnv(env, "TMPDIR", workDir)
	}
	return env
}

func (s *Supervisor) spawnLocked() (*workerProc, error) {
	bin := s.opts.BinaryPath
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("legadoworker: executable: %w", err)
		}
	}
	cmd := exec.Command(bin, s.opts.Args...)
	// Isolated cwd: the worker never runs inside the data directory (F-27).
	workDir, dirErr := os.MkdirTemp("", "bookroom-legado-worker-*")
	removeDir := dirErr == nil
	if dirErr != nil {
		workDir = os.TempDir()
	}
	cmd.Dir = workDir
	cmd.Env = buildWorkerEnv(os.Environ(), s.opts.ExtraEnv, s.opts.MemLimitMiB, s.opts.MaxConcurrency, s.opts.TrustedHosts, workDir)
	cmd.Stderr = os.Stderr      // worker diagnostics join the parent log instead of /dev/null
	applyWorkerSysProcAttr(cmd) // Pdeathsig on Linux: no orphan worker if parent dies
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		if removeDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		if removeDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		if removeDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, err
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("1000\n"), 0o644)

	p := &workerProc{
		cmd:        cmd,
		pid:        pid,
		startedAt:  time.Now(),
		workDir:    workDir,
		removeDir:  removeDir,
		stdin:      stdin,
		writeCh:    make(chan *writeRequest, 3*s.opts.MaxConcurrency),
		prioCh:     make(chan *writeRequest, priorityWriteQueue+cancelWriteQueue),
		pending:    make(map[string]chan workerResult),
		pendingCap: 3*s.opts.MaxConcurrency + priorityAdmissionCap,
		stopWatch:  make(chan struct{}),
		done:       make(chan struct{}),
	}
	p.writerWG.Add(1)
	go p.writerLoop()

	// Persistent 50ms /proc/<pid>/statm RSS watchdog for this worker instance:
	// pause new admission immediately on any spike above ceiling, and hard-kill
	// only after 3 consecutive samples stay above ceiling.
	hardRSSBytes := int64(s.opts.HardRSSMiB) << 20
	go func() {
		ticker := time.NewTicker(s.opts.PollInterval)
		defer ticker.Stop()
		overCount := 0
		for {
			select {
			case <-p.stopWatch:
				return
			case <-ticker.C:
				rss, ok := readProcRSSBytes(pid)
				if !ok {
					continue
				}
				if rss > hardRSSBytes {
					overCount++
					p.rssOverCount.Store(int32(overCount))
					if overCount >= 2 {
						p.rssPaused.Store(true)
					}
					if overCount >= 3 {
						p.killedByRSS.Store(true)
						p.terminate(fmt.Errorf("%w: exceeded %d MiB hard RSS cap", ErrWorkerKilledOOM, s.opts.HardRSSMiB))
						return
					}
				} else {
					overCount = 0
					p.rssOverCount.Store(0)
					p.rssPaused.Store(false)
				}
			}
		}
	}()

	// Dedicated reader loop demultiplexing NDJSON responses to waiting callers by ID.
	go func() {
		defer close(p.done)
		defer close(p.stopWatch)
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 64<<10), maxRPCFrameBytes+(64<<10))
		var frameErr error
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				continue
			}
			if len(line) > maxRPCFrameBytes {
				frameErr = fmt.Errorf("response frame %d bytes exceeds %d byte limit", len(line), maxRPCFrameBytes)
				p.terminate(fmt.Errorf("%w: %v", ErrWorkerCrashed, frameErr))
				break
			}
			var resp rpcResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				frameErr = err
				p.terminate(fmt.Errorf("%w: invalid response frame: %v", ErrWorkerCrashed, err))
				break
			}
			if resp.ID == "" {
				// An ID-less frame (e.g. bad_request from a half-written request)
				// means the stream is desynchronized: kill, never silently drop (F-05).
				frameErr = errors.New("id-less response frame")
				p.terminate(fmt.Errorf("%w: %v", ErrWorkerCrashed, frameErr))
				break
			}
			p.deliver(resp)
		}
		scErr := sc.Err()
		if scErr != nil && frameErr == nil {
			frameErr = scErr
			p.terminate(fmt.Errorf("%w: stdout frame error: %v", ErrWorkerCrashed, scErr))
		}
		_ = cmd.Wait()
		if p.removeDir {
			_ = os.RemoveAll(p.workDir)
		}
		s.noteProcExit(p)
		if p.killedByRSS.Load() {
			p.failAll(fmt.Errorf("%w: exceeded %d MiB hard RSS cap", ErrWorkerKilledOOM, s.opts.HardRSSMiB))
		} else if frameErr != nil {
			p.failAll(fmt.Errorf("%w: stdout frame error: %v", ErrWorkerCrashed, frameErr))
		} else {
			p.failAll(ErrWorkerCrashed)
		}
	}()

	return p, nil
}

// cloneRequestForCall deep-copies every mutable map/slice the Marshal step will
// traverse, under stateMu for the shared source, so concurrent calls sharing one
// *BookSource cannot race (F-01). Returns the original source for delta merge.
func (s *Supervisor) cloneRequestForCall(req *rpcRequest) *legado.BookSource {
	orig := req.Source
	if orig != nil {
		s.stateMu.Lock()
		cp := *orig
		cp.Cookies = maps.Clone(orig.Cookies)
		cp.Variables = maps.Clone(orig.Variables)
		cp.HomepageModules = slices.Clone(orig.HomepageModules)
		req.State = legado.SourceState{
			Cookies:   maps.Clone(orig.Cookies),
			Variables: maps.Clone(orig.Variables),
		}
		s.stateMu.Unlock()
		req.Source = &cp
	} else {
		req.State.Cookies = maps.Clone(req.State.Cookies)
		req.State.Variables = maps.Clone(req.State.Variables)
		req.State.DeletedCookies = slices.Clone(req.State.DeletedCookies)
		req.State.DeletedVariables = slices.Clone(req.State.DeletedVariables)
	}
	req.InfoMap = maps.Clone(req.InfoMap)
	req.Chapters = slices.Clone(req.Chapters)
	if req.Book != nil {
		book := *req.Book
		book.DownloadURLs = slices.Clone(book.DownloadURLs)
		book.RelatedBooks = slices.Clone(book.RelatedBooks)
		req.Book = &book
	}
	if req.RuleSub != nil {
		sub := *req.RuleSub
		if sub.DefaultEnabled != nil {
			v := *sub.DefaultEnabled
			sub.DefaultEnabled = &v
		}
		req.RuleSub = &sub
	}
	return orig
}

// estimateRequestBytes sums string/byte/map payload sizes with an early cap so an
// oversize source is rejected before Marshal allocates a >24MiB frame (F-30).
func estimateRequestBytes(req *rpcRequest) int {
	return estimateValue(reflect.ValueOf(req), 0, maxRPCFrameBytes+1)
}

func estimateValue(v reflect.Value, depth, cap int) int {
	if depth > 16 || !v.IsValid() {
		return 0
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return estimateValue(v.Elem(), depth+1, cap)
	case reflect.String:
		return min(v.Len(), cap)
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return min(v.Len(), cap)
		}
		total := 0
		for i := 0; i < v.Len() && total <= cap; i++ {
			total += estimateValue(v.Index(i), depth+1, cap-total)
		}
		return total
	case reflect.Map:
		if v.IsNil() {
			return 0
		}
		total := 0
		iter := v.MapRange()
		for iter.Next() && total <= cap {
			total += estimateValue(iter.Key(), depth+1, cap-total)
			total += estimateValue(iter.Value(), depth+1, cap-total)
		}
		return total
	case reflect.Struct:
		total := 0
		for i := 0; i < v.NumField() && total <= cap; i++ {
			total += estimateValue(v.Field(i), depth+1, cap-total)
		}
		return total
	default:
		return 0
	}
}

func (s *Supervisor) sendCancel(p *workerProc, reqID string) {
	cancelLine, _ := json.Marshal(rpcRequest{ID: "cancel-" + reqID, Method: "cancel", CancelID: reqID})
	w := &writeRequest{payload: append(cancelLine, '\n'), done: make(chan error, 1)}
	// Priority cancel queue saturated: drop instead of killing the worker and
	// tearing down every healthy sibling RPC (worker still aborts on deadline).
	_ = p.enqueueWrite(w, true)
}

const workerQueueWaitBudget = 15 * time.Second

func (s *Supervisor) call(ctx context.Context, req rpcRequest, out any) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.isClosed() {
		return 0, ErrWorkerClosed
	}

	origSource := s.cloneRequestForCall(&req)
	if req.Source != nil {
		req.SourceHash = sourceStructDigest(req.Source)
	}
	if estimateRequestBytes(&req) > maxRPCFrameBytes {
		return 0, fmt.Errorf("%w: request payload exceeds %d byte limit", ErrRequestTooLarge, maxRPCFrameBytes)
	}

	adm := s.normalAdm
	if isPriorityMethod(req.Method) {
		adm = s.priorityAdm
	}
	queueCtx, queueCancel := context.WithTimeout(ctx, min(workerQueueWaitBudget, methodTimeout(req.Method)))
	release, err := adm.acquire(queueCtx)
	queueCancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return 0, ErrWorkerBusy
		}
		return 0, err
	}
	defer release()

	// Execution budget begins after admission slot acquisition so queue waiting
	// never consumes the worker-side RPC execution window.
	callCtx, cancel := context.WithTimeout(ctx, methodTimeout(req.Method))
	defer cancel()

	fullSource := req.Source
	forceFull := false
	for cacheRetry := 0; cacheRetry < 2; cacheRetry++ {
		req.ID = strconv.FormatUint(s.reqSeq.Add(1), 10)
		if dl, ok := callCtx.Deadline(); ok {
			req.DeadlineUnixMs = dl.UnixMilli()
		}
		req.Source = fullSource

		var p *workerProc
		var respCh chan workerResult
		for attempt := 0; attempt < 4; attempt++ {
			p, err = s.activeProc(callCtx)
			if err != nil {
				return 0, err
			}
			var ok bool
			respCh, ok = p.registerPriority(req.ID, isPriorityMethod(req.Method))
			if ok {
				break
			}
			if s.isClosed() {
				return p.pid, ErrWorkerClosed
			}
			if attempt == 3 {
				return p.pid, ErrWorkerBusy
			}
			if p.isRSSPaused() {
				timer := time.NewTimer(50 * time.Millisecond)
				select {
				case <-callCtx.Done():
					timer.Stop()
					return p.pid, callCtx.Err()
				case <-timer.C:
				}
			}
			// Worker exited or paused transiently between activeProc and register; retry cleanly.
		}

		sentCached := false
		if fullSource != nil && req.SourceHash != "" && !forceFull && p.hasSentSource(req.SourceHash) {
			req.Source = nil
			sentCached = true
		}

		payload, err := json.Marshal(req)
		if err != nil {
			p.unregister(req.ID)
			return 0, err
		}
		if len(payload) > maxRPCFrameBytes {
			p.unregister(req.ID)
			// Rejected in the parent: the worker and every sibling request survive (F-30).
			return 0, fmt.Errorf("%w: request frame %d bytes exceeds %d byte limit", ErrRequestTooLarge, len(payload), maxRPCFrameBytes)
		}
		payload = append(payload, '\n')

		w := &writeRequest{payload: payload, done: make(chan error, 1)}
		if err := p.enqueueWrite(w, isPriorityMethod(req.Method)); err != nil {
			p.unregister(req.ID)
			if resErr := procTerminationError(p, respCh); resErr != nil {
				return p.pid, resErr
			}
			if s.isClosed() {
				return p.pid, ErrWorkerClosed
			}
			return p.pid, err
		}
		select {
		case werr := <-w.done:
			if werr != nil {
				p.unregister(req.ID)
				if resErr := procTerminationError(p, respCh); resErr != nil {
					return p.pid, resErr
				}
				if s.isClosed() {
					return p.pid, ErrWorkerClosed
				}
				return p.pid, fmt.Errorf("%w: write: %v", ErrWorkerCrashed, werr)
			}
		case <-callCtx.Done():
			p.unregister(req.ID)
			if w.trySkip() {
				s.sendCancel(p, req.ID)
			}
			return p.pid, callCtx.Err()
		case <-p.done:
			p.unregister(req.ID)
			if resErr := procTerminationError(p, respCh); resErr != nil {
				return p.pid, resErr
			}
			if s.isClosed() {
				return p.pid, ErrWorkerClosed
			}
			return p.pid, ErrWorkerCrashed
		}

		select {
		case <-callCtx.Done():
			p.unregister(req.ID)
			s.sendCancel(p, req.ID)
			return p.pid, callCtx.Err()
		case res := <-respCh:
			if res.err != nil {
				return p.pid, res.err
			}
			resp := res.resp
			if resp.ErrorCode == "source_cache_miss" && sentCached && !forceFull {
				p.clearSentSource(req.SourceHash)
				forceFull = true
				continue
			}
			// Mark source cached only after the worker actually processed the request (not rejected/canceled/miss, S7-13).
			if !sentCached && fullSource != nil && req.SourceHash != "" {
				switch resp.ErrorCode {
				case "worker_busy", "timeout", "canceled", "source_cache_miss", "bad_request":
				default:
					p.markSentSource(req.SourceHash)
				}
			}
			if resp.State != nil && origSource != nil {
				delta := cloneSourceState(*resp.State)
				// Merge + callback under one lock so persistence observes deltas
				// in exactly the order they were merged into the source (F-01).
				s.stateMu.Lock()
				applyStateDelta(origSource, delta)
				if s.opts.OnStateChange != nil && origSource.SourceID != "" && !skipStateChange(ctx) {
					s.opts.OnStateChange(ctx, origSource.SourceID, delta)
				}
				s.stateMu.Unlock()
			}
			// Partial result alongside an error (ChapterBatch, B2-04): decode
			// into out first so callers receive both the partial map and err.
			if resp.Error != "" && out != nil && len(resp.Result) > 0 {
				_ = json.Unmarshal(resp.Result, out)
			}
			if resp.Error != "" {
				if resp.Problem != nil {
					if resp.Problem.Code == "timeout" || resp.ErrorCode == "timeout" {
						// Worker and parent share the same deadline now; whichever
						// fires first, callers must see DeadlineExceeded.
						return resp.WorkerPID, fmt.Errorf("%w: %w", context.DeadlineExceeded, resp.Problem)
					}
					return resp.WorkerPID, resp.Problem
				}
				switch resp.ErrorCode {
				case "unsupported_browser_capability":
					return resp.WorkerPID, fmt.Errorf("%w: %s", legado.ErrUnsupportedBrowser, resp.Error)
				case "ssrf_blocked":
					return resp.WorkerPID, wrapSSRFBlocked(resp.Error)
				case "canceled":
					return resp.WorkerPID, context.Canceled
				case "timeout":
					return resp.WorkerPID, context.DeadlineExceeded
				case "worker_busy":
					return resp.WorkerPID, fmt.Errorf("%w: %s", ErrWorkerBusy, resp.Error)
				case "response_too_large":
					return resp.WorkerPID, fmt.Errorf("%w: %s", ErrResponseTooLarge, resp.Error)
				default:
					return resp.WorkerPID, errors.New(resp.Error)
				}
			}
			if out != nil && len(resp.Result) > 0 {
				if err := json.Unmarshal(resp.Result, out); err != nil {
					return resp.WorkerPID, err
				}
			}
			return resp.WorkerPID, nil
		}
	}
	return 0, ErrWorkerBusy
}

// procTerminationError converts a failed proc/pending response into the most
// specific sentinel available (ErrWorkerClosed, ErrWorkerKilledOOM, etc.).
func procTerminationError(p *workerProc, respCh chan workerResult) error {
	if respCh != nil {
		select {
		case res := <-respCh:
			if res.err != nil {
				return res.err
			}
		default:
		}
	}
	if p != nil && p.killedByRSS.Load() {
		return ErrWorkerKilledOOM
	}
	return nil
}

func cloneSourceState(st legado.SourceState) legado.SourceState {
	return legado.SourceState{
		Cookies:          maps.Clone(st.Cookies),
		DeletedCookies:   slices.Clone(st.DeletedCookies),
		Variables:        maps.Clone(st.Variables),
		DeletedVariables: slices.Clone(st.DeletedVariables),
	}
}

// readProcRSSBytes reads resident set size from Linux /proc/<pid>/statm.
func readProcRSSBytes(pid int) (int64, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

func (s *Supervisor) Ping(ctx context.Context) (int, error) {
	var res map[string]any
	return s.call(ctx, rpcRequest{Method: "ping"}, &res)
}

func (s *Supervisor) ExploreKinds(ctx context.Context, src *legado.BookSource) ([]legado.ExploreKind, error) {
	var out []legado.ExploreKind
	_, err := s.call(ctx, rpcRequest{Method: "explore_kinds", Source: src}, &out)
	return out, err
}

func (s *Supervisor) Search(ctx context.Context, src *legado.BookSource, query string, page int) ([]legado.SearchBook, error) {
	var out []legado.SearchBook
	_, err := s.call(ctx, rpcRequest{Method: "search", Source: src, Query: query, Page: page}, &out)
	return out, err
}

func (s *Supervisor) Explore(ctx context.Context, src *legado.BookSource, exploreURL string, page int) ([]legado.SearchBook, error) {
	var out []legado.SearchBook
	_, err := s.call(ctx, rpcRequest{Method: "explore", Source: src, URL: exploreURL, Page: page}, &out)
	return out, err
}

func (s *Supervisor) BookInfo(ctx context.Context, src *legado.BookSource, bookURL string) (legado.BookInfo, error) {
	var out legado.BookInfo
	_, err := s.call(ctx, rpcRequest{Method: "book_info", Source: src, URL: bookURL}, &out)
	return out, err
}

func (s *Supervisor) Toc(ctx context.Context, src *legado.BookSource, tocURL string, bookOpt ...*legado.BookInfo) ([]legado.Chapter, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out []legado.Chapter
	_, err := s.call(ctx, rpcRequest{Method: "toc", Source: src, URL: tocURL, Book: book}, &out)
	return out, err
}

func (s *Supervisor) Chapter(ctx context.Context, src *legado.BookSource, chapterURL, nextChapterURL string, bookOpt ...*legado.BookInfo) (string, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out string
	_, err := s.call(ctx, rpcRequest{Method: "chapter", Source: src, URL: chapterURL, NextChapterURL: nextChapterURL, Book: book}, &out)
	return out, err
}

func (s *Supervisor) AudioChapter(ctx context.Context, src *legado.BookSource, chapterURL, nextChapterURL string, bookOpt ...*legado.BookInfo) (legado.AudioChapterResult, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out legado.AudioChapterResult
	_, err := s.call(ctx, rpcRequest{Method: "audio_chapter", Source: src, URL: chapterURL, NextChapterURL: nextChapterURL, Book: book}, &out)
	return out, err
}

func (s *Supervisor) ChapterBatch(ctx context.Context, src *legado.BookSource, bookURL string, chapters []legado.Chapter, bookOpt ...*legado.BookInfo) (map[string]string, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out map[string]string
	_, err := s.call(ctx, rpcRequest{Method: "chapter_batch", Source: src, URL: bookURL, Chapters: chapters, Book: book}, &out)
	return out, err
}

func (s *Supervisor) LoginUI(ctx context.Context, src *legado.BookSource) (legado.LoginUIResult, error) {
	var out legado.LoginUIResult
	_, err := s.call(ctx, rpcRequest{Method: "login_ui", Source: src}, &out)
	return out, err
}

func (s *Supervisor) RunLoginAction(ctx context.Context, src *legado.BookSource, infoMap map[string]string, actionJS string) (legado.LoginActionResult, error) {
	var out legado.LoginActionResult
	_, err := s.call(ctx, rpcRequest{Method: "login_action", Source: src, InfoMap: infoMap, JSCode: actionJS}, &out)
	return out, err
}

// FetchRuleSub fetches and JS-transforms a RuleSub inside the isolated worker process.
func (s *Supervisor) FetchRuleSub(ctx context.Context, sub legado.RuleSub) ([]byte, error) {
	res, err := s.FetchRuleSubConditional(ctx, sub)
	if err != nil {
		return nil, err
	}
	return res.Raw, nil
}

// FetchRuleSubConditional fetches a RuleSub with conditional ETag support inside legado-worker.
func (s *Supervisor) FetchRuleSubConditional(ctx context.Context, sub legado.RuleSub) (legado.RuleSubFetchResult, error) {
	var out ruleSubRPCResult
	_, err := s.call(ctx, rpcRequest{Method: "fetch_rule_sub", RuleSub: &sub}, &out)
	if err != nil {
		return legado.RuleSubFetchResult{}, err
	}
	if out.NotModified {
		return legado.RuleSubFetchResult{ETag: out.ETag, NotModified: true}, nil
	}
	compressed, err := base64.StdEncoding.DecodeString(out.GzipBase64)
	if err != nil {
		return legado.RuleSubFetchResult{}, fmt.Errorf("decode ruleSub rpc payload: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return legado.RuleSubFetchResult{}, fmt.Errorf("gunzip ruleSub rpc payload: %w", err)
	}
	defer gz.Close()
	maxDecodedBytes := int64(64 << 20)
	if strings.TrimSpace(sub.JS) != "" {
		maxDecodedBytes = 16 << 20
	}
	if sub.MaxBodyBytes > 0 && sub.MaxBodyBytes < maxDecodedBytes {
		maxDecodedBytes = sub.MaxBodyBytes
	} else if sub.MaxBodyBytes <= 0 && strings.TrimSpace(sub.Name) == "import-preview" && maxDecodedBytes > 16<<20 {
		maxDecodedBytes = 16 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(gz, maxDecodedBytes+1))
	if err != nil {
		return legado.RuleSubFetchResult{}, err
	}
	if int64(len(raw)) > maxDecodedBytes {
		return legado.RuleSubFetchResult{}, fmt.Errorf("decoded ruleSub payload exceeds %d byte limit", maxDecodedBytes)
	}
	return legado.RuleSubFetchResult{Raw: raw, ETag: out.ETag}, nil
}

// TriggerTestPanic invokes the test-only worker panic hook (active only when BOOKROOM_TEST_WORKER=1).
func (s *Supervisor) TriggerTestPanic(ctx context.Context) (int, error) {
	return s.call(ctx, rpcRequest{Method: "_test_panic"}, nil)
}

// TriggerTestOversizeResponse tests the worker's internal frame size guard (active only when BOOKROOM_TEST_WORKER=1).
func (s *Supervisor) TriggerTestOversizeResponse(ctx context.Context) (int, error) {
	var out string
	return s.call(ctx, rpcRequest{Method: "_test_oversize_resp"}, &out)
}

// TriggerTestOversizeRawFrame tests supervisor kill+recovery on >32MiB raw stdout lines (active only when BOOKROOM_TEST_WORKER=1).
func (s *Supervisor) TriggerTestOversizeRawFrame(ctx context.Context) (int, error) {
	var out string
	return s.call(ctx, rpcRequest{Method: "_test_oversize_raw"}, &out)
}

func wrapSSRFBlocked(detail string) error {
	cleaned := strings.TrimSpace(detail)
	for {
		trimmed := cleaned
		for _, prefix := range []string{
			netutil.ErrBlocked.Error() + ":",
			"ssrfnet: target address not allowed:",
			"fetch blocked:",
		} {
			if strings.HasPrefix(trimmed, prefix) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			}
		}
		if trimmed == cleaned {
			break
		}
		cleaned = trimmed
	}
	if cleaned == "" {
		return netutil.ErrBlocked
	}
	return fmt.Errorf("%w: %s", netutil.ErrBlocked, cleaned)
}

func applyStateDelta(src *legado.BookSource, delta legado.SourceState) {
	if src == nil {
		return
	}
	if len(delta.Cookies) > 0 || len(delta.DeletedCookies) > 0 {
		if src.Cookies == nil {
			src.Cookies = map[string]string{}
		}
		for _, k := range delta.DeletedCookies {
			delete(src.Cookies, k)
		}
		for k, v := range delta.Cookies {
			src.Cookies[k] = v
		}
	}
	if len(delta.Variables) > 0 || len(delta.DeletedVariables) > 0 {
		if src.Variables == nil {
			src.Variables = map[string]string{}
		}
		for _, k := range delta.DeletedVariables {
			delete(src.Variables, k)
		}
		for k, v := range delta.Variables {
			src.Variables[k] = v
		}
	}
}

// ProbeDomain performs a lightweight SSRF-guarded domain reachability probe inside the worker.
func (s *Supervisor) ProbeDomain(ctx context.Context, rawURL string, trusted bool) (ProbeDomainResult, error) {
	var out ProbeDomainResult
	_, err := s.call(ctx, rpcRequest{Method: "probe_domain", URL: rawURL, Trusted: trusted}, &out)
	return out, err
}

func (s *Supervisor) FetchCover(ctx context.Context, src *legado.BookSource, coverURL string) (legado.CoverResult, error) {
	var out legado.CoverResult
	_, err := s.call(ctx, rpcRequest{Method: "fetch_cover", Source: src, URL: coverURL}, &out)
	return out, err
}

func (s *Supervisor) EvalJS(ctx context.Context, jsCode string) (string, int, error) {
	var out string
	pid, err := s.call(ctx, rpcRequest{Method: "eval_js", JSCode: jsCode}, &out)
	return out, pid, err
}
