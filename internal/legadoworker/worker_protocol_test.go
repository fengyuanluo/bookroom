package legadoworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// F-27: only allowlisted parent env reaches the worker; secrets are stripped
// even when passed explicitly via ExtraEnv.
func TestBuildWorkerEnvWhitelistStripsSecrets(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin", "TZ=Asia/Shanghai", "HTTPS_PROXY=http://proxy:8080",
		"BOOKROOM_JWT_SECRET=jwt-value", "BOOKROOM_STORAGE_SECRET=storage-value",
		"BOOKROOM_ADMIN_PASSWORD=admin-value", "SOME_API_TOKEN=tok", "HOME=/data",
	}
	extra := []string{"BOOKROOM_TEST_WORKER=1", "BOOKROOM_JWT_SECRET=sneaky", "CUSTOM_FLAG=on"}
	env := buildWorkerEnv(parent, extra, 384, 32, []string{"example.com"}, "/tmp/worker-home")
	joined := strings.Join(env, "\n")
	require.Contains(t, joined, "PATH=/usr/bin")
	require.Contains(t, joined, "HTTPS_PROXY=http://proxy:8080")
	require.Contains(t, joined, "BOOKROOM_TEST_WORKER=1")
	require.Contains(t, joined, "BOOKROOM_LEGADO_MEM_LIMIT_MIB=384")
	require.Contains(t, joined, "BOOKROOM_TRUSTED_SOURCE_HOSTS=example.com")
	require.Contains(t, joined, "HOME=/tmp/worker-home")
	for _, secret := range []string{"jwt-value", "storage-value", "admin-value", "tok", "sneaky", "HOME=/data"} {
		require.NotContains(t, joined, secret)
	}
}

// F-06: admission is bounded; excess callers get ErrWorkerBusy immediately and
// waiters respect ctx cancellation.
func TestAdmissionBusyAndCtxCancel(t *testing.T) {
	closed := make(chan struct{})
	adm := newAdmission(1, closed)
	release, err := adm.acquire(context.Background())
	require.NoError(t, err)

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := adm.acquire(waiterCtx)
		waiterErr <- err
	}()
	// Wait until the waiter is actually queued.
	require.Eventually(t, func() bool {
		adm.mu.Lock()
		defer adm.mu.Unlock()
		return adm.waiting == 1
	}, time.Second, time.Millisecond)

	_, err = adm.acquire(context.Background())
	require.ErrorIs(t, err, ErrWorkerBusy)

	cancelWaiter()
	require.ErrorIs(t, <-waiterErr, context.Canceled)
	release()
	release() // idempotent
}

// F-05: a partial frame write terminates the proc and fails pending callers
// instead of leaving a corrupt stream for the next frame.
type partialWriter struct{ closed bool }

func (w *partialWriter) Write(p []byte) (int, error) { return len(p) / 2, errors.New("boom") }
func (w *partialWriter) Close() error                { w.closed = true; return nil }

func TestWriteFramePartialWriteTerminates(t *testing.T) {
	p := &workerProc{
		stdin:      &partialWriter{},
		pending:    map[string]chan workerResult{},
		pendingCap: 4,
		done:       make(chan struct{}),
	}
	respCh, ok := p.register("1")
	require.True(t, ok)
	w := &writeRequest{payload: []byte("{\"id\":\"1\"}\n"), done: make(chan error, 1)}
	require.False(t, p.writeFrame(w), "writer must exit after a partial write")
	require.Error(t, <-w.done)
	res := <-respCh
	require.ErrorIs(t, res.err, ErrWorkerCrashed)
	require.True(t, p.isClosed())
}

// F-05: cancel/priority frames overtake queued normal frames in the single
// writer goroutine; frames never interleave.
type gatedWriter struct {
	mu      sync.Mutex
	writes  []string
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered); <-w.gate })
	w.mu.Lock()
	w.writes = append(w.writes, string(p))
	w.mu.Unlock()
	return len(p), nil
}
func (w *gatedWriter) Close() error { return nil }

func TestWriterPriorityOvertakesQueuedNormal(t *testing.T) {
	gw := &gatedWriter{gate: make(chan struct{}), entered: make(chan struct{})}
	p := &workerProc{
		stdin:   gw,
		writeCh: make(chan *writeRequest, 4),
		prioCh:  make(chan *writeRequest, 4),
		done:    make(chan struct{}),
	}
	p.writerWG.Add(1)
	go p.writerLoop()
	mk := func(s string) *writeRequest {
		return &writeRequest{payload: []byte(s), done: make(chan error, 1)}
	}
	first, normal, cancel := mk("first\n"), mk("normal\n"), mk("cancel\n")
	require.NoError(t, p.enqueueWrite(first, false))
	<-gw.entered // writer is blocked inside the first frame
	require.NoError(t, p.enqueueWrite(normal, false))
	require.NoError(t, p.enqueueWrite(cancel, true))
	close(gw.gate)
	for _, w := range []*writeRequest{first, normal, cancel} {
		require.NoError(t, <-w.done)
	}
	close(p.done)
	p.writerWG.Wait()
	gw.mu.Lock()
	defer gw.mu.Unlock()
	require.Equal(t, []string{"first\n", "cancel\n", "normal\n"}, gw.writes)
}

