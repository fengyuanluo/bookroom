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

// F-04: known Content-Length reserves only that much, chunked starts small,
// and resizing/releasing keeps the budget consistent.
func TestFix2ByteBudgetKnownContentLengthAndResize(t *testing.T) {
	if got := KnownBodyReservationSize(10<<20, 128); got != 128 {
		t.Fatalf("known small length reservation = %d, want 128", got)
	}
	if got := KnownBodyReservationSize(10<<20, -1); got != initialUnknownBodyReservation {
		t.Fatalf("unknown length reservation = %d, want %d", got, initialUnknownBodyReservation)
	}
	b := newByteBudget(1024)
	ctx := context.Background()
	res, err := b.AcquireReservation(ctx, 128)
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Resize(ctx, 300); err != nil {
		t.Fatal(err)
	}
	if b.Used() != 300 {
		t.Fatalf("used=%d want 300", b.Used())
	}
	if err := res.Resize(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if b.Used() != 100 {
		t.Fatalf("used=%d want 100", b.Used())
	}
	res.Release()
	if b.Used() != 0 {
		t.Fatalf("used=%d want 0", b.Used())
	}
}

// F-04: a small reservation must not wait behind a large queued waiter when
// enough budget exists.
func TestFix2ByteBudgetSmallBypassesLargeWaiter(t *testing.T) {
	b := newByteBudget(100)
	ctx := context.Background()
	rel50, err := b.acquire(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer rel50()
	// Start a large waiter that cannot fit while 50 is held.
	largeCh := make(chan func(), 1)
	go func() {
		if rel, err := b.acquire(ctx, 80); err == nil {
			largeCh <- rel
		}
	}()
	// Give the waiter time to register.
	time.Sleep(30 * time.Millisecond)
	// A small request (<= smallBodyReservation) fitting in remaining 50
	// should bypass the large waiter.
	rel, err := b.acquire(ctx, 20)
	if err != nil {
		t.Fatalf("small acquire blocked behind large waiter: %v", err)
	}
	rel()
	// Release the 50 so the queued large waiter can proceed and exit.
	rel50()
	select {
	case relLarge := <-largeCh:
		relLarge()
	case <-time.After(time.Second):
		t.Fatal("large waiter was not granted after release")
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
