package main

import (
	"strings"
	"testing"
	"time"
)

func TestComputeClockSync(t *testing.T) {
	sample, ok := computeClockSync(1_000, 1_120, 1_150, 1_070)
	if !ok {
		t.Fatal("valid clock sync was rejected")
	}
	if sample.offsetMs != 100 || sample.rttMs != 40 {
		t.Fatalf("sample = %+v, want offset 100 ms and RTT 40 ms", sample)
	}
}

func TestComputeClockSyncRejectsImpossibleReplies(t *testing.T) {
	for _, args := range [][4]int64{
		{1_000, 1_120, 1_150, 900},
		{1_000, 1_120, 1_100, 1_070},
		{1_000, 1_120, 1_150, 20_000},
	} {
		if _, ok := computeClockSync(args[0], args[1], args[2], args[3]); ok {
			t.Fatalf("impossible reply accepted: %v", args)
		}
	}
}

func TestCamControlPingPongWire(t *testing.T) {
	cam := &camSession{
		sess:      &requesterSession{requesterID: "reqdev-1234"},
		profile:   cameraProfile,
		requestID: "req-0011223344556677",
		sessionID: strings.Repeat("a", 64),
	}
	ping := newCamPing(cam, 1_000).inner()
	parsedPing, ok := parseCamControl(ping)
	if !ok || parsedPing.action != "ping" || parsedPing.requesterID != "reqdev-1234" || parsedPing.ts != 1_000 {
		t.Fatalf("ping = %+v, ok=%v", parsedPing, ok)
	}

	pong := map[string]interface{}{
		"request_id": cam.requestID, "session_id": cam.sessionID, "action": "pong",
		"ts": int64(1_200), "echo_ts": int64(1_000), "received_ts": int64(1_100),
		"requester_id": "reqdev-1234",
	}
	parsedPong, ok := parseCamControl(pong)
	if !ok || parsedPong.action != "pong" || parsedPong.echoTs != 1_000 || parsedPong.receivedTs != 1_100 || parsedPong.ts != 1_200 {
		t.Fatalf("pong = %+v, ok=%v", parsedPong, ok)
	}

	badPing := newCamPing(cam, 1_000).inner()
	delete(badPing, "requester_id")
	if _, ok := parseCamControl(badPing); ok {
		t.Fatal("ping without a requester was accepted")
	}
	badPong := map[string]interface{}{
		"request_id": cam.requestID, "session_id": cam.sessionID, "action": "pong",
		"ts": int64(1_200), "echo_ts": int64(1_000),
	}
	if _, ok := parseCamControl(badPong); ok {
		t.Fatal("pong without received_ts was accepted")
	}
}

func TestCamLatencyRequiresClockSync(t *testing.T) {
	l := &camLatency{}
	at := time.UnixMilli(1_700_000_001_000)
	l.timestamp(at, &liveTimestamp{
		encodeUnixMs:  at.UnixMilli() - 40,
		captureUnixMs: at.UnixMilli() - 90,
		captureValid:  true,
	})
	if len(l.encodeDelays) != 0 || len(l.captureDelays) != 0 {
		t.Fatal("unsynchronized timestamps were reported as absolute latency")
	}
}
