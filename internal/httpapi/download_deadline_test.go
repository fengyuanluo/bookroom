package httpapi_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/httpapi"
	"bookroom/internal/testutil"
)

type deadlineRecordConn struct {
	net.Conn
	mu        *sync.Mutex
	deadlines *[]time.Duration
}

func (c *deadlineRecordConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		d := time.Until(t)
		c.mu.Lock()
		*c.deadlines = append(*c.deadlines, d)
		c.mu.Unlock()
	}
	return c.Conn.SetWriteDeadline(t)
}

type deadlineRecordListener struct {
	net.Listener
	mu        sync.Mutex
	deadlines []time.Duration
}

func (l *deadlineRecordListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &deadlineRecordConn{Conn: conn, mu: &l.mu, deadlines: &l.deadlines}, nil
}

func (l *deadlineRecordListener) resetAndSnapshot(fn func()) []time.Duration {
	l.mu.Lock()
	l.deadlines = nil
	l.mu.Unlock()
	fn()
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]time.Duration, len(l.deadlines))
	copy(out, l.deadlines)
	return out
}

// regression: download-write-timeout — DownloadBook and OpdsDownload must extend the HTTP write deadline
// to 30m via limitBody isLongOp so large transfers outlive http.Server.WriteTimeout.
func TestBookAndOPDSDownloadsExtendWriteDeadline(t *testing.T) {
	e := newEnv(t)
	ep := testutil.WriteEPUB(t, t.TempDir(), "big.epub", testutil.EPUB{Title: "Big Book", Author: "Author"})
	wantBytes, err := os.ReadFile(ep)
	require.NoError(t, err)

	var b book
	e.expect(e.upload(e.admin, ep), 201, &b)

	srv, err := httpapi.New(e.deps)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	recLn := &deadlineRecordListener{Listener: ln}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Listener = recLn
	ts.Config.WriteTimeout = 50 * time.Millisecond
	ts.Start()
	defer ts.Close()

	// Disable keep-alives per request so each call's net.Conn lifecycle is isolated.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	// 1. Control endpoint (/api/v1/books/:hash metadata) retains short WriteTimeout.
	metaDeadlines := recLn.resetAndSnapshot(func() {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/books/"+b.Hash, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+e.admin)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
	for _, d := range metaDeadlines {
		assert.Less(t, d, 5*time.Second, "non-download routes must keep short WriteTimeout")
	}

	// 2. Native DownloadBook (/api/v1/books/:hash/file) extends write deadline near 30m.
	apiDeadlines := recLn.resetAndSnapshot(func() {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/books/"+b.Hash+"/file", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+e.admin)
		resp, err := client.Do(req)
		require.NoError(t, err)
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, wantBytes, got)
	})
	assert.Contains(t, func() []bool {
		var ok []bool
		for _, d := range apiDeadlines {
			if d >= 25*time.Minute {
				ok = append(ok, true)
			}
		}
		return ok
	}(), true, "DownloadBook must extend SetWriteDeadline to ~30m, got %v", apiDeadlines)

	// 3. OPDS OpdsDownload (/opds/books/:hash/file) extends write deadline near 30m.
	opdsDeadlines := recLn.resetAndSnapshot(func() {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/opds/books/"+b.Hash+"/file", nil)
		require.NoError(t, err)
		req.SetBasicAuth("admin", "adminpass")
		resp, err := client.Do(req)
		require.NoError(t, err)
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, wantBytes, got)
	})
	assert.Contains(t, func() []bool {
		var ok []bool
		for _, d := range opdsDeadlines {
			if d >= 25*time.Minute {
				ok = append(ok, true)
			}
		}
		return ok
	}(), true, "OpdsDownload must extend SetWriteDeadline to ~30m, got %v", opdsDeadlines)
}
