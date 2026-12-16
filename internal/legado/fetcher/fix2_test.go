package fetcher

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// F-42: alternating rate specs must not clear the limiter window.
func TestFix2RateLimiterSpecChangeKeepsWindow(t *testing.T) {
	l := newSourceRateLimiter()
	ctx := context.Background()
	// 1 request per 10s.
	if err := l.wait(ctx, "k", "1/10000"); err != nil {
		t.Fatal(err)
	}
	// Alternating spec previously reset timestamps, granting immediately.
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := l.wait(short, "k", "1/9999"); err == nil {
		t.Fatal("spec change cleared rate window")
	}
	short2, cancel2 := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel2()
	if err := l.wait(short2, "k", "1/10000"); err == nil {
		t.Fatal("rate window was cleared by alternating specs")
	}
}

// F-04: global body budget blocks beyond limit and respects ctx.
func TestFix2ByteBudget(t *testing.T) {
	b := newByteBudget(100)
	ctx := context.Background()
	release, err := b.acquire(ctx, 80)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := b.acquire(short, 80); err == nil {
		t.Fatal("acquire beyond budget succeeded")
	}
	release()
	release2, err := b.acquire(ctx, 80)
	if err != nil {
		t.Fatal(err)
	}
	release2()
	if b.Used() != 0 {
		t.Fatalf("used=%d want 0", b.Used())
	}
}

// F-46: Set-Cookie without Domain is host-only, not eTLD+1.
func TestFix2CookieManagerHostOnlyDefault(t *testing.T) {
	m := &CookieManager{session: NewSessionCookieStore()}
	ctx := context.Background()
	h := http.Header{}
	h.Add("Set-Cookie", "tok=secret; Path=/")
	if err := m.Save(ctx, "https://sub.example.com/page", h); err != nil {
		t.Fatal(err)
	}
	other, err := m.Load(ctx, "https://other.example.com/", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(other, "tok=secret") {
		t.Fatalf("host-only cookie leaked to sibling: %q", other)
	}
	own, err := m.Load(ctx, "https://sub.example.com/", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(own, "tok=secret") {
		t.Fatalf("own host cookie missing: %q", own)
	}
	// Explicit Domain attribute keeps standard subdomain semantics.
	h2 := http.Header{}
	h2.Add("Set-Cookie", "shared=1; Domain=example.com; Path=/")
	if err := m.Save(ctx, "https://sub.example.com/page", h2); err != nil {
		t.Fatal(err)
	}
	other, err = m.Load(ctx, "https://other.example.com/", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(other, "shared=1") {
		t.Fatalf("explicit domain cookie not shared: %q", other)
	}
}
