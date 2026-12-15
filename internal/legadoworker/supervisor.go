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
	"net"
	"os"
	"os/exec"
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
	ExtraEnv       []string
	TrustedHosts   []string
	MemLimitMiB    int           // soft GOMEMLIMIT inside worker (default 384)
	HardRSSMiB     int           // hard parent RSS watchdog kill ceiling (default 512)
	MaxConcurrency int           // in-flight RPC ceiling inside worker (clamped 16..64, default 32)
	PollInterval   time.Duration // RSS watchdog poll cadence (default 50ms)
	OnStateChange  func(ctx context.Context, sourceID string, state legado.SourceState)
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
	workerWriteTimeout          = 5 * time.Second
	maxConsecutiveWriteTimeouts = 3
)

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

type workerProc struct {
	cmd                 *exec.Cmd
	pid                 int
	stdinMu             sync.Mutex
	stdin               io.WriteCloser
	pendingMu           sync.Mutex
	pending             map[string]chan workerResult
	killedByRSS         atomic.Bool
	closed              bool
	stopWatch           chan struct{}
	done                chan struct{}
	writeTimeoutStreak  atomic.Int32
	leakedInflightSlots atomic.Int32
}

func (p *workerProc) writeLine(payload []byte, timeout time.Duration) error {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if p.stdin == nil {
		return ErrWorkerCrashed
	}
	if timeout <= 0 {
		timeout = workerWriteTimeout
	}
	if dl, ok := p.stdin.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = dl.SetWriteDeadline(time.Time{}) }()
	}
	_, err := p.stdin.Write(payload)
	return err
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

func (p *workerProc) register(id string) (chan workerResult, bool) {
	ch := make(chan workerResult, 1)
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	if p.closed {
		return nil, false
	}
	p.pending[id] = ch
	return ch, true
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

func (p *workerProc) kill() {
	p.stdinMu.Lock()
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	p.stdinMu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(syscall.SIGKILL)
	}
}

// Supervisor owns a respawnable, concurrently multiplexed legado-worker child process
// and enforces a persistent 50ms /proc/<pid>/statm RSS SIGKILL watchdog.
// Individual request timeouts cancel ONLY that request inside the worker (via cancel RPC)
// instead of killing the entire worker process.
type Supervisor struct {
	opts Options

	mu     sync.Mutex
	proc   *workerProc
	reqSeq atomic.Uint64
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
	return &Supervisor{opts: opts}
}

// MaxConcurrency reports the configured worker RPC concurrency ceiling.
func (s *Supervisor) MaxConcurrency() int {
	if s == nil || s.opts.MaxConcurrency <= 0 {
		return defaultMaxWorkerConcurrency
	}
	return s.opts.MaxConcurrency
}

// Close terminates the child worker if running and waits for its goroutines to exit.
func (s *Supervisor) Close() {
	s.mu.Lock()
	p := s.proc
	s.proc = nil
	s.mu.Unlock()
	if p != nil {
		p.kill()
		<-p.done
	}
}

func (s *Supervisor) activeProc() (*workerProc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc != nil && !s.proc.isClosed() {
		return s.proc, nil
	}
	p, err := s.spawnLocked()
	if err != nil {
		return nil, err
	}
	s.proc = p
	return p, nil
}

func (p *workerProc) isClosed() bool {
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	return p.closed
}

