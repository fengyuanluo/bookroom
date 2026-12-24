package legadoworker

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/legado"
	legadodomain "bookroom/internal/legado/domain"
	"bookroom/internal/netutil"
)

const (
	defaultMaxWorkerConcurrency = 32
	minWorkerConcurrency        = 16
	maxWorkerConcurrency        = 64
	maxRPCFrameBytes            = 24 << 20 // strictly below supervisor's scanner buffer
	priorityQueueCap            = 16       // ping/probe lane, matches parent priority admission
	workerWriteTimeoutOut       = 15 * time.Second
	workerSourceCacheCap        = 256
)

func sourceStructDigest(src *legado.BookSource) string {
	if src == nil {
		return ""
	}
	cp := *src
	cp.Cookies = nil
	cp.Variables = nil
	b, _ := json.Marshal(&cp)
	sum := sha256.Sum256(b)
	return src.SourceID + ":" + hex.EncodeToString(sum[:12])
}

type workerSourceCache struct {
	mu    sync.Mutex
	cap   int
	order *list.List
	items map[string]*list.Element
}

type cachedWorkerSource struct {
	key string
	src *legado.BookSource
}

func newWorkerSourceCache(capacity int) *workerSourceCache {
	if capacity <= 0 {
		capacity = workerSourceCacheCap
	}
	return &workerSourceCache{
		cap:   capacity,
		order: list.New(),
		items: make(map[string]*list.Element, capacity),
	}
}

func cloneSourceTemplate(src *legado.BookSource) *legado.BookSource {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Cookies = nil
	cp.Variables = nil
	cp.HomepageModules = slices.Clone(src.HomepageModules)
	return &cp
}

func (c *workerSourceCache) Put(key string, src *legado.BookSource) {
	if c == nil || key == "" || src == nil {
		return
	}
	clean := cloneSourceTemplate(src)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*cachedWorkerSource).src = clean
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&cachedWorkerSource{key: key, src: clean})
	c.items[key] = el
	for c.order.Len() > c.cap {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*cachedWorkerSource).key)
	}
}

func (c *workerSourceCache) Get(key string) *legado.BookSource {
	if c == nil || key == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(el)
	return cloneSourceTemplate(el.Value.(*cachedWorkerSource).src)
}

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

// workerJob is one queued or running RPC. queued is guarded by jobQueue.mu.
type workerJob struct {
	req      rpcRequest
	ctx      context.Context
	cancel   context.CancelFunc
	priority bool
	queued   bool
}

// jobQueue is the worker's bounded two-lane queue (F-06): ping/probe jump the
// normal lane, a full lane rejects immediately with worker_busy, and cancelling
// a still-queued job removes it so it never occupies a slot. Deadlines were
// fixed at receipt (queueing counts), so expired jobs are dropped at pop time.
type jobQueue struct {
	mu          sync.Mutex
	cond        *sync.Cond
	normal      []*workerJob
	priority    []*workerJob
	normalCap   int
	priorityCap int
	inFlight    map[string]*workerJob
	closed      bool
}

func newJobQueue(normalCap, priorityCap int) *jobQueue {
	q := &jobQueue{
		normalCap:   normalCap,
		priorityCap: priorityCap,
		inFlight:    make(map[string]*workerJob),
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push enqueues a normal job or reports busy when the lane is full / closed.
func (q *jobQueue) push(job *workerJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.normal) >= q.normalCap {
		return false
	}
	q.normal = append(q.normal, job)
	job.queued = true
	q.inFlight[job.req.ID] = job
	q.cond.Signal()
	return true
}

// registerPriority tracks a priority job that runs on its own bounded
// goroutine instead of waiting for a pool executor: ping/probe must answer
// even when every executor is busy with long tasks (F-06).
func (q *jobQueue) registerPriority(job *workerJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.priority) >= q.priorityCap {
		return false
	}
	q.priority = append(q.priority, job)
	job.queued = false
	q.inFlight[job.req.ID] = job
	return true
}

// pop blocks until a normal job is available or the queue is closed/drained.
func (q *jobQueue) pop() (*workerJob, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.normal) == 0 {
		if q.closed {
			return nil, false
		}
		q.cond.Wait()
	}
	job := q.normal[0]
	copy(q.normal, q.normal[1:])
	q.normal[len(q.normal)-1] = nil
	q.normal = q.normal[:len(q.normal)-1]
	job.queued = false
	return job, true
}

