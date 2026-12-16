package xiaoshuohub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F-38/F-41: a waiter whose ctx ends stops waiting without cancelling the
// shared token fetch for others.
func TestXiaoshuohubTokenWaiterCancel(t *testing.T) {
	var tokenCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorization/token" {
			if tokenCalls.Add(1) == 1 {
				close(started)
			}
			<-release
			fmt.Fprint(w, `{"access_token":"tok","token_type":"bearer","expires_in":172800}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	x := New(true, srv.URL, "app", "secret")
	x.c.SetHTTPClient(srv.Client())
	x.c.SetRateLimit(100)

	leaderDone := make(chan error, 1)
	go func() {
		h, err := x.header(context.Background())
		if err == nil {
			assert.Equal(t, "Bearer tok", h.Get("Authorization"))
		}
		leaderDone <- err
	}()
	<-started
	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := x.header(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	close(release)
	require.NoError(t, <-leaderDone)
	assert.Equal(t, int32(1), tokenCalls.Load())
}
