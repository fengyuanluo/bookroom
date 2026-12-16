package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// signalContext cancels on the first SIGINT/SIGTERM and force-exits on the
// second, so an operator can always break out of a hung graceful shutdown
// (F-19; signal.NotifyContext alone swallows the second signal).
func signalContext() (context.Context, context.CancelFunc) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	ctx, stop := signalContextFrom(ch, func() { os.Exit(130) })
	return ctx, func() {
		signal.Stop(ch)
		stop()
	}
}

func signalContextFrom(ch <-chan os.Signal, forceExit func()) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			cancel()
		case <-done:
			return
		}
		select {
		case <-ch:
			forceExit()
		case <-done:
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
	return ctx, stop
}

// shutdownHTTPServer bounds the whole HTTP shutdown (F-19): a short grace
// period lets in-flight short requests finish, then serveCancel aborts long
// tasks through the server BaseContext, and anything still stuck at the total
// deadline is force-closed. It never waits for a 30-minute task budget.
func shutdownHTTPServer(hs *http.Server, serveCancel context.CancelFunc, grace, total time.Duration) (forced bool, err error) {
	deadline := time.Now().Add(total)
	graceCtx, graceCancel := context.WithTimeout(context.Background(), grace)
	err = hs.Shutdown(graceCtx)
	graceCancel()
	if err == nil {
		return false, nil
	}
	serveCancel()
	remain := time.Until(deadline)
	if remain <= 0 {
		_ = hs.Close()
		return true, nil
	}
	abortCtx, abortCancel := context.WithTimeout(context.Background(), remain)
	err = hs.Shutdown(abortCtx)
	abortCancel()
	if err == nil {
		return false, nil
	}
	_ = hs.Close()
	return true, nil
}

// waitGroupTimeout waits for wg up to timeout and reports whether it finished,
// so a background goroutine ignoring ctx cannot hang shutdown forever (F-19).
func waitGroupTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