// cancel removes a queued job (returning it so the caller can answer canceled)
// or cancels a running job's context. Unknown IDs are a no-op.
func (q *jobQueue) cancel(id string) (removed *workerJob) {
	q.mu.Lock()
	job, ok := q.inFlight[id]
	if !ok {
		q.mu.Unlock()
		return nil
	}
	if job.queued {
		for i, j := range q.normal {
			if j == job {
				copy(q.normal[i:], q.normal[i+1:])
				q.normal[len(q.normal)-1] = nil
				q.normal = q.normal[:len(q.normal)-1]
				break
			}
		}
		job.queued = false
		delete(q.inFlight, id)
		q.mu.Unlock()
		job.cancel()
		return job
	}
	q.mu.Unlock()
	job.cancel()
	return nil
}

func (q *jobQueue) finish(id string) {
	q.mu.Lock()
	delete(q.inFlight, id)
	for i, j := range q.priority {
		if j.req.ID == id {
			copy(q.priority[i:], q.priority[i+1:])
			q.priority[len(q.priority)-1] = nil
			q.priority = q.priority[:len(q.priority)-1]
			break
		}
	}
	q.mu.Unlock()
}

// close rejects new jobs, cancels everything in flight, and wakes all workers.
// Queued jobs are still popped so each caller gets a canceled reply.
func (q *jobQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	jobs := make([]*workerJob, 0, len(q.inFlight))
	for _, j := range q.inFlight {
		jobs = append(jobs, j)
	}
	q.cond.Broadcast()
	q.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
	}
}

// responseWriter is the single goroutine writing worker stdout (F-06): the
// stdin scanner loop never blocks on a congested stdout pipe, so cancel frames
// are always read. The queue is bounded by the maximum in-flight responses.
type responseWriter struct {
	ch       chan []byte
	stopCh   chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	err      error
}

func newResponseWriter(capacity int) *responseWriter {
	return &responseWriter{ch: make(chan []byte, capacity), stopCh: make(chan struct{}), done: make(chan struct{})}
}

// stop ends the writer after draining already-queued frames. The frame
// channel itself is never closed, so a late send can never panic.
func (w *responseWriter) stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
}

func (w *responseWriter) run(out io.Writer) {
	defer close(w.done)
	for {
		var frame []byte
		select {
		case frame = <-w.ch:
		case <-w.stopCh:
			// Drain queued frames, then exit.
			for {
				select {
				case frame = <-w.ch:
					if err := w.writeFrame(out, frame); err != nil {
						w.err = err
						return
					}
				default:
					return
				}
			}
		}
		if err := w.writeFrame(out, frame); err != nil {
			w.err = err
			return
		}
	}
}

func (w *responseWriter) writeFrame(out io.Writer, frame []byte) error {
	if dl, ok := out.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(workerWriteTimeoutOut))
	}
	_, err := writeAll(out, frame)
	if dl, ok := out.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Time{})
	}
	return err
}

// send queues a response, blocking only the calling worker goroutine (never the
// scanner). It gives up when the writer has died or ctx is done.
func (w *responseWriter) send(ctx context.Context, frame []byte) bool {
	select {
	case w.ch <- frame:
		return true
	case <-w.done:
		return false
	case <-ctx.Done():
		return false
	}
}

// trySend is for scanner-generated replies (busy/expired/bad_request): it never
// blocks, so cancel frames keep being read even when stdout is congested.
func (w *responseWriter) trySend(frame []byte) bool {
	select {
	case w.ch <- frame:
		return true
	default:
		return false
	}
}

