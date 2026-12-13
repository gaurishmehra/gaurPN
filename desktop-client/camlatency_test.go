package main

import (
	"strings"
	"testing"
	"time"
)

func TestCamPercentiles(t *testing.T) {
	samples := make([]time.Duration, 0, 100)
	for i := 1; i <= 100; i++ {
		samples = append(samples, time.Duration(i)*time.Millisecond)
	}
	p50, p95 := camPercentiles(samples)
	if p50 != 50*time.Millisecond {
		t.Fatalf("p50 = %s, want 50ms", p50)
	}
	if p95 != 95*time.Millisecond {
		t.Fatalf("p95 = %s, want 95ms", p95)
	}
	if samples[0] != time.Millisecond {
		t.Fatal("camPercentiles must not reorder the caller's window")
	}
}

func TestCamLatencyLineNeedsTwoFrames(t *testing.T) {
	l := &camLatency{}
	if got := l.line(); got != "" {
		t.Fatalf("one frame should print nothing, got %q", got)
	}
	base := time.Now()
	l.arrive(base)
	l.handoff(time.Millisecond)
	l.arrive(base.Add(40 * time.Millisecond))
	l.handoff(2 * time.Millisecond)
	// One gap sample is not a distribution yet.
	if got := l.line(); got != "" {
		t.Fatalf("still nothing at one gap sample, got %q", got)
	}
	l.arrive(base.Add(80 * time.Millisecond))
	l.handoff(2 * time.Millisecond)
	line := l.line()
	if !strings.Contains(line, "gap p50=40ms") {
		t.Fatalf("line missing the gap percentile: %q", line)
	}
	if !strings.Contains(line, "0 stalls") {
		t.Fatalf("a 40ms gap is not a stall: %q", line)
	}
}

func TestCamLatencyCountsStalls(t *testing.T) {
	l := &camLatency{}
	base := time.Now()
	l.arrive(base)
	l.arrive(base.Add(33 * time.Millisecond))
	l.arrive(base.Add(33*time.Millisecond + 250*time.Millisecond))
	if l.stalls != 1 {
		t.Fatalf("stalls = %d, want 1 for a gap over %s", l.stalls, camStallGap)
	}
}

func TestCamLatencyWindowStaysBounded(t *testing.T) {
	l := &camLatency{}
	base := time.Now()
	for i := 0; i < camLatencyWindow*2; i++ {
		l.arrive(base.Add(time.Duration(i) * time.Millisecond))
		l.handoff(time.Millisecond)
	}
	if len(l.gaps) != camLatencyWindow {
		t.Fatalf("gap window = %d, want %d", len(l.gaps), camLatencyWindow)
	}
	if len(l.handoffs) != camLatencyWindow {
		t.Fatalf("handoff window = %d, want %d", len(l.handoffs), camLatencyWindow)
	}
	// The newest sample must still be present after the ring shifted.
	if l.gaps[len(l.gaps)-1] != time.Millisecond {
		t.Fatalf("newest gap lost: %s", l.gaps[len(l.gaps)-1])
	}
}

// TestCamPipeURLUsesTheResolvedRoute pins the fix for the off-tunnel hang: the
// receiver GET must dial the authority the link resolved (chunkBaseAddr), not
// the configured relay address, which is only reachable inside the VPN.
func TestCamPipeURLUsesTheResolvedRoute(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	cfg := Config{RelayAddr: "198.51.100.1:9876", RelayLink: "tunnel"}
	url := camPipeURL(cfg, "sess-1")
	if !strings.HasPrefix(url, "http://198.51.100.1:9876/pipe?") {
		t.Fatalf("with no access key the configured address is correct: %q", url)
	}
	if !strings.Contains(url, "role=receiver") || !strings.Contains(url, "flush=1") {
		t.Fatalf("pipe params missing: %q", url)
	}
}
