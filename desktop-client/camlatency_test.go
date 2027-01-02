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

func TestCamLatencyTimestampMetrics(t *testing.T) {
	l := &camLatency{clockOffsetValid: true}
	base := time.UnixMilli(1_700_000_001_000)
	for index, offset := range []int64{0, 33, 66} {
		at := base.Add(time.Duration(offset) * time.Millisecond)
		l.arrive(at)
		l.timestamp(at, &liveTimestamp{
			encodeUnixMs:  at.UnixMilli() - int64(40+index*10),
			captureUnixMs: at.UnixMilli() - int64(90+index*30),
			captureValid:  true,
		})
	}
	line := l.line()
	if !strings.Contains(line, "encode p50=50ms p95=50ms") {
		t.Fatalf("encode metrics missing: %q", line)
	}
	if !strings.Contains(line, "capture p50=120ms p95=120ms") {
		t.Fatalf("capture metrics missing: %q", line)
	}
}

func TestCamLatencyMonotonicIgnoresWallClockSteps(t *testing.T) {
	l := &camLatency{clockOffsetValid: true}
	base := time.UnixMilli(1_700_000_001_000)
	l.timestamp(base, &liveTimestamp{
		encodeUnixMs: base.UnixMilli() - 100, encodeMonotonicUs: 1_000_000,
		captureUnixMs: base.UnixMilli() - 200, presentationUs: 900_000, captureValid: true, version: 2,
	})
	secondAt := base.Add(time.Millisecond)
	l.timestamp(secondAt, &liveTimestamp{
		encodeUnixMs: secondAt.UnixMilli() + 5_000, encodeMonotonicUs: 1_001_000,
		captureUnixMs: secondAt.UnixMilli() + 5_000, presentationUs: 901_000, captureValid: true, version: 2,
	})
	if got := l.encodeDelays[1]; got != 100*time.Millisecond {
		t.Fatalf("encode delay changed after wall-clock step: %s", got)
	}
	if got := l.captureDelays[1]; got != 200*time.Millisecond {
		t.Fatalf("capture delay changed after wall-clock step: %s", got)
	}
}

func TestCamLatencyEmittedMetricsTrackPlayerOnly(t *testing.T) {
	l := &camLatency{encodeDelays: []time.Duration{2 * time.Second, 2 * time.Second}}
	base := time.UnixMilli(1_700_000_000_000)
	l.emitted(base, 40*time.Millisecond, true)
	l.emitted(base.Add(33*time.Millisecond), 50*time.Millisecond, true)
	l.emitted(base.Add(566*time.Millisecond), 2*time.Second, false)
	if len(l.emittedEncodeDelays) != 2 {
		t.Fatalf("emitted window = %d samples, want 2", len(l.emittedEncodeDelays))
	}
	l.arrive(base)
	l.arrive(base.Add(33 * time.Millisecond))
	l.arrive(base.Add(66 * time.Millisecond))
	line := l.line()
	if !strings.Contains(line, "emitted encode p50=40ms p95=40ms max=50ms") {
		t.Fatalf("emitted metrics include a dropped frame or are missing: %q", line)
	}
	if emitted := l.emittedLine(); !strings.Contains(emitted, "max=533ms") || !strings.Contains(emitted, "1 stalls") {
		t.Fatalf("emitted gap metrics missed the player freeze: %q", emitted)
	}
}

func TestCamLatencyTimestampDoesNotReuseAnOlderDelay(t *testing.T) {
	l := &camLatency{clockOffsetValid: true}
	at := time.UnixMilli(1_700_000_001_000)
	if delay, ok := l.timestamp(at, &liveTimestamp{encodeUnixMs: at.UnixMilli() - 40}); !ok || delay != 40*time.Millisecond {
		t.Fatalf("first timestamp = %s/%v, want 40ms/true", delay, ok)
	}
	if delay, ok := l.timestamp(at.Add(33*time.Millisecond), &liveTimestamp{encodeUnixMs: 1}); ok {
		t.Fatalf("invalid timestamp reused an older delay: %s/true", delay)
	}
}

func TestCamLatencyRejectsImplausibleClockValues(t *testing.T) {
	l := &camLatency{clockOffsetValid: true}
	at := time.UnixMilli(1_700_000_001_000)
	l.timestamp(at, &liveTimestamp{encodeUnixMs: 1, captureUnixMs: 1, captureValid: true})
	if len(l.encodeDelays) != 0 || len(l.captureDelays) != 0 {
		t.Fatalf("implausible clock values entered the windows: %+v", l)
	}
}
