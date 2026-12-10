package legadoworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	BinaryPath   string   // defaults to os.Executable()
	Args         []string // defaults to ["legado-worker"]
	ExtraEnv     []string
	TrustedHosts []string
	MemLimitMiB  int           // soft GOMEMLIMIT inside worker (default 384)
	HardRSSMiB   int           // hard parent RSS watchdog kill ceiling (default 512)
	PollInterval time.Duration // RSS watchdog poll cadence (default 50ms)
}

// Supervisor owns a single respawnable legado-worker child process and enforces the
// 50ms /proc/<pid>/statm RSS SIGKILL watchdog whenever an RPC is in flight.
type Supervisor struct {
	opts Options

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	reqSeq atomic.Uint64
}

// NewSupervisor creates a Supervisor (child process is spawned lazily on first call).
func NewSupervisor(opts Options) *Supervisor {
	if opts.MemLimitMiB <= 0 {
		opts.MemLimitMiB = 384
	}
	if opts.HardRSSMiB <= 0 {
		opts.HardRSSMiB = 512
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 50 * time.Millisecond
	}
	if len(opts.Args) == 0 {
		opts.Args = []string{"legado-worker"}
	}
	return &Supervisor{opts: opts}
}

// Close terminates the child worker if running.
func (s *Supervisor) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
}

func (s *Supervisor) ensureStartedLocked() error {
	if s.cmd != nil && s.cmd.Process != nil {
		return nil
	}
	bin := s.opts.BinaryPath
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil {
			return fmt.Errorf("legadoworker: executable: %w", err)
		}
	}
	cmd := exec.Command(bin, s.opts.Args...)
	env := append(os.Environ(),
		fmt.Sprintf("BOOKROOM_LEGADO_MEM_LIMIT_MIB=%d", s.opts.MemLimitMiB),
		"BOOKROOM_TRUSTED_SOURCE_HOSTS="+strings.Join(s.opts.TrustedHosts, ","),
	)
	env = append(env, s.opts.ExtraEnv...)
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	// Best-effort oom_score_adj=1000 from parent as well.
	_ = os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), []byte("1000\n"), 0o644)

	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	s.cmd = cmd
	s.stdin = stdin
	s.stdout = sc
	return nil
}

func (s *Supervisor) killLocked() {
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGKILL)
		_ = s.cmd.Wait()
	}
	s.cmd = nil
	s.stdout = nil
}

func (s *Supervisor) call(ctx context.Context, req rpcRequest, out any) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureStartedLocked(); err != nil {
		return 0, err
	}
	req.ID = strconv.FormatUint(s.reqSeq.Add(1), 10)
	payload, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	payload = append(payload, '\n')

	pid := s.cmd.Process.Pid
	hardRSSBytes := int64(s.opts.HardRSSMiB) << 20
	var killedByRSS atomic.Bool
	var killedByCtx atomic.Bool

	doneCh := make(chan struct{})
	defer close(doneCh)

	// Start 50ms /proc/<pid>/statm RSS watchdog + context cancellation killer.
	go func() {
		ticker := time.NewTicker(s.opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-doneCh:
				return
			case <-ctx.Done():
				killedByCtx.Store(true)
				if s.cmd != nil && s.cmd.Process != nil {
					_ = s.cmd.Process.Signal(syscall.SIGKILL)
				}
				return
			case <-ticker.C:
				if rss, ok := readProcRSSBytes(pid); ok && rss > hardRSSBytes {
					killedByRSS.Store(true)
					if s.cmd != nil && s.cmd.Process != nil {
						_ = s.cmd.Process.Signal(syscall.SIGKILL)
					}
					return
				}
			}
		}
	}()

	if _, err := s.stdin.Write(payload); err != nil {
		s.killLocked()
		return pid, fmt.Errorf("%w: write: %v", ErrWorkerCrashed, err)
	}

	if !s.stdout.Scan() {
		s.killLocked()
		if killedByRSS.Load() {
			return pid, fmt.Errorf("%w: exceeded %d MiB hard RSS cap", ErrWorkerKilledOOM, s.opts.HardRSSMiB)
		}
		if killedByCtx.Load() {
			return pid, ctx.Err()
		}
		return pid, ErrWorkerCrashed
	}
	line := s.stdout.Bytes()
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		s.killLocked()
		return pid, fmt.Errorf("%w: bad json: %v", ErrWorkerCrashed, err)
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

func (s *Supervisor) Toc(ctx context.Context, src *legado.BookSource, tocURL string) ([]legado.Chapter, error) {
	var out []legado.Chapter
	_, err := s.call(ctx, rpcRequest{Method: "toc", Source: src, State: sourceState(src), URL: tocURL}, &out)
	return out, err
}

func (s *Supervisor) Chapter(ctx context.Context, src *legado.BookSource, chapterURL, nextChapterURL string) (string, error) {
	var out string
	_, err := s.call(ctx, rpcRequest{Method: "chapter", Source: src, State: sourceState(src), URL: chapterURL, NextChapterURL: nextChapterURL}, &out)
	return out, err
}

func (s *Supervisor) ChapterBatch(ctx context.Context, src *legado.BookSource, bookURL string, chapters []legado.Chapter) (map[string]string, error) {
	var out map[string]string
	_, err := s.call(ctx, rpcRequest{Method: "chapter_batch", Source: src, State: sourceState(src), URL: bookURL, Chapters: chapters}, &out)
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

func (s *Supervisor) EvalRuleSubJS(ctx context.Context, sub legado.RuleSub, rawBody string) (string, error) {
	var out string
	_, err := s.call(ctx, rpcRequest{Method: "eval_rule_sub_js", RuleSub: &sub, RawBody: rawBody}, &out)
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