// F-06: priority lane pops first, cancelling a queued job removes it, and a
// full lane rejects instead of growing.
func TestJobQueueCancelQueuedAndPriority(t *testing.T) {
	q := newJobQueue(2, 1)
	mk := func(id string, prio bool) *workerJob {
		ctx, cancel := context.WithCancel(context.Background())
		return &workerJob{req: rpcRequest{ID: id}, ctx: ctx, cancel: cancel, priority: prio}
	}
	require.True(t, q.push(mk("a", false)))
	require.True(t, q.push(mk("b", false)))
	require.False(t, q.push(mk("c", false)), "full normal lane must reject")
	require.True(t, q.registerPriority(mk("p", true)))
	require.False(t, q.registerPriority(mk("p2", true)), "priority lane is bounded")
	q.finish("p")

	removed := q.cancel("b")
	require.NotNil(t, removed, "queued job must be removable")
	require.ErrorIs(t, removed.ctx.Err(), context.Canceled)

	job, ok := q.pop()
	require.True(t, ok)
	require.Equal(t, "a", job.req.ID)
	q.close()
	_, ok = q.pop()
	require.False(t, ok)
}

// F-06: Result is spliced raw into the envelope; oversize becomes an error frame.
func TestMarshalResponseFrameRawSpliceAndOversize(t *testing.T) {
	frame := marshalResponseFrame(rpcResponse{
		ID: "7", Result: json.RawMessage(`{"x":1}`), WorkerPID: 42,
	}, 42)
	var decoded rpcResponse
	require.NoError(t, json.Unmarshal(frame, &decoded))
	require.Equal(t, "7", decoded.ID)
	require.JSONEq(t, `{"x":1}`, string(decoded.Result))
	require.Equal(t, 42, decoded.WorkerPID)

	big := marshalResponseFrame(rpcResponse{
		ID: "8", Result: json.RawMessage(`"` + strings.Repeat("x", maxRPCFrameBytes) + `"`),
	}, 42)
	require.Less(t, len(big), 4096)
	require.Contains(t, string(big), "response_too_large")
}

// F-30: oversize payloads are estimated before Marshal.
func TestEstimateRequestBytesOversizeSource(t *testing.T) {
	req := &rpcRequest{Method: "search", Source: &legado.BookSource{
		JSLib: strings.Repeat("x", maxRPCFrameBytes+1),
	}}
	require.Greater(t, estimateRequestBytes(req), maxRPCFrameBytes)
	small := &rpcRequest{Method: "ping"}
	require.LessOrEqual(t, estimateRequestBytes(small), maxRPCFrameBytes)
}

// F-06: an already-expired transmitted deadline is answered timeout without
// executing; a live ping still succeeds on the same worker.
func TestRunWorkerExpiredDeadlineAndPing(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWorker(ctx, nil, 96, 16, inR, outW) }()

	expired, _ := json.Marshal(rpcRequest{
		ID: "1", Method: "ping", DeadlineUnixMs: time.Now().Add(-time.Second).UnixMilli(),
	})
	live, _ := json.Marshal(rpcRequest{
		ID: "2", Method: "ping", DeadlineUnixMs: time.Now().Add(5 * time.Second).UnixMilli(),
	})
	go func() {
		_, _ = inW.Write(append(expired, '\n'))
		_, _ = inW.Write(append(live, '\n'))
	}()
	reader := bufio.NewReader(outR)
	got := map[string]rpcResponse{}
	for len(got) < 2 {
		line, err := reader.ReadBytes('\n')
		require.NoError(t, err)
		var resp rpcResponse
		require.NoError(t, json.Unmarshal(line, &resp))
		got[resp.ID] = resp
	}
	require.Equal(t, "timeout", got["1"].ErrorCode)
	require.Empty(t, got["2"].Error)
	cancel()
	_ = inW.Close()
	_ = outR.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runWorker did not return after ctx cancel")
	}
}

// F-19/F-06: when a proc has already been terminated with a specific sentinel
// (closed or OOM), call() surfaces that sentinel instead of ErrWorkerCrashed.
func TestSupervisorCallPreservesTerminationSentinels(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		killed bool
	}{
		{name: "closed", err: ErrWorkerClosed},
		{name: "oom", err: ErrWorkerKilledOOM, killed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &workerProc{
				pid:        4242,
				writeCh:    make(chan *writeRequest, 1),
				prioCh:     make(chan *writeRequest, 1),
				pending:    make(map[string]chan workerResult),
				pendingCap: 4,
				done:       make(chan struct{}),
				stopWatch:  make(chan struct{}),
			}
			if tc.killed {
				p.killedByRSS.Store(true)
			}
			respCh, ok := p.register("1")
			require.True(t, ok)
			p.failAll(tc.err)
			if got := procTerminationError(p, respCh); !errors.Is(got, tc.err) {
				t.Fatalf("sentinel = %v, want %v", got, tc.err)
			}
		})
	}
}

// F-19: cancelling ctx wakes an idle worker blocked on stdin.
func TestRunWorkerIdleCtxCancel(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	var out strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWorker(ctx, nil, 96, 16, inR, &out) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("idle worker did not wake on ctx cancel")
	}
}
