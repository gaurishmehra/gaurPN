package main

import (
	"strings"
	"testing"
	"time"
)

func TestCamLatencyReportMedianAndRateLimit(t *testing.T) {
	l := &camLatency{clockOffsetValid: true, clockRttMs: 40}
	base := time.UnixMilli(1_700_000_000_000)
	for index := 0; index < 10; index++ {
		l.encodeDelays = append(l.encodeDelays, time.Duration(index*10)*time.Millisecond)
	}
	delayMs, rttMs, ok := l.latencyReport(base)
	if !ok || delayMs != 40 || rttMs != 40 {
		t.Fatalf("first report = %d/%d/%v, want 40/40/true", delayMs, rttMs, ok)
	}
	l.encodeDelays = append(l.encodeDelays, time.Second)
	if _, _, ok := l.latencyReport(base.Add(time.Second)); ok {
		t.Fatal("report ignored the two-second rate limit")
	}
	delayMs, _, ok = l.latencyReport(base.Add(2 * time.Second))
	if !ok || delayMs != 50 {
		t.Fatalf("stable delay was not reported: %d/%v", delayMs, ok)
	}
	for index := 0; index < 10; index++ {
		l.encodeDelays = append(l.encodeDelays, 2*time.Second)
	}
	delayMs, _, ok = l.latencyReport(base.Add(4 * time.Second))
	if !ok || delayMs < 100 {
		t.Fatalf("changed delay was not reported: %d/%v", delayMs, ok)
	}
}

func TestCamLatencyReportRequiresSyncAndSamples(t *testing.T) {
	l := &camLatency{}
	if _, _, ok := l.latencyReport(time.Now()); ok {
		t.Fatal("report succeeded without clock sync")
	}
	l.clockOffsetValid = true
	if _, _, ok := l.latencyReport(time.Now()); ok {
		t.Fatal("report succeeded without enough samples")
	}
}

func TestCamCongestionReportIsImmediateAndBounded(t *testing.T) {
	l := &camLatency{clockOffsetValid: true, clockRttMs: 40, encodeDelays: []time.Duration{time.Second}}
	base := time.UnixMilli(1_700_000_000_000)
	if _, _, ok := l.congestionReport(base, 399*time.Millisecond); ok {
		t.Fatal("below-threshold frame produced a congestion report")
	}
	delayMs, rttMs, ok := l.congestionReport(base, 400*time.Millisecond)
	if !ok || delayMs != 400 || rttMs != 40 {
		t.Fatalf("first congestion report = %d/%d/%v, want 400/40/true", delayMs, rttMs, ok)
	}
	if _, _, ok := l.congestionReport(base.Add(100*time.Millisecond), 2*time.Second); ok {
		t.Fatal("congestion report ignored its rate limit")
	}
	delayMs, _, ok = l.congestionReport(base.Add(500*time.Millisecond), 2*time.Second)
	if !ok || delayMs != 2000 {
		t.Fatalf("later congestion report = %d/%v, want 2000/true", delayMs, ok)
	}
	if _, _, ok := l.latencyReport(base.Add(500 * time.Millisecond)); ok {
		t.Fatal("immediate report did not share the periodic report deadline")
	}
}

func TestCamCongestionReportRequiresSync(t *testing.T) {
	l := &camLatency{encodeDelays: []time.Duration{time.Second}}
	if _, _, ok := l.congestionReport(time.Now(), time.Second); ok {
		t.Fatal("congestion report succeeded without clock sync")
	}
}

func TestCamLatencyControlWire(t *testing.T) {
	cam := &camSession{
		sess:      &requesterSession{requesterID: "reqdev-1234"},
		profile:   cameraProfile,
		requestID: "req-0011223344556677",
		sessionID: strings.Repeat("a", 64),
	}
	ctl, err := newCamLatencyControl(cam, 700, 40)
	if err != nil {
		t.Fatal(err)
	}
	parsed, ok := parseCamControl(ctl.inner())
	if !ok || parsed.action != "latency" || parsed.delayMs != 700 || parsed.rttMs != 40 {
		t.Fatalf("latency control = %+v, ok=%v", parsed, ok)
	}
	if _, err := newCamLatencyControl(cam, 0, 40); err == nil {
		t.Fatal("zero delay was accepted")
	}
	if _, err := newCamLatencyControl(cam, 700, 0); err == nil {
		t.Fatal("zero RTT was accepted")
	}
	misplaced := ctl.inner()
	misplaced["action"] = "stop"
	if _, ok := parseCamControl(misplaced); ok {
		t.Fatal("latency fields were accepted on stop")
	}
}
