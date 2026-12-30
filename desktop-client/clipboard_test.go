package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"testing"
	"time"
)

func TestClipboardCryptoRoundTrip(t *testing.T) {
	peerKey := bytes.Repeat([]byte{7}, 32)
	key := DeriveClipboardKey(peerKey)
	nonce := bytes.Repeat([]byte{3}, 12)
	plaintext := []byte("hello clipboard")
	aad := []byte("clipboard:dev:msg:1:text:text/plain")

	ciphertext, err := EncryptClipboard(key, nonce, plaintext, aad)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	got, err := DecryptClipboard(key, nonce, ciphertext, aad)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round trip mismatch: got %q want %q", got, plaintext)
	}

	if _, err := DecryptClipboard(key, nonce, ciphertext, []byte("wrong aad")); err == nil {
		t.Fatal("expected authentication failure with wrong AAD")
	}
}

func TestClipboardHashIncludesKindAndMime(t *testing.T) {
	data := []byte("same bytes")
	textHash := clipboardHash("text", "text/plain", data)
	imageHash := clipboardHash("image", "image/png", data)
	if textHash == imageHash {
		t.Fatal("hash must include kind and mime")
	}
	if textHash != clipboardHash("text", "text/plain", data) {
		t.Fatal("hash must be deterministic")
	}
}

// clipboardEnvelope builds a legacy clipboard_update envelope with an
// explicit msg_id, sealed the way sendClipboardPayload seals it.
func clipboardEnvelope(t *testing.T, peerKey []byte, fromID, msgID string, ts int64, kind, mime string, plaintext []byte) map[string]interface{} {
	t.Helper()
	nonce, err := RandomBytes(12)
	if err != nil {
		t.Fatalf("nonce: %v", err)
	}
	aad := []byte(fmt.Sprintf("clipboard:%s:%s:%d:%s:%s", fromID, msgID, ts, kind, mime))
	ciphertext, err := EncryptClipboard(DeriveClipboardKey(peerKey), nonce, plaintext, aad)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return map[string]interface{}{
		"type":      "clipboard_update",
		"from_id":   fromID,
		"from_name": "Pixel",
		"msg_id":    msgID,
		"ts":        float64(ts),
		"kind":      kind,
		"mime":      mime,
		"nonce":     base64.StdEncoding.EncodeToString(nonce),
		"data":      base64.StdEncoding.EncodeToString(ciphertext),
	}
}

// TestHandleIncomingClipboardDedupsAfterAuthentication pins the clipboard
// replay fix: dedup and ordering happen only after the payload
// authenticates, so an unauthenticated frame cannot poison a msg_id, a valid
// frame with that id is processed, and a replay of the valid frame is
// dropped. Oversized plaintext exits before writeClipboard, keeping the test
// free of clipboard side effects.
func TestHandleIncomingClipboardDedupsAfterAuthentication(t *testing.T) {
	peerKey := bytes.Repeat([]byte{7}, 32)
	cfg := Config{DeviceID: "desktop-1"}
	msgID := "clip-poison-1"
	now := time.Now().UnixMilli()
	big := make([]byte, 1024*1024+1) // over the 1 MiB text cap

	// Isolate the global clipboard ordering state and replay guard.
	clipboardStateMu.Lock()
	savedTs, savedHash := clipboardLastTs, clipboardLastHash
	clipboardLastTs, clipboardLastHash = 0, ""
	clipboardStateMu.Unlock()
	t.Cleanup(func() {
		clipboardStateMu.Lock()
		clipboardLastTs, clipboardLastHash = savedTs, savedHash
		clipboardStateMu.Unlock()
	})
	savedGuard := replayGuard
	replayGuard = NewReplayGuard()
	t.Cleanup(func() { replayGuard = savedGuard })

	// An unauthenticated frame carrying msg_id fails authentication and must
	// not consume the id.
	garbage := clipboardEnvelope(t, peerKey, "phone-1", msgID, now, "text", "text/plain", big)
	garbage["data"] = "aW52YWxpZA=="
	out := captureLog(func() {
		handleIncomingClipboard(cfg, peerKey, garbage)
	})
	if !contains(out, "Authentication failed") {
		t.Fatalf("an unauthenticated frame must fail authentication, got: %s", out)
	}
	if contains(out, "Dropped replayed") {
		t.Fatalf("an unauthenticated frame must not reach the replay guard, got: %s", out)
	}

	// A valid frame with the same msg_id passes dedup and reaches the size
	// check: the garbage frame did not poison the id.
	valid := clipboardEnvelope(t, peerKey, "phone-1", msgID, now, "text", "text/plain", big)
	out = captureLog(func() {
		handleIncomingClipboard(cfg, peerKey, valid)
	})
	if !contains(out, "Rejecting oversized text clipboard") {
		t.Fatalf("a valid frame with an unpoisoned msg_id must pass dedup, got: %s", out)
	}
	if contains(out, "Dropped replayed clipboard") {
		t.Fatalf("the valid frame must not be dropped as a replay, got: %s", out)
	}

	// A replay of the valid frame is dropped as a duplicate.
	out = captureLog(func() {
		handleIncomingClipboard(cfg, peerKey, valid)
	})
	if !contains(out, "Dropped replayed clipboard") {
		t.Fatalf("a replayed valid frame must be dropped, got: %s", out)
	}
}
