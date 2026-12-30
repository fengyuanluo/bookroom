package blobstore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/testutil"
)

func newResilienceS3(t *testing.T, prefix string) (*blobstore.S3Store, *testutil.FakeS3) {
	t.Helper()
	f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
	s, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:           f.APIServer.URL,
		PublicEndpoint:     f.PublicServer.URL,
		Bucket:             "bkt",
		PathStyle:          true,
		Prefix:             prefix,
		MultipartPartSize:  5 << 20,
		SinglePutThreshold: 5 << 20,
	}.WithCredentials(f.AccessKey, f.SecretKey))
	require.NoError(t, err)
	return s, f
}

func TestS3PresignNastyNamesAndKeyValidation(t *testing.T) {
	s, f := newResilienceS3(t, "pre fix/中文")
	ctx := context.Background()
	require.NoError(t, s.Put(ctx, "library/ab/abc/x.epub", strings.NewReader("data"), 4, blobstore.PutOptions{}))
	require.Contains(t, f.Keys(), "pre fix/中文/library/ab/abc/x.epub")

	names := []string{
		"三体.epub",
		`a"b.epub`,
		`a\b.epub`,
		"a\r\nSet-Cookie: x=1.epub",
		"100%25+& =?#;.epub",
		"it's (1)*.epub",
		"😀\x00.txt",
		strings.Repeat("长", 300) + ".epub",
		"\xff\xfe.epub",
		"",
		"..",
		"a;b=c.epub",
	}
	for _, n := range names {
		d := blobstore.FormatAttachmentDisposition(n)
		u, ok, err := s.PresignGet(ctx, "library/ab/abc/x.epub", blobstore.PresignGetOptions{
			ContentDisposition: d,
			ContentType:        "application/epub+zip",
		})
		require.NoError(t, err)
		require.True(t, ok)
		resp, err := http.Get(u)
		require.NoError(t, err)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_, _, perr := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		require.Equal(t, http.StatusOK, resp.StatusCode, "name=%q", n)
		require.Equal(t, "data", string(b), "name=%q", n)
		require.NoError(t, perr, "name=%q", n)
		require.LessOrEqual(t, len(u), 2000, "name=%q", n)
	}
	for _, k := range []string{"../x", "a/../b", "/a", "a//b", "a/./b", `a\b`, "a\x00", ""} {
		_, _, err := s.PresignGet(ctx, k, blobstore.PresignGetOptions{})
		require.Error(t, err, "traversal key %q must be rejected", k)
	}
	require.Error(t, s.DeletePrefix(ctx, ""))
	require.Error(t, s.DeletePrefix(ctx, "/"))
}

type testStream struct {
	left  int64
	onEnd error
	hook  func(left int64)
}

func (s *testStream) Read(p []byte) (int, error) {
	if s.hook != nil {
		s.hook(s.left)
	}
	if s.left <= 0 {
		return 0, s.onEnd
	}
	n := int64(len(p))
	if n > s.left {
		n = s.left
	}
	s.left -= n
	return int(n), nil
}

func TestS3MultipartAbortResilience(t *testing.T) {
	s, f := newResilienceS3(t, "")
	require.Error(t, s.Put(context.Background(), "a/b", &testStream{left: 12 << 20, onEnd: errors.New("client gone")}, -1, blobstore.PutOptions{}))

	ctx, cancel := context.WithCancel(context.Background())
	require.Error(t, s.Put(ctx, "a/b", &testStream{left: 30 << 20, onEnd: io.EOF, hook: func(l int64) {
		if l < 15<<20 {
			cancel()
		}
	}}, -1, blobstore.PutOptions{}))

	f.FailCompletePart = func(string) error { return errors.New("complete fail") }
	require.Error(t, s.Put(context.Background(), "a/b", &testStream{left: 12 << 20, onEnd: io.EOF}, -1, blobstore.PutOptions{}))
	f.FailCompletePart = nil

	f.FailUploadPart = func(_ string, n int) error {
		if n == 2 {
			return errors.New("part 2 fail")
		}
		return nil
	}
	p := filepath.Join(t.TempDir(), "big")
	require.NoError(t, os.WriteFile(p, make([]byte, 12<<20), 0o600))
	_, err := s.PutFromFile(context.Background(), "a/b", p, blobstore.PutOptions{})
	require.Error(t, err)
	require.Zero(t, f.ActiveMultipartCount())
	require.GreaterOrEqual(t, f.AbortedMultipartCount(), 4)
	require.Empty(t, f.Keys())
}

