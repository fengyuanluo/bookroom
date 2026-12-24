package legadoworker

import (
	"errors"
	"strings"
	"testing"

	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

func TestAuditSrvC_WorkerFrameCapRSSHysteresisAndSSRFErrorDedup(t *testing.T) {
	// S7-05: enforce maxRPCFrameBytes even when Result is empty.
	bigVal := strings.Repeat("A", maxRPCFrameBytes+1024)
	frame := marshalResponseFrame(rpcResponse{
		ID:    "1",
		State: &legado.SourceState{Variables: map[string]string{"x": bigVal}},
	}, 1234)
	if len(frame) > maxRPCFrameBytes {
		t.Fatalf("oversize empty-result frame emitted: %d > %d", len(frame), maxRPCFrameBytes)
	}

	// S7-13: single transient rssPaused tick without sustained overCount does not reject normal RPCs.
	p := &workerProc{pending: make(map[string]chan workerResult), pendingCap: 16}
	p.rssPaused.Store(true)
	p.rssOverCount.Store(1)
	if _, ok := p.registerPriority("normal-1", false); !ok {
		t.Fatalf("single RSS spike should not reject normal RPC")
	}
	p.rssOverCount.Store(2)
	if _, ok := p.registerPriority("normal-2", false); ok {
		t.Fatalf("sustained RSS spike (overCount>=2) should pause normal RPCs")
	}
	if _, ok := p.registerPriority("prio-1", true); !ok {
		t.Fatalf("priority RPC should remain admitted during RSS pause")
	}

	// E1-05: wrapSSRFBlocked preserves netutil.ErrBlocked without duplicating prefixes.
	err := wrapSSRFBlocked("netutil: target address not allowed: fetch blocked: ssrfnet: target address not allowed: netutil: target address not allowed: prohibited ip: loopback 127.0.0.1")
	if !errors.Is(err, netutil.ErrBlocked) {
		t.Fatalf("expected errors.Is(err, netutil.ErrBlocked)")
	}
	if c := strings.Count(err.Error(), netutil.ErrBlocked.Error()); c != 1 {
		t.Fatalf("expected single ErrBlocked prefix, got %d in %q", c, err.Error())
	}
}
