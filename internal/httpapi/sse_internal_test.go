package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testSSEWriter struct {
	mu        sync.Mutex
	header    http.Header
	buf       bytes.Buffer
	failAll   bool
	deadlines []time.Time
}

func (w *testSSEWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *testSSEWriter) WriteHeader(int) {}

func (w *testSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failAll {
		return 0, errors.New("sse write failed")
	}
	return w.buf.Write(p)
}

func (w *testSSEWriter) Flush() {}

func (w *testSSEWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, t)
	w.mu.Unlock()
	return nil
}

func (w *testSSEWriter) deadlinesCopy() []time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Time(nil), w.deadlines...)
}

func (w *testSSEWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestSSEStreamWriteFailureMarksFailed(t *testing.T) {
	w := &testSSEWriter{failAll: true}
	stream := newSSEStream(w)
	defer stream.close()
	require.Error(t, stream.event("result", map[string]int{"n": 1}))
	require.True(t, stream.failed())
	require.Error(t, stream.keepalive())
}

func TestSSEStreamWriteDeadlineClearedThenPerWrite(t *testing.T) {
	w := &testSSEWriter{}
	stream := newSSEStream(w)
	defer stream.close()
	require.NoError(t, stream.event("result", map[string]int{"n": 1}))
	dls := w.deadlinesCopy()
	require.GreaterOrEqual(t, len(dls), 2)
	require.True(t, dls[0].IsZero(), "stream start must clear inherited WriteTimeout deadline")
	require.True(t, dls[len(dls)-1].After(time.Now().Add(10*time.Second)), "each SSE write must set a bounded future deadline")
}

func TestSSEStreamKeepaliveAndCancelOnFailure(t *testing.T) {
	t.Run("heartbeat writes keepalive", func(t *testing.T) {
		w := &testSSEWriter{}
		stream := newSSEStream(w)
		defer stream.close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := stream.startKeepalive(ctx, 10*time.Millisecond, cancel)
		deadline := time.Now().Add(2 * time.Second)
		for !strings.Contains(w.String(), ": keepalive\n\n") {
			require.True(t, time.Now().Before(deadline), "heartbeat did not write keepalive: %q", w.String())
			time.Sleep(10 * time.Millisecond)
		}
		stop()
		require.False(t, stream.failed())
	})

	t.Run("heartbeat write failure cancels", func(t *testing.T) {
		w := &testSSEWriter{failAll: true}
		stream := newSSEStream(w)
		defer stream.close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop := stream.startKeepalive(ctx, 10*time.Millisecond, cancel)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("keepalive write failure did not cancel context")
		}
		stop()
		require.True(t, stream.failed())
	})
}