func TestS3SmallNonSeekableStreamLazyAlloc(t *testing.T) {
	f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
	s, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  f.APIServer.URL,
		Bucket:    "bkt",
		PathStyle: true,
	}.WithCredentials(f.AccessKey, f.SecretKey))
	require.NoError(t, err)

	// Warm up client/runtime allocations.
	require.NoError(t, s.Put(context.Background(), "a/warm", &testStream{left: 64, onEnd: io.EOF}, 64, blobstore.PutOptions{}))
	f.ResetCounters()

	for _, tc := range []struct {
		name string
		size int64
	}{
		{"known_size_1KiB", 1024},
		{"unknown_size_1KiB", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.ResetCounters()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			require.NoError(t, s.Put(context.Background(), "a/"+tc.name, &testStream{left: 1024, onEnd: io.EOF}, tc.size, blobstore.PutOptions{}))
			runtime.ReadMemStats(&after)
			allocBytes := after.TotalAlloc - before.TotalAlloc
			require.Less(t, allocBytes, uint64(2<<20), "tiny stream should not allocate 16 MiB part buffer (got %d bytes)", allocBytes)
			require.Equal(t, 1, f.CountRequests("api", "PutObject"))
			require.Zero(t, f.CountRequests("api", "CreateMultipartUpload"))
		})
	}
}

func TestS3BlackholePutStallTimeout(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	var mu sync.Mutex
	var conns []net.Conn
	defer func() {
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()

	s, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  "http://" + ln.Addr().String(),
		Bucket:    "bkt",
		PathStyle: true,
	}.WithCredentials("ak", "sk"))
	require.NoError(t, err)
	s.SetStallTimeoutForTest(150 * time.Millisecond)

	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, make([]byte, 20<<20), 0o600))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t0 := time.Now()
	_, err = s.PutFromFile(ctx, "a/b", p, blobstore.PutOptions{})
	d := time.Since(t0)
	require.Error(t, err)
	require.ErrorIs(t, err, blobstore.ErrStallTimeout)
	require.Less(t, d, 5*time.Second, "stalled upload took %v", d)
}

func TestS3StalledGetBodyTimeout(t *testing.T) {
	t.Parallel()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("abc"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	s, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  "http://" + ln.Addr().String(),
		Bucket:    "bkt",
		PathStyle: true,
	}.WithCredentials("ak", "sk"))
	require.NoError(t, err)
	s.SetStallTimeoutForTest(150 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rc, _, err := s.Open(ctx, "a/b")
	require.NoError(t, err)
	t0 := time.Now()
	_, err = io.ReadAll(rc)
	_ = rc.Close()
	d := time.Since(t0)
	require.Error(t, err)
	require.ErrorIs(t, err, blobstore.ErrStallTimeout)
	require.Less(t, d, 5*time.Second, "stalled GET body took %v", d)
}