func (s *Supervisor) clearProc(p *workerProc) {
	s.mu.Lock()
	if s.proc == p {
		s.proc = nil
	}
	s.mu.Unlock()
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
	env := os.Environ()
	env = setEnv(env, "BOOKROOM_LEGADO_MEM_LIMIT_MIB", strconv.Itoa(s.opts.MemLimitMiB))
	env = setEnv(env, "BOOKROOM_LEGADO_MAX_CONCURRENCY", strconv.Itoa(s.opts.MaxConcurrency))
	env = setEnv(env, "BOOKROOM_TRUSTED_SOURCE_HOSTS", strings.Join(s.opts.TrustedHosts, ","))
	env = append(env, s.opts.ExtraEnv...)
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("1000\n"), 0o644)

	p := &workerProc{
		cmd:       cmd,
		pid:       pid,
		stdin:     stdin,
		pending:   make(map[string]chan workerResult),
		stopWatch: make(chan struct{}),
		done:      make(chan struct{}),
	}

	// Persistent 50ms /proc/<pid>/statm RSS watchdog for this worker instance.
	hardRSSBytes := int64(s.opts.HardRSSMiB) << 20
	go func() {
		ticker := time.NewTicker(s.opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-p.stopWatch:
				return
			case <-ticker.C:
				if rss, ok := readProcRSSBytes(pid); ok && rss > hardRSSBytes {
					p.killedByRSS.Store(true)
					p.kill()
					return
				}
			}
		}
	}()

	// Dedicated reader loop demultiplexing NDJSON responses to waiting callers by ID.
	go func() {
		defer close(p.done)
		defer close(p.stopWatch)
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 64<<10), 32<<20)
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				continue
			}
			var resp rpcResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				p.kill()
				break
			}
			p.deliver(resp)
		}
		scErr := sc.Err()
		if scErr != nil {
			// Explicitly kill worker on scanner frame error (e.g. bufio.ErrTooLong >32MiB)
			// so cmd.Wait never hangs and all in-flight callers fail immediately.
			p.kill()
		}
		_ = cmd.Wait()
		s.clearProc(p)
		if p.killedByRSS.Load() {
			p.failAll(fmt.Errorf("%w: exceeded %d MiB hard RSS cap", ErrWorkerKilledOOM, s.opts.HardRSSMiB))
		} else if scErr != nil {
			p.failAll(fmt.Errorf("%w: stdout frame error: %v", ErrWorkerCrashed, scErr))
		} else {
			p.failAll(ErrWorkerCrashed)
		}
	}()

	return p, nil
}

