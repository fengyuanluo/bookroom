package xiaoshuohub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXiaoshuohubTokenRefreshSingleflight(t *testing.T) {
	var tokenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorization/token" {
			tokenCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			fmt.Fprint(w, `{"access_token":"shared-T","token_type":"bearer","expires_in":172800}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	x := New(true, srv.URL, "app", "secret")
	x.c.SetHTTPClient(srv.Client())
	x.c.SetRateLimit(100)

	const workers = 8
	start := make(chan struct{})
	headers := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			h, err := x.header(context.Background())
			errs[idx] = err
			headers[idx] = h.Get("Authorization")
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		require.NoError(t, errs[i])
		assert.Equal(t, "Bearer shared-T", headers[i])
	}
	assert.Equal(t, int32(1), tokenCalls.Load(), "concurrent token refreshes must coalesce into one request")
}