func TestS3DeletePrefixBatchAndFallback(t *testing.T) {
	t.Run("batch_delete_over_1000_and_poison_error", func(t *testing.T) {
		s, f := newResilienceS3(t, "")
		ctx := context.Background()
		for i := range 1200 {
			f.PutRaw(fmt.Sprintf("objects/u1/f%04d", i), []byte("x"), "")
		}
		f.PutRaw("objects/u2/keep", []byte("y"), "")
		poison := "objects/u1/f0003"
		f.FailDeleteKey = func(key string) error {
			if key == poison {
				return errors.New("simulated delete error")
			}
			return nil
		}
		f.ResetCounters()
		err := s.DeletePrefix(ctx, "objects/u1")
		require.Error(t, err)
		require.Contains(t, err.Error(), poison)
		require.Equal(t, 2, f.CountRequests("api", "DeleteObjects"))
		require.Zero(t, f.CountRequests("api", "DeleteObject"))
		require.ElementsMatch(t, []string{poison, "objects/u2/keep"}, f.Keys())
	})

	t.Run("not_implemented_falls_back_to_concurrent_delete", func(t *testing.T) {
		s, f := newResilienceS3(t, "")
		ctx := context.Background()
		f.DisableBatchDelete = true
		for i := range 50 {
			f.PutRaw(fmt.Sprintf("objects/u1/f%02d", i), []byte("x"), "")
		}
		poison := "objects/u1/f03"
		f.FailDeleteKey = func(key string) error {
			if key == poison {
				return errors.New("simulated single delete error")
			}
			return nil
		}
		f.ResetCounters()
		err := s.DeletePrefix(ctx, "objects/u1")
		require.Error(t, err)
		require.Equal(t, 1, f.CountRequests("api", "DeleteObjects"))
		// 49 healthy keys (1 call each) + 1 poison key (retried by AWS SDK up to 3 attempts).
		require.GreaterOrEqual(t, f.CountRequests("api", "DeleteObject"), 50)
		require.Equal(t, []string{poison}, f.Keys())
	})
}

type resilienceRT func(*http.Request) (*http.Response, error)

func (f resilienceRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3BatchDeleteUnsupportedVariants(t *testing.T) {
	variants := []struct {
		status int
		code   string
	}{
		{http.StatusNotImplemented, "NotImplemented"},
		{http.StatusMethodNotAllowed, "MethodNotAllowed"},
		{http.StatusBadRequest, "InvalidRequest"},
		{http.StatusBadRequest, "MissingContentMD5"},
		{http.StatusNotFound, "NotFound"},
	}
	for _, v := range variants {
		t.Run(fmt.Sprintf("%d_%s", v.status, v.code), func(t *testing.T) {
			f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
			rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
					body := "<Error><Code>" + v.code + "</Code><Message>unsupported</Message></Error>"
					return &http.Response{
						StatusCode:    v.status,
						Proto:         "HTTP/1.1",
						ProtoMajor:    1,
						ProtoMinor:    1,
						Header:        http.Header{"Content-Type": {"application/xml"}},
						Body:          io.NopCloser(strings.NewReader(body)),
						ContentLength: int64(len(body)),
						Request:       r,
					}, nil
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			s, err := blobstore.NewS3(blobstore.S3Config{
				Endpoint:   f.APIServer.URL,
				Bucket:     "bkt",
				PathStyle:  true,
				HTTPClient: &http.Client{Transport: rt},
			}.WithCredentials(f.AccessKey, f.SecretKey))
			require.NoError(t, err)
			for i := range 30 {
				f.PutRaw(fmt.Sprintf("objects/u/%d", i), []byte("x"), "")
			}
			err = s.DeletePrefix(context.Background(), "objects/u")
			require.NoError(t, err)
			require.Empty(t, f.Keys(), "gateway answering %d %s must fall back to per-key DeleteObject", v.status, v.code)
		})
	}

	t.Run("403_auth_error_still_surfaces_after_fallback", func(t *testing.T) {
		f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
		rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
			if (r.Method == http.MethodPost && r.URL.Query().Has("delete")) || r.Method == http.MethodDelete {
				body := "<Error><Code>AccessDenied</Code><Message>denied</Message></Error>"
				return &http.Response{
					StatusCode:    http.StatusForbidden,
					Proto:         "HTTP/1.1",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        http.Header{"Content-Type": {"application/xml"}},
					Body:          io.NopCloser(strings.NewReader(body)),
					ContentLength: int64(len(body)),
					Request:       r,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		s, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:   f.APIServer.URL,
			Bucket:     "bkt",
			PathStyle:  true,
			HTTPClient: &http.Client{Transport: rt},
		}.WithCredentials(f.AccessKey, f.SecretKey))
		require.NoError(t, err)
		for i := range 5 {
			f.PutRaw(fmt.Sprintf("objects/u/%d", i), []byte("x"), "")
		}
		err = s.DeletePrefix(context.Background(), "objects/u")
		require.Error(t, err)
		require.Len(t, f.Keys(), 5)
	})
}

func TestS3WatchdogNoFalsePositiveAndNoLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			buf := make([]byte, 1<<20)
			for {
				_, err := r.Body.Read(buf)
				time.Sleep(3 * time.Millisecond)
				if err != nil {
					break
				}
			}
			w.Header().Set("ETag", `"x"`)
			return
		}
		w.Header().Set("Content-Length", "2000")
		for range 20 {
			_, _ = w.Write(bytes.Repeat([]byte("a"), 100))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer srv.Close()

	s, err := blobstore.NewS3(blobstore.S3Config{
		Endpoint:  srv.URL,
		Bucket:    "bkt",
		PathStyle: true,
	}.WithCredentials("ak", "sk"))
	require.NoError(t, err)
	s.SetStallTimeoutForTest(500 * time.Millisecond)
	ctx := context.Background()

	// Slow-but-progressing GET succeeds.
	rc, _, err := s.Open(ctx, "a/b")
	require.NoError(t, err)
	b, err := io.ReadAll(rc)
	_ = rc.Close()
	require.NoError(t, err)
	require.Len(t, b, 2000)

	// Slow consumer pausing longer than stallTimeout between Read() calls is not killed.
	rc, _, err = s.Open(ctx, "a/b")
	require.NoError(t, err)
	one := make([]byte, 10)
	_, err = rc.Read(one)
	require.NoError(t, err)
	time.Sleep(800 * time.Millisecond)
	_, err = rc.Read(one)
	require.NoError(t, err, "slow consumer must not be treated as stall")
	_ = rc.Close()

	// Slow-but-progressing 24 MiB PUT succeeds.
	require.NoError(t, s.Put(ctx, "a/c", bytes.NewReader(make([]byte, 24<<20)), 24<<20, blobstore.PutOptions{}))

	// Watchdog timers do not leak goroutines across many PUTs.
	runtime.GC()
	base := runtime.NumGoroutine()
	s.SetStallTimeoutForTest(time.Minute)
	for range 200 {
		require.NoError(t, s.Put(ctx, "a/c", strings.NewReader("x"), 1, blobstore.PutOptions{}))
	}
	time.Sleep(100 * time.Millisecond)
	require.LessOrEqual(t, runtime.NumGoroutine(), base+5)
}

