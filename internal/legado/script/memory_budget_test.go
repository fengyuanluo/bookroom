package script_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bookroom/internal/legado/fetcher"
	"bookroom/internal/legado/script"
)

func TestMemoryBudgetAcquireReleaseAndLimit(t *testing.T) {
	b := script.NewMemoryBudget(100)
	if err := b.Acquire(60); err != nil {
		t.Fatalf("acquire 60: %v", err)
	}
	if b.Used() != 60 {
		t.Fatalf("used = %d, want 60", b.Used())
	}
	err := b.Acquire(50)
	if !errors.Is(err, script.ErrMemoryBudget) {
		t.Fatalf("expected ErrMemoryBudget, got %v", err)
	}
	if !errors.Is(err, script.ErrScriptFailed) {
		t.Fatalf("expected ErrScriptFailed wrapper, got %v", err)
	}
	if b.Used() != 60 {
		t.Fatalf("failed acquire changed used = %d", b.Used())
	}
	b.Release(60)
	if b.Used() != 0 {
		t.Fatalf("used after release = %d, want 0", b.Used())
	}
	if err := b.Acquire(100); err != nil {
		t.Fatalf("acquire at limit: %v", err)
	}
	b.Release(100)
}

func TestScriptBindingsRespectMemoryBudget(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 256<<10)
	smallPayload := bytes.Repeat([]byte("b"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/small" {
			_, _ = w.Write(smallPayload)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	f := fetcher.NewHTTPFetcher(fetcher.WithTrustedHosts([]string{strings.TrimPrefix(srv.URL, "http://")}), fetcher.WithTimeout(2*time.Second))

	t.Run("java.ajax single response exceeds execution budget", func(t *testing.T) {
		budget := script.NewMemoryBudget(128 << 10)
		rt := script.NewRuntime(script.Policy{Fetcher: f, Timeout: 2 * time.Second, MemoryBudget: budget})
		out, err := rt.EvalWithBindings(context.Background(), `java.ajax(url)`, script.Bindings{"url": srv.URL + "/big"})
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		if !strings.Contains(out.(string), "memory_budget_exceeded") {
			t.Fatalf("expected memory budget error string, got %q", out)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after failed eval: %d", budget.Used())
		}
	})

	t.Run("java.ajax releases budget after successful eval", func(t *testing.T) {
		budget := script.NewMemoryBudget(128 << 10)
		rt := script.NewRuntime(script.Policy{Fetcher: f, Timeout: 2 * time.Second, MemoryBudget: budget})
		out, err := rt.EvalWithBindings(context.Background(), `java.ajax(url).length`, script.Bindings{"url": srv.URL + "/small"})
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		if out != int64(1024) {
			t.Fatalf("length = %v, want 1024", out)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after eval: %d", budget.Used())
		}
	})

	t.Run("java.ajaxAll total response budget", func(t *testing.T) {
		budget := script.NewMemoryBudget(128 << 10)
		rt := script.NewRuntime(script.Policy{Fetcher: f, Timeout: 2 * time.Second, MemoryBudget: budget})
		urls := []string{srv.URL + "/big", srv.URL + "/big"}
		_, err := rt.EvalWithBindings(context.Background(), `java.ajaxAll(urls, true)`, script.Bindings{"urls": urls})
		if err == nil || !strings.Contains(err.Error(), "memory_budget_exceeded") {
			t.Fatalf("expected ajaxAll memory budget failure, got %v", err)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after ajaxAll failure: %d", budget.Used())
		}
	})

	t.Run("cache.putFile charges and releases budget", func(t *testing.T) {
		budget := script.NewMemoryBudget(64 << 10)
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second, MemoryBudget: budget})
		bigVal := strings.Repeat("x", 128<<10)
		out, err := rt.EvalWithBindings(context.Background(), `cache.putFile("k", bigVal)`, script.Bindings{"bigVal": bigVal})
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		if out != false {
			t.Fatalf("expected putFile false when budget exceeded, got %v", out)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after cache.putFile: %d", budget.Used())
		}
	})

	t.Run("ByteArrayOutputStream and GZIPInputStream charge budget", func(t *testing.T) {
		budget := script.NewMemoryBudget(4 << 10)
		rt := script.NewRuntime(script.Policy{Timeout: 2 * time.Second, MemoryBudget: budget})
		data := bytes.Repeat([]byte("z"), 8<<10)
		_, err := rt.EvalWithBindings(context.Background(), `
			var out = new ByteArrayOutputStream();
			out.write(data);
			out.toString().length;
		`, script.Bindings{"data": data})
		if err == nil || !strings.Contains(err.Error(), "memory_budget_exceeded") {
			t.Fatalf("expected ByteArrayOutputStream memory budget error, got %v", err)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after stream write: %d", budget.Used())
		}

		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, _ = zw.Write(bytes.Repeat([]byte("g"), 8<<10))
		_ = zw.Close()
		_, err = rt.EvalWithBindings(context.Background(), `
			var gzIn = new GZIPInputStream(gzData);
			gzIn.close();
		`, script.Bindings{"gzData": gz.Bytes()})
		if err == nil || !strings.Contains(err.Error(), "memory_budget_exceeded") {
			t.Fatalf("expected GZIPInputStream memory budget error, got %v", err)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget leaked after gzip decode: %d", budget.Used())
		}
	})

	t.Run("rsa sign update enforces accumulation cap", func(t *testing.T) {
		rt := script.NewRuntime(script.Policy{Timeout: 3 * time.Second})
		big := strings.Repeat("s", 3<<20)
		_, err := rt.EvalWithBindings(context.Background(), `
			var s = java.createSign("SHA256withRSA");
			s.update(big);
			s.update(big);
			s.update(big);
		`, script.Bindings{"big": big})
		if err == nil || !strings.Contains(err.Error(), "sign update exceeds") {
			t.Fatalf("expected sign update cap error, got %v", err)
		}
	})
}