// marshalResponseFrame builds one NDJSON response frame. The already-marshaled
// Result is spliced in raw instead of being re-scanned/re-compacted by a second
// envelope Marshal (F-06). Oversize results become a small error frame.
func marshalResponseFrame(resp rpcResponse, pid int) []byte {
	if len(resp.Result) > maxRPCFrameBytes {
		resp = rpcResponse{
			ID:        resp.ID,
			Error:     fmt.Sprintf("worker response size %d exceeds %d byte frame limit", len(resp.Result), maxRPCFrameBytes),
			ErrorCode: "response_too_large",
			WorkerPID: pid,
		}
	}
	result := resp.Result
	resp.Result = nil
	data, err := json.Marshal(resp)
	if err != nil {
		data, _ = json.Marshal(rpcResponse{
			ID:        resp.ID,
			Error:     "worker marshal error: " + err.Error(),
			ErrorCode: "worker_error",
			WorkerPID: pid,
		})
		return append(data, '\n')
	}
	if len(result) == 0 {
		if len(data)+1 > maxRPCFrameBytes {
			data, _ = json.Marshal(rpcResponse{
				ID:        resp.ID,
				Error:     fmt.Sprintf("worker response size %d exceeds %d byte frame limit", len(data), maxRPCFrameBytes),
				ErrorCode: "response_too_large",
				WorkerPID: pid,
			})
		}
		return append(data, '\n')
	}
	if len(data)+len(result)+16 > maxRPCFrameBytes {
		data, _ = json.Marshal(rpcResponse{
			ID:        resp.ID,
			Error:     fmt.Sprintf("worker response size %d exceeds %d byte frame limit", len(data)+len(result), maxRPCFrameBytes),
			ErrorCode: "response_too_large",
			WorkerPID: pid,
		})
		return append(data, '\n')
	}
	// data is a JSON object; splice ,"result":<raw> before the closing brace.
	frame := make([]byte, 0, len(data)+len(result)+16)
	frame = append(frame, data[:len(data)-1]...)
	frame = append(frame, `,"result":`...)
	frame = append(frame, result...)
	frame = append(frame, '}', '\n')
	return frame
}

// RunWorker executes the multiplexed stdio NDJSON JSON-RPC worker loop invoked by
// `bookroom legado-worker`. Incoming requests run on a bounded worker pool (maxConcurrency,
// clamped 16..64) fed by a bounded two-lane queue with per-request cancellation via `method: "cancel"`
// so one slow source never stalls or kills sibling requests and overload never piles up goroutines.
// Cancelling ctx wakes the loop even while it is idle-blocked on stdin (F-19).
func RunWorker(ctx context.Context, trustedHosts []string, memLimitMiB, maxConcurrency int) error {
	return runWorker(ctx, trustedHosts, memLimitMiB, maxConcurrency, os.Stdin, os.Stdout)
}

