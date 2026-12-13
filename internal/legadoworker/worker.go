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
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"bookroom/internal/legado"
	legadodomain "bookroom/internal/legado/domain"
	"bookroom/internal/netutil"
)

const (
	defaultMaxWorkerConcurrency = 32
	minWorkerConcurrency        = 16
	maxWorkerConcurrency        = 64
	maxRPCFrameBytes            = 24 << 20 // strictly below supervisor's 32 MiB scanner buffer
)

// clampWorkerConcurrency normalizes BOOKROOM_LEGADO_MAX_CONCURRENCY into [16, 64], defaulting to 32.
func clampWorkerConcurrency(n int) int {
	switch {
	case n <= 0:
		return defaultMaxWorkerConcurrency
	case n < minWorkerConcurrency:
		return minWorkerConcurrency
	case n > maxWorkerConcurrency:
		return maxWorkerConcurrency
	default:
		return n
	}
}

// RunWorker executes the multiplexed stdio NDJSON JSON-RPC worker loop invoked by
// `bookroom legado-worker`. Incoming requests run concurrently (up to maxConcurrency,
// clamped 16..64) with per-request context cancellation via `method: "cancel"` so one
// slow source never stalls or kills sibling requests.
func RunWorker(ctx context.Context, trustedHosts []string, memLimitMiB, maxConcurrency int) error {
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
	sendResp := func(resp rpcResponse) {
		data, err := json.Marshal(resp)
		if err != nil {
			data, _ = json.Marshal(rpcResponse{
				ID:        resp.ID,
				Error:     "worker marshal error: " + err.Error(),
				ErrorCode: "worker_error",
				WorkerPID: pid,
			})
		} else if len(data) > maxRPCFrameBytes {
			data, _ = json.Marshal(rpcResponse{
				ID:        resp.ID,
				Error:     fmt.Sprintf("worker response size %d exceeds %d byte frame limit", len(data), maxRPCFrameBytes),
				ErrorCode: "response_too_large",
				WorkerPID: pid,
			})
		}
		data = append(data, '\n')
		writeMu.Lock()
		_, _ = os.Stdout.Write(data)
		writeMu.Unlock()
	}

	var cancelMu sync.Mutex
	inFlight := make(map[string]context.CancelFunc)
	sem := make(chan struct{}, clampWorkerConcurrency(maxConcurrency))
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
			if r.Source != nil {
				if delta := computeStateDelta(beforeCookies, beforeVars, r.Source); delta != nil {
					resp.State = delta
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
			var fetched legado.RuleSubFetchResult
			fetched, err = eng.FetchRuleSubWithMeta(ctx, *req.RuleSub)
			if err == nil {
				if fetched.NotModified {
					res = ruleSubRPCResult{ETag: fetched.ETag, NotModified: true}
				} else {
					var buf bytes.Buffer
					gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
					if _, werr := gz.Write(fetched.Raw); werr != nil {
						_ = gz.Close()
						err = werr
					} else if cerr := gz.Close(); cerr != nil {
						err = cerr
					} else {
						res = ruleSubRPCResult{
							GzipBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
							ETag:       fetched.ETag,
						}
					}
				}
			}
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
	case "_test_oversize_resp":
		if os.Getenv("BOOKROOM_TEST_WORKER") == "1" {
			res = strings.Repeat("X", maxRPCFrameBytes+1024)
		} else {
			resp.Error = "unknown method " + req.Method
			resp.ErrorCode = "bad_request"
			return resp
		}
	case "_test_oversize_raw":
		if os.Getenv("BOOKROOM_TEST_WORKER") == "1" {
			// Intentionally bypass sendResp size guard to prove supervisor kills & respawns
			// instead of hanging when a corrupted/oversized stdout frame exceeds 32 MiB.
			chunk := []byte(strings.Repeat("Z", 1<<20))
			for i := 0; i < 33; i++ {
				_, _ = os.Stdout.Write(chunk)
			}
			_, _ = os.Stdout.Write([]byte("\n"))
			select {}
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
		case errors.Is(err, context.Canceled):
			resp.ErrorCode = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			resp.Problem = &legado.UpstreamProblem{Status: 504, Code: "timeout", Detail: "upstream request timed out"}
			resp.ErrorCode = "timeout"
		default:
			if ae := legadodomain.ClassifyAppError(err); ae != nil && ae.Code != "" {
				resp.Problem = &legado.UpstreamProblem{
					Status:      ae.Status,
					Code:        string(ae.Code),
					Detail:      boundedWorkerDetail(ae.Detail, 2048),
					Remediation: ae.Remediation,
				}
				resp.ErrorCode = string(ae.Code)
			} else {
				resp.ErrorCode = "worker_error"
			}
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

// boundedWorkerDetail truncates detail on a UTF-8 boundary so RPC frames stay valid JSON strings.
func boundedWorkerDetail(detail string, maxBytes int) string {
	if maxBytes <= 0 || len(detail) <= maxBytes {
		return detail
	}
	cut := maxBytes
	for cut > 0 && (detail[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(detail[:cut]) + "…"
}

// ParseWorkerEnv parses BOOKROOM_TRUSTED_SOURCE_HOSTS, BOOKROOM_LEGADO_MEM_LIMIT_MIB and
// BOOKROOM_LEGADO_MAX_CONCURRENCY for the `legado-worker` child process.
func ParseWorkerEnv() (trustedHosts []string, memLimitMiB, maxConcurrency int) {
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
	maxConcurrency = defaultMaxWorkerConcurrency
	if raw := strings.TrimSpace(os.Getenv("BOOKROOM_LEGADO_MAX_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			maxConcurrency = n
		}
	}
	return trustedHosts, memLimitMiB, maxConcurrency
}

func computeStateDelta(beforeCookies, beforeVars map[string]string, src *legado.BookSource) *legado.SourceState {
	if src == nil {
		return nil
	}
	var delta legado.SourceState
	changed := false

	// Always emit cookie deltas when src.Cookies changed: HTTP Set-Cookie absorption is gated on
	// enabledCookieJar in sourceFetcher.Fetch, while explicit JS cookie.setCookie/replaceCookie/
	// removeCookie calls persist regardless of enabledCookieJar (matching upstream Legado CookieStore).
	for k, v := range src.Cookies {
		if prev, ok := beforeCookies[k]; !ok || prev != v {
			if delta.Cookies == nil {
				delta.Cookies = map[string]string{}
			}
			delta.Cookies[k] = v
			changed = true
		}
	}
	for k := range beforeCookies {
		if _, ok := src.Cookies[k]; !ok {
			delta.DeletedCookies = append(delta.DeletedCookies, k)
			changed = true
		}
	}

	for k, v := range src.Variables {
		if prev, ok := beforeVars[k]; !ok || prev != v {
			if delta.Variables == nil {
				delta.Variables = map[string]string{}
			}
			delta.Variables[k] = v
			changed = true
		}
	}
	for k := range beforeVars {
		if _, ok := src.Variables[k]; !ok {
			delta.DeletedVariables = append(delta.DeletedVariables, k)
			changed = true
		}
	}

	if !changed {
		return nil
	}
	return &delta
}
