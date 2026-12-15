package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	sseKeepAliveInterval = 12 * time.Second
	sseWriteTimeout      = 30 * time.Second
)

// sseStream centralizes SSE framing, write-deadline handling, keepalive heartbeats, and
// write-failure detection. A write or flush error sets err permanently and surfaces to the
// handler so it can cancel the underlying work and skip a misleading done event.
type sseStream struct {
	w       http.ResponseWriter
	flusher http.Flusher
	rc      *http.ResponseController
	mu      sync.Mutex
	err     error
	closed  bool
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
	return &sseStream{w: w, flusher: flusher, rc: rc}
}

func (s *sseStream) writeLocked(payload string) error {
	if s.err != nil {
		return s.err
	}
	if s.closed {
		return errors.New("sse: stream closed")
	}
	if s.flusher == nil {
		s.err = errors.New("sse: response writer does not support flush")
		return s.err
	}
	if s.rc != nil {
		_ = s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	}
	if _, err := io.WriteString(s.w, payload); err != nil {
		s.err = err
		return err
	}
	if s.rc != nil {
		if err := s.rc.Flush(); err != nil {
			s.err = err
			return err
		}
	} else {
		s.flusher.Flush()
	}
	return nil
}

func (s *sseStream) event(event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(fmt.Sprintf("event: %s\ndata: %s\n\n", event, raw))
}

func (s *sseStream) keepalive() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(": keepalive\n\n")
}

func (s *sseStream) failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err != nil
}

// startKeepalive sends ": keepalive" every interval until the returned stop function is called
// or ctx ends. On write failure it invokes cancel. The stop function waits for the heartbeat
// goroutine to exit so the handler never returns while a write may still be in flight.
func (s *sseStream) startKeepalive(ctx context.Context, interval time.Duration, cancel context.CancelFunc) func() {
	if interval <= 0 {
		interval = sseKeepAliveInterval
	}
	stop := make(chan struct{})
	finished := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				if err := s.keepalive(); err != nil {
					if cancel != nil {
						cancel()
					}
					return
				}
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		<-finished
	}
}

// close marks the stream closed after the handler has finished writing.
func (s *sseStream) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}
