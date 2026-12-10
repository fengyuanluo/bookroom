package legadoworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

const maxWorkerConcurrency = 16

// RunWorker executes the multiplexed stdio NDJSON JSON-RPC worker loop invoked by
// `bookroom legado-worker`. Incoming requests run concurrently (up to maxWorkerConcurrency)
// with per-request context cancellation via `method: "cancel"` so one slow source never
// stalls or kills sibling requests.
func RunWorker(ctx context.Context, trustedHosts []string, memLimitMiB int) error {
	if memLimitMiB <= 0 {
		memLimitMiB = 384
	}
	debug.SetMemoryLimit(int64(memLimitMiB) << 20)
	debug.SetGCPercent(50)
	// Ensure kernel OOM-killer always targets the worker before main bookroom process.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000\n"), 0o644)

	eng := legado.NewEngine(trustedHosts)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	pid := os.Getpid()

	var writeMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	sendResp := func(resp rpcResponse) {
		writeMu.Lock()
		_ = enc.Encode(resp)
		writeMu.Unlock()
	}

	var cancelMu sync.Mutex
	inFlight := make(map[string]context.CancelFunc)
	sem := make(chan struct{}, maxWorkerConcurrency)
	var wg sync.WaitGroup

	defer func() {
		cancelMu.Lock()
		for _, fn := range inFlight {
			fn()
		}
		cancelMu.Unlock()
		wg.Wait()
	}()

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			sendResp(rpcResponse{Error: "invalid rpc json: " + err.Error(), ErrorCode: "bad_request", WorkerPID: pid})
			continue
		}
		if req.Method == "cancel" {
			targetID := req.CancelID
			if targetID == "" {
				targetID = req.ID
			}
			cancelMu.Lock()
			if fn, ok := inFlight[targetID]; ok {
				fn()
			}
			cancelMu.Unlock()
			continue
		}

		reqCtx, reqCancel := context.WithCancel(ctx)
		cancelMu.Lock()
		inFlight[req.ID] = reqCancel
		cancelMu.Unlock()

		wg.Add(1)
		go func(r rpcRequest, rctx context.Context, rcancel context.CancelFunc) {
			defer wg.Done()
			defer func() {
				rcancel()
				cancelMu.Lock()
				delete(inFlight, r.ID)
				cancelMu.Unlock()
			}()
			defer func() {
				if rec := recover(); rec != nil {
					sendResp(rpcResponse{
						ID:        r.ID,
						Error:     fmt.Sprintf("legado worker request panic: %v", rec),
						ErrorCode: "worker_panic",
						WorkerPID: pid,
					})
				}
			}()

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-rctx.Done():
				sendResp(rpcResponse{ID: r.ID, Error: rctx.Err().Error(), ErrorCode: "canceled", WorkerPID: pid})
				return
			}

			var beforeCookies, beforeVars map[string]string
			if r.Source != nil {
				r.Source.Cookies = maps.Clone(r.State.Cookies)
				r.Source.Variables = maps.Clone(r.State.Variables)
				beforeCookies = maps.Clone(r.State.Cookies)
				beforeVars = maps.Clone(r.State.Variables)
			}
			resp := handleRPC(rctx, eng, r, pid)
			if r.Source != nil && (!maps.Equal(beforeCookies, r.Source.Cookies) || !maps.Equal(beforeVars, r.Source.Variables)) {
				resp.State = &legado.SourceState{
					Cookies:   r.Source.Cookies,
					Variables: r.Source.Variables,
				}
			}
			sendResp(resp)
		}(req, reqCtx, reqCancel)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func handleRPC(ctx context.Context, eng *legado.Engine, req rpcRequest, pid int) rpcResponse {
	resp := rpcResponse{ID: req.ID, WorkerPID: pid}
	var (
		res any
		err error
	)
	switch req.Method {
	case "ping":
		res = map[string]any{"ok": true, "pid": pid}
	case "explore_kinds":
		res, err = eng.ExploreKinds(ctx, req.Source)
	case "search":
		res, err = eng.Search(ctx, req.Source, req.Query, req.Page)
	case "explore":
		res, err = eng.Explore(ctx, req.Source, req.URL, req.Page)
	case "book_info":
		res, err = eng.BookInfo(ctx, req.Source, req.URL)
	case "toc":
		res, err = eng.Toc(ctx, req.Source, req.URL, req.Book)
	case "chapter":
		res, err = eng.Chapter(ctx, req.Source, req.URL, req.NextChapterURL, req.Book)
	case "chapter_batch":
		res, err = eng.ChapterBatch(ctx, req.Source, req.URL, req.Chapters, req.Book)
	case "login_ui":
		res, err = eng.LoginUI(ctx, req.Source)
	case "login_action":
		res, err = eng.RunLoginAction(ctx, req.Source, req.InfoMap, req.JSCode)
	case "fetch_rule_sub":
		if req.RuleSub == nil {
			err = errors.New("ruleSub is required")
		} else {
			var raw []byte
			raw, err = eng.FetchRuleSub(ctx, *req.RuleSub)
			res = string(raw)
		}
	case "eval_rule_sub_js":
		if req.RuleSub == nil {
			err = errors.New("ruleSub is required")
		} else {
			res, err = eng.EvalRuleSubJS(ctx, *req.RuleSub, req.RawBody)
		}
	case "fetch_cover":
		res, err = eng.FetchCover(ctx, req.Source, req.URL)
	case "eval_js":
		res, err = eng.EvalJS(ctx, req.JSCode)
	case "_test_panic":
		if os.Getenv("BOOKROOM_TEST_WORKER") == "1" {
			panic("simulated worker handler panic")
		}
		resp.Error = "unknown method " + req.Method
		resp.ErrorCode = "bad_request"
		return resp
	default:
		resp.Error = "unknown method " + req.Method
		resp.ErrorCode = "bad_request"
		return resp
	}
	if err != nil {
		resp.Error = err.Error()
		var prob *legado.UpstreamProblem
		switch {
		case errors.As(err, &prob):
			resp.Problem = prob
			resp.ErrorCode = prob.Code
		case errors.Is(err, legado.ErrUnsupportedBrowser):
			resp.ErrorCode = "unsupported_browser_capability"
		case netutil.IsBlocked(err):
			resp.ErrorCode = "ssrf_blocked"
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			resp.ErrorCode = "canceled"
		default:
			resp.ErrorCode = "worker_error"
		}
		return resp
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		resp.Error = merr.Error()
		resp.ErrorCode = "marshal_error"
		return resp
	}
	resp.Result = raw
	return resp
}

// ParseWorkerEnv parses BOOKROOM_TRUSTED_SOURCE_HOSTS and BOOKROOM_LEGADO_MEM_LIMIT_MIB.
func ParseWorkerEnv() (trustedHosts []string, memLimitMiB int) {
	if raw := strings.TrimSpace(os.Getenv("BOOKROOM_TRUSTED_SOURCE_HOSTS")); raw != "" {
		for _, h := range strings.Split(raw, ",") {
			if t := strings.TrimSpace(h); t != "" {
				trustedHosts = append(trustedHosts, t)
			}
		}
	}
	memLimitMiB = 384
	if raw := strings.TrimSpace(os.Getenv("BOOKROOM_LEGADO_MEM_LIMIT_MIB")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 64 {
			memLimitMiB = n
		}
	}
	return trustedHosts, memLimitMiB
}