func TestS3BatchDeleteSilently200(t *testing.T) {
	t.Run("batch_silent_200_falls_back_to_single_delete", func(t *testing.T) {
		f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
		rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Proto:      "HTTP/1.1",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		s, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:   f.APIServer.URL,
			Bucket:     "bkt",
			PathStyle:  true,
			HTTPClient: &http.Client{Transport: rt},
		}.WithCredentials(f.AccessKey, f.SecretKey))
		require.NoError(t, err)
		f.PutRaw("objects/u/1", []byte("x"), "")
		f.PutRaw("objects/u/2", []byte("y"), "")
		require.NoError(t, s.DeletePrefix(context.Background(), "objects/u"))
		require.Empty(t, f.Keys(), "silent-200 batch delete must trigger single-delete fallback and remove all keys")
	})

	t.Run("silent_200_on_both_batch_and_single_returns_error", func(t *testing.T) {
		f := testutil.NewFakeS3(t, "bkt", "", "", "us-east-1")
		rt := resilienceRT(func(r *http.Request) (*http.Response, error) {
			if (r.Method == http.MethodPost && r.URL.Query().Has("delete")) || r.Method == http.MethodDelete {
				return &http.Response{
					StatusCode: http.StatusOK,
					Proto:      "HTTP/1.1",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		s, err := blobstore.NewS3(blobstore.S3Config{
			Endpoint:   f.APIServer.URL,
			Bucket:     "bkt",
			PathStyle:  true,
			HTTPClient: &http.Client{Transport: rt},
		}.WithCredentials(f.AccessKey, f.SecretKey))
		require.NoError(t, err)
		f.PutRaw("objects/u/1", []byte("x"), "")
		err = s.DeletePrefix(context.Background(), "objects/u")
		require.Error(t, err, "DeletePrefix must error if objects still remain after fallback delete")
		require.Equal(t, []string{"objects/u/1"}, f.Keys())
	})
}
