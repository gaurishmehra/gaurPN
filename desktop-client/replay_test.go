package main

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"
)

func TestReplayGuardRejectsDuplicateMsgID(t *testing.T) {
	g := NewReplayGuard()
	now := time.Now().UnixMilli()
	if !g.Allow("text", "msg-1", now) {
		t.Fatal("first delivery must be allowed")
	}
	if g.Allow("text", "msg-1", now) {
		t.Fatal("a duplicate msg_id must be rejected")
	}
	if !g.Allow("text", "msg-2", now) {
		t.Fatal("a new msg_id must be allowed")
	}
}

func TestReplayGuardEvictsOldestAtCapacity(t *testing.T) {
	g := NewReplayGuard()
	g.now = func() int64 { return 1_000_000 }
	for i := 0; i < replayCapacity+1; i++ {
		if !g.Allow("text", fmt.Sprintf("msg-%d", i), 0) {
			t.Fatalf("insert %d must be allowed", i)
		}
	}
	// Ids in the middle of the flood are still remembered.
	if !g.Seen("msg-1000") {
		t.Fatal("recent ids must still be remembered")
	}
	// The oldest id was evicted, so it counts as new again...
	if g.Seen("msg-0") {
		t.Fatal("the oldest id must have been evicted after replayCapacity+1 inserts")
	}
	// ...and is now recorded once more.
	if !g.Seen("msg-0") {
		t.Fatal("after eviction the id must count as new")
	}
}

func TestReplayGuardMediaCommandFreshness(t *testing.T) {
	g := NewReplayGuard()
	// Pin the guard's clock: the boundary case must evaluate exactly, not
	// race the millisecond tick between this test's now and Fresh's own
	// time.Now (the same fake-clock pattern as the eviction test below).
	now := int64(1_000_000)
	g.now = func() int64 { return now }

	cases := []struct {
		name string
		kind string
		ts   int64
		want bool
	}{
		{"fresh media command", "media_command", now, true},
		{"media command at the boundary", "media_command", now - mediaCommandFreshnessMs, true},
		{"media command past the window", "media_command", now - mediaCommandFreshnessMs - 1, false},
		{"media command without a timestamp", "media_command", 0, false},
		{"future-dated media command", "media_command", now + time.Hour.Milliseconds(), true},
		{"old text has no freshness window", "text", now - time.Hour.Milliseconds(), true},
		{"old notification has no freshness window", "notification", now - time.Hour.Milliseconds(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := g.Fresh(tc.kind, tc.ts); got != tc.want {
				t.Fatalf("Fresh(%q, %d) = %v, want %v", tc.kind, tc.ts, got, tc.want)
			}
		})
	}
}

func TestReplayGuardFreshMediaCommandAllowedAndStaleRejected(t *testing.T) {
	g := NewReplayGuard()
	now := time.Now().UnixMilli()
	if !g.Allow("media_command", "cmd-fresh", now) {
		t.Fatal("a fresh media command must be accepted")
	}
	if g.Allow("media_command", "cmd-stale", now-mediaCommandFreshnessMs-1) {
		t.Fatal("a media command older than 30 seconds must be rejected")
	}
}

func TestReplayGuardAllowsMissingMsgID(t *testing.T) {
	g := NewReplayGuard()
	now := time.Now().UnixMilli()
	if !g.Allow("text", "", now) {
		t.Fatal("a missing msg_id must be allowed for legacy senders")
	}
	if !g.Allow("text", "", now) {
		t.Fatal("a missing msg_id is always allowed (legacy path)")
	}
	// The empty id is never recorded, so it cannot poison real ids.
	if !g.Allow("text", "msg-real", now) {
		t.Fatal("a real msg_id must still be allowed")
	}
}

// textEnvelope builds a legacy text_message envelope with an explicit msg_id
// and plaintext, sealed the way runSendText seals it. sender_id is the
// receiver's own id so the trust filter (which reads the user's real config)
// cannot interfere; from_id carries the AAD-bound sender identity.
func textEnvelope(t *testing.T, peerKey []byte, cfg Config, fromID, msgID string, ts int64, kind string, plaintext []byte) map[string]interface{} {
	t.Helper()
	nonce, err := RandomBytes(12)
	if err != nil {
		t.Fatalf("nonce: %v", err)
	}
	aad := []byte(fmt.Sprintf("text:%s:%s:%d:%s", fromID, msgID, ts, kind))
	ciphertext, err := EncryptClipboard(DeriveTextKey(peerKey), nonce, plaintext, aad)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return map[string]interface{}{
		"type":      "text_message",
		"v":         float64(1),
		"sender_id": cfg.DeviceID,
		"from_id":   fromID,
		"from_name": "Pixel",
		"msg_id":    msgID,
		"ts":        float64(ts),
		"kind":      kind,
		"nonce":     base64.StdEncoding.EncodeToString(nonce),
		"data":      base64.StdEncoding.EncodeToString(ciphertext),
	}
}

// TestHandleIncomingTextAuthenticatesBeforeDedup pins the replay-ordering
// fix on the legacy text path: an unauthenticated frame must fail the seal
// check without consuming its msg_id, a valid frame with that same id must
// still be processed, and a replay of the valid frame must be dropped.
func TestHandleIncomingTextAuthenticatesBeforeDedup(t *testing.T) {
	peerKey := []byte("peer-key-material")
	cfg := Config{DeviceID: "desktop-1"}
	msgID := "text-poison-1"
	now := time.Now().UnixMilli()

	// An unauthenticated frame carrying msg_id fails authentication and must
	// not reach the replay guard.
	garbage := textEnvelope(t, peerKey, cfg, "phone-1", msgID, now, "text", []byte("hello"))
	garbage["data"] = "aW52YWxpZA==" // valid base64, invalid ciphertext
	out := captureLog(func() {
		handleIncomingText(cfg, peerKey, garbage)
	})
	if !contains(out, "Authentication failed") {
		t.Fatalf("an unauthenticated frame must fail authentication, got: %s", out)
	}
	if contains(out, "Dropped replayed") {
		t.Fatalf("an unauthenticated frame must not reach the replay guard, got: %s", out)
	}

	// A valid frame with the same msg_id is processed: the garbage frame did
	// not poison the id. An empty plaintext exits applyIncomingText before
	// any clipboard or notification side effect.
	valid := textEnvelope(t, peerKey, cfg, "phone-1", msgID, now, "text", nil)
	out = captureLog(func() {
		handleIncomingText(cfg, peerKey, valid)
	})
	if !contains(out, "Rejecting invalid text message") {
		t.Fatalf("a valid frame with an unpoisoned msg_id must reach the apply path, got: %s", out)
	}
	if contains(out, "Dropped replayed") {
		t.Fatalf("the valid frame must not be dropped as a replay, got: %s", out)
	}

	// A replay of the valid frame is dropped as a duplicate.
	out = captureLog(func() {
		handleIncomingText(cfg, peerKey, valid)
	})
	if !contains(out, "Dropped replayed text message") {
		t.Fatalf("a replayed valid frame must be dropped, got: %s", out)
	}
}