func (s *Supervisor) call(ctx context.Context, req rpcRequest, out any) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p, err := s.activeProc()
	if err != nil {
		return 0, err
	}

	req.ID = strconv.FormatUint(s.reqSeq.Add(1), 10)
	payload, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	payload = append(payload, '\n')

	respCh, ok := p.register(req.ID)
	if !ok {
		// Worker exited right between activeProc and register; respawn once cleanly.
		p, err = s.activeProc()
		if err != nil {
			return 0, err
		}
		respCh, ok = p.register(req.ID)
		if !ok {
			return p.pid, ErrWorkerCrashed
		}
	}

	if err := p.writeLine(payload, 0); err != nil {
		p.unregister(req.ID)
		if isWriteTimeout(err) {
			p.writeTimeoutStreak.Add(1)
			p.leakedInflightSlots.Add(1)
			if p.writeTimeoutStreak.Load() >= maxConsecutiveWriteTimeouts || p.leakedInflightSlots.Load() >= int32(max(1, s.MaxConcurrency()/2)) {
				p.kill()
			}
		} else {
			p.kill()
		}
		return p.pid, fmt.Errorf("%w: write: %v", ErrWorkerCrashed, err)
	}
	p.writeTimeoutStreak.Store(0)

	select {
	case <-ctx.Done():
		p.unregister(req.ID)
		// Send targeted cancel RPC so ONLY this request aborts inside the worker;
		// sibling concurrent requests keep running undisturbed and worker stays alive!
		cancelLine, _ := json.Marshal(rpcRequest{ID: "cancel-" + req.ID, Method: "cancel", CancelID: req.ID})
		_ = p.writeLine(append(cancelLine, '\n'), time.Second)
		return p.pid, ctx.Err()
	case res := <-respCh:
		if res.err != nil {
			return p.pid, res.err
		}
		resp := res.resp
		if resp.State != nil && req.Source != nil {
			applyStateDelta(req.Source, *resp.State)
			if s.opts.OnStateChange != nil && req.Source.SourceID != "" && !skipStateChange(ctx) {
				s.opts.OnStateChange(ctx, req.Source.SourceID, *resp.State)
			}
		}
		if resp.Error != "" {
			if resp.Problem != nil {
				return resp.WorkerPID, resp.Problem
			}
			switch resp.ErrorCode {
			case "unsupported_browser_capability":
				return resp.WorkerPID, fmt.Errorf("%w: %s", legado.ErrUnsupportedBrowser, resp.Error)
			case "ssrf_blocked":
				return resp.WorkerPID, fmt.Errorf("%w: %s", netutil.ErrBlocked, resp.Error)
			case "canceled":
				return resp.WorkerPID, context.Canceled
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

func sourceState(src *legado.BookSource) legado.SourceState {
	if src == nil {
		return legado.SourceState{}
	}
	return legado.SourceState{Cookies: src.Cookies, Variables: src.Variables}
}

func (s *Supervisor) ExploreKinds(ctx context.Context, src *legado.BookSource) ([]legado.ExploreKind, error) {
	var out []legado.ExploreKind
	_, err := s.call(ctx, rpcRequest{Method: "explore_kinds", Source: src, State: sourceState(src)}, &out)
	return out, err
}

func (s *Supervisor) Search(ctx context.Context, src *legado.BookSource, query string, page int) ([]legado.SearchBook, error) {
	var out []legado.SearchBook
	_, err := s.call(ctx, rpcRequest{Method: "search", Source: src, State: sourceState(src), Query: query, Page: page}, &out)
	return out, err
}

func (s *Supervisor) Explore(ctx context.Context, src *legado.BookSource, exploreURL string, page int) ([]legado.SearchBook, error) {
	var out []legado.SearchBook
	_, err := s.call(ctx, rpcRequest{Method: "explore", Source: src, State: sourceState(src), URL: exploreURL, Page: page}, &out)
	return out, err
}

func (s *Supervisor) BookInfo(ctx context.Context, src *legado.BookSource, bookURL string) (legado.BookInfo, error) {
	var out legado.BookInfo
	_, err := s.call(ctx, rpcRequest{Method: "book_info", Source: src, State: sourceState(src), URL: bookURL}, &out)
	return out, err
}

func (s *Supervisor) Toc(ctx context.Context, src *legado.BookSource, tocURL string, bookOpt ...*legado.BookInfo) ([]legado.Chapter, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out []legado.Chapter
	_, err := s.call(ctx, rpcRequest{Method: "toc", Source: src, State: sourceState(src), URL: tocURL, Book: book}, &out)
	return out, err
}

func (s *Supervisor) Chapter(ctx context.Context, src *legado.BookSource, chapterURL, nextChapterURL string, bookOpt ...*legado.BookInfo) (string, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out string
	_, err := s.call(ctx, rpcRequest{Method: "chapter", Source: src, State: sourceState(src), URL: chapterURL, NextChapterURL: nextChapterURL, Book: book}, &out)
	return out, err
}

func (s *Supervisor) ChapterBatch(ctx context.Context, src *legado.BookSource, bookURL string, chapters []legado.Chapter, bookOpt ...*legado.BookInfo) (map[string]string, error) {
	var book *legado.BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	var out map[string]string
	_, err := s.call(ctx, rpcRequest{Method: "chapter_batch", Source: src, State: sourceState(src), URL: bookURL, Chapters: chapters, Book: book}, &out)
	return out, err
}

func (s *Supervisor) LoginUI(ctx context.Context, src *legado.BookSource) (legado.LoginUIResult, error) {
	var out legado.LoginUIResult
	_, err := s.call(ctx, rpcRequest{Method: "login_ui", Source: src, State: sourceState(src)}, &out)
	return out, err
}

func (s *Supervisor) RunLoginAction(ctx context.Context, src *legado.BookSource, infoMap map[string]string, actionJS string) (legado.LoginActionResult, error) {
	var out legado.LoginActionResult
	_, err := s.call(ctx, rpcRequest{Method: "login_action", Source: src, State: sourceState(src), InfoMap: infoMap, JSCode: actionJS}, &out)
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
	_, err := s.call(ctx, rpcRequest{Method: "fetch_cover", Source: src, State: sourceState(src), URL: coverURL}, &out)
	return out, err
}

func (s *Supervisor) EvalJS(ctx context.Context, jsCode string) (string, int, error) {
	var out string
	pid, err := s.call(ctx, rpcRequest{Method: "eval_js", JSCode: jsCode}, &out)
	return out, pid, err
}