func runWorker(ctx context.Context, trustedHosts []string, memLimitMiB, maxConcurrency int, in io.Reader, out io.Writer) error {
	memLimitMiB = clampWorkerMemLimit(memLimitMiB)
	debug.SetMemoryLimit(int64(memLimitMiB) << 20)
	debug.SetGCPercent(50)
	applyWorkerRlimits()
	// Ensure kernel OOM-killer always targets the worker before main bookroom process.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000\n"), 0o644)

	eng := legado.NewEngine(trustedHosts)
	pid := os.Getpid()
	maxConc := clampWorkerConcurrency(maxConcurrency)
	legado.SetMaxConcurrentVMs(maxConc)
	srcCache := newWorkerSourceCache(workerSourceCacheCap)

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	writer := newResponseWriter(4*maxConc + 64)
	go writer.run(out)
	sendResp := func(sendCtx context.Context, resp rpcResponse) {
		if sendCtx == nil {
			sendCtx = runCtx
		}
		writer.send(sendCtx, marshalResponseFrame(resp, pid))
	}
	trySendResp := func(resp rpcResponse) bool {
		return writer.trySend(marshalResponseFrame(resp, pid))
	}

	// Normal lane holds every parent-admitted job (3*maxConc) so priority jobs
	// occupying executors cannot push admitted normal jobs into worker_busy.
	queue := newJobQueue(3*maxConc, priorityQueueCap)
	var workersWG sync.WaitGroup
	runJob := func(job *workerJob) {
		defer job.cancel()
		defer queue.finish(job.req.ID)
		defer func() {
			if rec := recover(); rec != nil {
				trySendResp(rpcResponse{
					ID:        job.req.ID,
					Error:     fmt.Sprintf("legado worker request panic: %v", rec),
					ErrorCode: "worker_panic",
					WorkerPID: pid,
				})
			}
		}()
		if job.ctx.Err() != nil {
			trySendResp(rpcResponse{ID: job.req.ID, Error: job.ctx.Err().Error(), ErrorCode: "canceled", WorkerPID: pid})
			return
		}
		r := job.req
		if r.Source != nil && r.SourceHash != "" {
			srcCache.Put(r.SourceHash, r.Source)
		} else if r.Source == nil && r.SourceHash != "" {
			cached := srcCache.Get(r.SourceHash)
			if cached == nil {
				sendResp(job.ctx, rpcResponse{
					ID:        job.req.ID,
					Error:     "source cache miss",
					ErrorCode: "source_cache_miss",
					WorkerPID: pid,
				})
				return
			}
			r.Source = cached
		}
		var beforeCookies, beforeVars map[string]string
		if r.Source != nil {
			r.Source.Cookies = maps.Clone(r.State.Cookies)
			r.Source.Variables = maps.Clone(r.State.Variables)
			beforeCookies = maps.Clone(r.State.Cookies)
			beforeVars = maps.Clone(r.State.Variables)
		}
		resp := handleRPC(job.ctx, eng, r, pid, trustedHosts, out)
		if r.Source != nil {
			if delta := computeStateDelta(beforeCookies, beforeVars, r.Source); delta != nil {
				resp.State = delta
			}
		}
		sendResp(job.ctx, resp)
	}
	for range maxConc {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			for {
				job, ok := queue.pop()
				if !ok {
					return
				}
				runJob(job)
			}
		}()
	}
	stopWorkers := func() {
		queue.close()
		done := make(chan struct{})
		go func() { workersWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// A job ignoring ctx must not hang shutdown forever (F-19);
			// this process is exiting anyway.
		}
		writer.stop()
		select {
		case <-writer.done:
		case <-time.After(time.Second):
		}
	}

	// Scanner runs in its own goroutine so ctx cancellation wakes an idle
	// worker blocked on stdin instead of relying on SIGKILL (F-19).
	type scanLine struct {
		text string
		err  error
		eof  bool
	}
	lineCh := make(chan scanLine, 1)
	go func() {
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 64<<10), maxRPCFrameBytes+(64<<10))
		for scanner.Scan() {
			lineCh <- scanLine{text: scanner.Text()}
		}
		lineCh <- scanLine{err: scanner.Err(), eof: true}
	}()

	for {
		select {
		case <-ctx.Done():
			runCancel()
			stopWorkers()
			return nil
		case <-writer.done:
			// Stdout is broken/desynchronized: exit so the parent respawns.
			runCancel()
			stopWorkers()
			if writer.err != nil {
				return fmt.Errorf("legado worker stdout: %w", writer.err)
			}
			return errors.New("legado worker stdout closed")
		case sl := <-lineCh:
			if sl.eof {
				// EOF or scanner error (incl. oversize frame): drain and exit.
				runCancel()
				stopWorkers()
				if sl.err != nil && !errors.Is(sl.err, io.EOF) {
					return sl.err
				}
				return nil
			}
			line := strings.TrimSpace(sl.text)
			if line == "" {
				continue
			}
			if len(line) > maxRPCFrameBytes {
				runCancel()
				stopWorkers()
				return fmt.Errorf("legado worker request frame %d bytes exceeds %d byte limit", len(line), maxRPCFrameBytes)
			}
			var req rpcRequest
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				if !trySendResp(rpcResponse{Error: "invalid rpc json: " + err.Error(), ErrorCode: "bad_request", WorkerPID: pid}) {
					runCancel()
					stopWorkers()
					return errors.New("legado worker response queue full")
				}
				continue
			}
			if req.Method == "cancel" {
				targetID := req.CancelID
				if targetID == "" {
					targetID = req.ID
				}
				if removed := queue.cancel(targetID); removed != nil {
					// Queued job removed: answer immediately, slot already freed.
					trySendResp(rpcResponse{ID: removed.req.ID, Error: context.Canceled.Error(), ErrorCode: "canceled", WorkerPID: pid})
				}
				continue
			}

			// Deadline fixed at receipt: parent deadline (queueing included)
			// capped by the method budget. Expired jobs never enqueue (F-06).
			deadline := time.Now().Add(methodTimeout(req.Method))
			if req.DeadlineUnixMs > 0 {
				if parentDeadline := time.UnixMilli(req.DeadlineUnixMs); parentDeadline.Before(deadline) {
					deadline = parentDeadline
				}
			}
			if !deadline.After(time.Now()) {
				trySendResp(rpcResponse{ID: req.ID, Error: context.DeadlineExceeded.Error(), ErrorCode: "timeout", WorkerPID: pid})
				continue
			}
			reqCtx, reqCancel := context.WithDeadline(runCtx, deadline)
			job := &workerJob{req: req, ctx: reqCtx, cancel: reqCancel, priority: isPriorityMethod(req.Method)}
			accepted := false
			if job.priority {
				accepted = queue.registerPriority(job)
				if accepted {
					workersWG.Add(1)
					go func() {
						defer workersWG.Done()
						runJob(job)
					}()
				}
			} else {
				accepted = queue.push(job)
			}
			if !accepted {
				reqCancel()
				if !trySendResp(rpcResponse{
					ID:        req.ID,
					Error:     "legado worker at capacity",
					ErrorCode: "worker_busy",
					WorkerPID: pid,
				}) {
					runCancel()
					stopWorkers()
					return errors.New("legado worker response queue full")
				}
			}
		}
	}
}

