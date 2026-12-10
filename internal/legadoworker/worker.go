package legadoworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

// RunWorker executes the stdio NDJSON JSON-RPC worker loop invoked by `bookroom legado-worker`.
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
	enc := json.NewEncoder(os.Stdout)
	pid := os.Getpid()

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
			_ = enc.Encode(rpcResponse{Error: "invalid rpc json: " + err.Error(), ErrorCode: "bad_request", WorkerPID: pid})
			continue
		}
		if req.Source != nil {
			req.Source.Cookies = req.State.Cookies
			req.Source.Variables = req.State.Variables
		}
		resp := handleRPC(ctx, eng, req, pid)
		if err := enc.Encode(resp); err != nil {
			return err
		}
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
		res, err = eng.Toc(ctx, req.Source, req.URL)
	case "chapter":
		res, err = eng.Chapter(ctx, req.Source, req.URL, req.NextChapterURL)
	case "chapter_batch":
		res, err = eng.ChapterBatch(ctx, req.Source, req.URL, req.Chapters)
	case "login_ui":
		res, err = eng.LoginUI(ctx, req.Source)
	case "login_action":
		res, err = eng.RunLoginAction(ctx, req.Source, req.InfoMap, req.JSCode)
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
