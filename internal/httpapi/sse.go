package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sseKeepAliveInterval = 12 * time.Second
	// Per-write deadline. A slow/dead client can stall the single writer
	// goroutine for at most this long; producers never hold a lock while
	// writing and can abandon the wait via ctx (which also interrupts the
	// in-flight write, see abort).
	sseWriteTimeout = 15 * time.Second
	// Bounded outbound queue. Progress/keepalive frames are dropped (or
	// throttled) when it is full instead of serialising every producer
	// behind a slow client (F-09).
	sseQueueSize          = 32
	sseProgressThrottle   = 100 * time.Millisecond
	errSSEStreamClosedMsg = "sse: stream closed"
)

type sseMessage struct {
	payload string
	ack     chan error // non-nil for events the producer waits on
}

// sseStream centralizes SSE framing with a dedicated writer goroutine.
//
// Producers enqueue frames; only the writer touches the ResponseWriter, so
// no mutex is ever held across a network write. Important events wait for
// their write ack but abandon that wait when their ctx ends. Progress
// events are throttled and dropped under backpressure, keepalives are
// dropped when the queue is full, and failed() is a lock-free atomic read.
type sseStream struct {
	w       http.ResponseWriter
	flusher http.Flusher
	rc      *http.ResponseController

	queue      chan sseMessage
	writerDone chan struct{}
	err        atomic.Value // error, set once by the writer
	closed     atomic.Bool
	closeOnce  sync.Once
	abortOnce  sync.Once
	onFailure  atomic.Value // func()

	progressMu    sync.Mutex
	lastProgress  time.Time
	lastProgStage string
	lastProgValue float64
	sendMu        sync.RWMutex // guards queue sends against close
}

func newSSEStream(w http.ResponseWriter) *sseStream {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	// Long-lived streams manage their own per-write deadlines instead of inheriting http.Server.WriteTimeout.
	_ = rc.SetWriteDeadline(time.Time{})
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	s := &sseStream{
		w: w, flusher: flusher, rc: rc,
		queue:      make(chan sseMessage, sseQueueSize),
		writerDone: make(chan struct{}),
	}
	go s.writerLoop()
	return s
}

// setFailureCallback registers fn to run once when a write fails, so the
// handler can cancel the underlying work immediately instead of discovering
// the dead client on its next emit.
func (s *sseStream) setFailureCallback(fn func()) {
	if fn != nil {
		s.onFailure.Store(fn)
	}
}

func (s *sseStream) failure() error {
	if v := s.err.Load(); v != nil {
		if err, ok := v.(error); ok {
			return err
		}
	}
	return nil
}

func (s *sseStream) writerLoop() {
	defer close(s.writerDone)
	for msg := range s.queue {
		err := s.writeFrame(msg.payload)
		if msg.ack != nil {
			msg.ack <- err
		}
		if err != nil {
			s.err.Store(err)
			if fn, ok := s.onFailure.Load().(func()); ok && fn != nil {
				fn()
			}
			// Drain queued producers so ack waiters unblock with the error.
			for rest := range s.queue {
				if rest.ack != nil {
					rest.ack <- err
				}
			}
			return
		}
	}
}

func (s *sseStream) writeFrame(payload string) error {
	if s.flusher == nil {
		return errors.New("sse: response writer does not support flush")
	}
	if s.rc != nil {
		_ = s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	}
	if _, err := s.w.Write([]byte(payload)); err != nil {
		return err
	}
	if s.rc != nil {
		return s.rc.Flush()
	}
	s.flusher.Flush()
	return nil
}

