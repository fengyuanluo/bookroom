// Package legadoworker isolates untrusted Legado Goja JS execution and source HTTP
// fetching inside a single-binary `bookroom legado-worker` child process protected by
// GOMEMLIMIT + a 50ms /proc/<pid>/statm RSS SIGKILL watchdog + oom_score_adj=1000.
// Requests are multiplexed concurrently by request ID with per-request cancellation so a
// single slow/timed-out book source never blocks or kills sibling requests.
package legadoworker

import (
	"encoding/json"
	"errors"
	"time"

	"bookroom/internal/legado"
)

var (
	ErrWorkerKilledOOM  = errors.New("legado-worker killed by RSS watchdog / OOM guard")
	ErrWorkerCrashed    = errors.New("legado-worker exited unexpectedly")
	ErrWorkerBusy       = errors.New("legado-worker at capacity")
	ErrWorkerClosed     = errors.New("legado-worker supervisor is closed")
	ErrRequestTooLarge  = errors.New("legado-worker request exceeds frame limit")
	ErrResponseTooLarge = errors.New("legado-worker response exceeds frame limit")
)

// methodTimeout is the hard per-RPC budget shared by parent and worker. The parent
// starts this clock before admission queueing and transmits the resulting deadline
// (DeadlineUnixMs) so queueing time counts against the budget on both sides.
func methodTimeout(method string) time.Duration {
	switch method {
	case "ping":
		return 10 * time.Second
	case "probe_domain":
		return 3 * time.Second
	case "fetch_rule_sub":
		return 60 * time.Second
	case "chapter_batch":
		return 300 * time.Second // align with engine chapterBatchBudget (F-32)
	default:
		return 120 * time.Second
	}
}

func isPriorityMethod(method string) bool {
	return method == "ping" || method == "probe_domain"
}

type rpcRequest struct {
	ID             string             `json:"id"`
	Method         string             `json:"method"`
	CancelID       string             `json:"cancelId,omitempty"`
	Source         *legado.BookSource `json:"source,omitempty"`
	SourceHash     string             `json:"sourceHash,omitempty"`
	State          legado.SourceState `json:"state,omitempty"`
	Book           *legado.BookInfo   `json:"book,omitempty"`
	Query          string             `json:"query,omitempty"`
	URL            string             `json:"url,omitempty"`
	NextChapterURL string             `json:"nextChapterUrl,omitempty"`
	Page           int                `json:"page,omitempty"`
	JSCode         string             `json:"jsCode,omitempty"`
	Chapters       []legado.Chapter   `json:"chapters,omitempty"`
	InfoMap        map[string]string  `json:"infoMap,omitempty"`
	RuleSub        *legado.RuleSub    `json:"ruleSub,omitempty"`
	Trusted        bool               `json:"trusted,omitempty"`
	// DeadlineUnixMs is the caller's absolute deadline (queueing included).
	// Zero means the worker applies methodTimeout from receipt.
	DeadlineUnixMs int64 `json:"deadlineUnixMs,omitempty"`
}

// ProbeDomainResult is the structured reply for the lightweight probe_domain RPC.
type ProbeDomainResult struct {
	Reachable bool   `json:"reachable"`
	Status    int    `json:"status,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
}

type rpcResponse struct {
	ID        string                  `json:"id"`
	Result    json.RawMessage         `json:"result,omitempty"`
	State     *legado.SourceState     `json:"state,omitempty"`
	Error     string                  `json:"error,omitempty"`
	ErrorCode string                  `json:"errorCode,omitempty"`
	Problem   *legado.UpstreamProblem `json:"problem,omitempty"`
	WorkerPID int                     `json:"workerPid,omitempty"`
}

// ruleSubRPCResult transports potentially large (>20 MiB) RuleSub payloads as gzip+base64
// so stdio JSON-RPC frames remain comfortably under maxRPCFrameBytes (24 MiB).
type ruleSubRPCResult struct {
	GzipBase64  string `json:"gzipBase64,omitempty"`
	ETag        string `json:"etag,omitempty"`
	NotModified bool   `json:"notModified,omitempty"`
}