func handleRPC(ctx context.Context, eng *legado.Engine, req rpcRequest, pid int, trustedHosts []string, rawOut io.Writer) rpcResponse {
	resp := rpcResponse{ID: req.ID, WorkerPID: pid}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, methodTimeout(req.Method))
		defer cancel()
	}
	var (
		res any
		err error
	)
	switch req.Method {
	case "ping":
		res = map[string]any{"ok": true, "pid": pid}
	case "probe_domain":
		res = probeDomain(ctx, trustedHosts, req.URL, req.Trusted)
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
	case "audio_chapter":
		res, err = eng.AudioChapter(ctx, req.Source, req.URL, req.NextChapterURL, req.Book)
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
				_, _ = rawOut.Write(chunk)
			}
			_, _ = rawOut.Write([]byte("\n"))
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
		// Partial results (e.g. ChapterBatch) must survive the RPC boundary:
		// attach the result alongside the error (audit2 B2-04).
		if res != nil {
			if raw, merr := json.Marshal(res); merr == nil {
				resp.Result = raw
			}
		}
		resp.Error = boundedWorkerDetail(err.Error(), 4096)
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

func clampWorkerMemLimit(n int) int {
	switch {
	case n <= 0:
		return 384
	case n < 64:
		return 64
	case n > 4096:
		return 4096
	default:
		return n
	}
}

// probeDomain performs a lightweight SSRF-guarded reachability probe with HEAD and a
// GET Range: bytes=0-0 fallback. Response bodies are discarded immediately.
func probeDomain(ctx context.Context, trustedHosts []string, rawURL string, trusted bool) ProbeDomainResult {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ProbeDomainResult{Reachable: false, ErrorCode: "invalid_url"}
	}
	policy := netutil.Policy{DialTimeout: 3 * time.Second}
	if trusted && len(trustedHosts) > 0 {
		policy.AllowTrustedInternal = true
		policy.TrustedHosts = trustedHosts
	}
	guard, err := netutil.NewGuard(policy)
	if err != nil {
		return ProbeDomainResult{Reachable: false, ErrorCode: "blocked"}
	}
	if err := guard.ValidateURL(u); err != nil {
		if netutil.IsBlocked(err) {
			return ProbeDomainResult{Reachable: false, ErrorCode: "blocked"}
		}
		return ProbeDomainResult{Reachable: false, ErrorCode: "invalid_url"}
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client := guard.NewHTTPClient(3 * time.Second)

	req, err := http.NewRequestWithContext(pctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return ProbeDomainResult{Reachable: false, ErrorCode: "invalid_url"}
	}
	resp, err := client.Do(req)
	if err == nil && resp != nil && resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotImplemented {
		resp.Body.Close()
		return ProbeDomainResult{Reachable: true, Status: resp.StatusCode}
	}
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil && pctx.Err() != nil {
		return ProbeDomainResult{Reachable: false, ErrorCode: "timeout"}
	}
	getReq, gerr := http.NewRequestWithContext(pctx, http.MethodGet, u.String(), nil)
	if gerr != nil {
		return ProbeDomainResult{Reachable: false, ErrorCode: "invalid_url"}
	}
	getReq.Header.Set("Range", "bytes=0-0")
	getResp, gerr := client.Do(getReq)
	if gerr != nil {
		return ProbeDomainResult{Reachable: false, ErrorCode: classifyProbeError(pctx, gerr)}
	}
	if getResp != nil {
		status := getResp.StatusCode
		getResp.Body.Close()
		return ProbeDomainResult{Reachable: true, Status: status}
	}
	return ProbeDomainResult{Reachable: false, ErrorCode: "network"}
}

func classifyProbeError(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case netutil.IsBlocked(err):
		return "blocked"
	default:
		return "network"
	}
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
		if n, err := strconv.Atoi(raw); err == nil {
			memLimitMiB = n
		}
	}
	memLimitMiB = clampWorkerMemLimit(memLimitMiB)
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