// enqueue offers a frame to the writer. Droppable frames return nil when
// the queue is full or the stream is finished; acked frames wait for the
// write (or ctx cancellation / stream failure) without holding any lock.
func (s *sseStream) enqueue(ctx context.Context, payload string, droppable bool) error {
	if err := s.failure(); err != nil {
		if droppable {
			return nil
		}
		return err
	}
	if s.closed.Load() {
		if droppable {
			return nil
		}
		return errors.New(errSSEStreamClosedMsg)
	}
	s.sendMu.RLock()
	if s.closed.Load() {
		s.sendMu.RUnlock()
		if droppable {
			return nil
		}
		return errors.New(errSSEStreamClosedMsg)
	}
	if droppable {
		select {
		case s.queue <- sseMessage{payload: payload}:
		default: // slow client: drop progress/keepalive rather than block producers
		}
		s.sendMu.RUnlock()
		return nil
	}
	ack := make(chan error, 1)
	select {
	case s.queue <- sseMessage{payload: payload, ack: ack}:
		s.sendMu.RUnlock()
	case <-ctx.Done():
		s.sendMu.RUnlock()
		s.interruptWrite()
		return ctx.Err()
	case <-s.writerDone:
		s.sendMu.RUnlock()
		if err := s.failure(); err != nil {
			return err
		}
		return errors.New(errSSEStreamClosedMsg)
	}
	select {
	case err := <-ack:
		return err
	case <-ctx.Done():
		s.interruptWrite()
		return ctx.Err()
	}
}

// interruptWrite forces any in-flight blocked write to fail immediately by
// expiring the write deadline, so handler teardown is not gated on the
// full per-write timeout when the client has already gone away.
func (s *sseStream) interruptWrite() {
	if s.rc != nil {
		_ = s.rc.SetWriteDeadline(time.Now())
	}
}

func (s *sseStream) event(event string, payload any) error {
	return s.eventCtx(context.Background(), event, payload)
}

func (s *sseStream) eventCtx(ctx context.Context, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	frame := fmt.Sprintf("event: %s\ndata: %s\n\n", event, raw)
	if event == "progress" {
		if !s.progressAllowed(payload) {
			return nil // throttled; the next progress/done frame carries the state
		}
		return s.enqueue(ctx, frame, true)
	}
	return s.enqueue(ctx, frame, false)
}

// progressAllowed throttles progress frames: at most one per
// sseProgressThrottle unless the stage changed, progress advanced by at
// least 1% of the total, or the frame reports completion.
func (s *sseStream) progressAllowed(payload any) bool {
	stage := ""
	var cur, total float64
	var hasCur, hasTotal bool
	if m, ok := payload.(map[string]any); ok {
		stage, _ = m["stage"].(string)
		cur, hasCur = numericField(m, "current", "done", "searched")
		total, hasTotal = numericField(m, "total")
	}
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	now := time.Now()
	allow := now.Sub(s.lastProgress) >= sseProgressThrottle ||
		(stage != "" && stage != s.lastProgStage) ||
		(hasCur && hasTotal && total > 0 && (cur >= total || cur-s.lastProgValue >= total/100))
	if allow {
		s.lastProgress = now
		s.lastProgStage = stage
		if hasCur {
			s.lastProgValue = cur
		}
	}
	return allow
}

func numericField(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case int:
			return float64(v), true
		case int32:
			return float64(v), true
		case int64:
			return float64(v), true
		case float64:
			return v, true
		}
	}
	return 0, false
}

func (s *sseStream) keepalive() error {
	if err := s.failure(); err != nil {
		return err
	}
	return s.enqueue(context.Background(), ": keepalive\n\n", true)
}

// failed reports whether a write has failed. It never blocks.
func (s *sseStream) failed() bool {
	return s.failure() != nil
}

// startKeepalive enqueues ": keepalive" every interval until the returned
// stop function is called or ctx ends. Keepalives are droppable, so stop
// never waits behind a slow client's in-flight write. On write failure the
// stream's failure callback (and cancel, for compatibility) fires.
func (s *sseStream) startKeepalive(ctx context.Context, interval time.Duration, cancel context.CancelFunc) func() {
	if interval <= 0 {
		interval = sseKeepAliveInterval
	}
	if cancel != nil {
		s.setFailureCallback(cancel)
	}
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-s.writerDone:
				return
			case <-ticker.C:
				_ = s.keepalive()
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
	}
}

// close drains queued frames and waits for the writer to finish. It must
// be called before the handler returns so the writer goroutine never
// touches the ResponseWriter afterwards.
func (s *sseStream) close() {
	s.closeOnce.Do(func() {
		s.sendMu.Lock()
		s.closed.Store(true)
		close(s.queue)
		s.sendMu.Unlock()
	})
	<-s.writerDone
}

// abort interrupts any in-flight write and then closes; used when the
// client has disconnected so teardown does not wait out the write deadline.
func (s *sseStream) abort() {
	s.abortOnce.Do(s.interruptWrite)
	s.close()
}
