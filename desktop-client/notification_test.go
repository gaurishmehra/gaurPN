package main

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNotifySendArgsEndsOptionsBeforePositionals(t *testing.T) {
	title := "-e" // would be read as an option without the sentinel
	body := `say "hello"`
	args := notifySendArgs(title, body, "", nil)

	if !slices.Contains(args, "--") {
		t.Fatalf("expected the end-of-options sentinel, got %q", args)
	}
	// The sentinel must sit immediately before the title and body.
	if got := args[len(args)-3:]; !slices.Equal(got, []string{"--", title, body}) {
		t.Fatalf("expected [-- title body] at the end, got %q", got)
	}
}

func TestNotifySendArgsCarriesIconAndActions(t *testing.T) {
	args := notifySendArgs("title", "body", "/tmp/icon.png", []string{"1=Reply", "2=Open"})
	want := []string{
		"-a", "gaurPN", "-t", "8000",
		"-i", "/tmp/icon.png",
		"-A", "1=Reply", "-A", "2=Open",
		"--", "title", "body",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestNotifySendArgsForIDReplacesByDefault(t *testing.T) {
	args := notifySendArgsForID("title", "body", "", nil, 8000, 42)
	want := []string{
		"-a", "gaurPN", "-t", "8000",
		"-r", "42",
		"--", "title", "body",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	// A zero id means "do not replace"; approval and URL notifications must
	// stay independent bubbles.
	plain := notifySendArgsForID("title", "body", "", nil, 8000, 0)
	if slices.Contains(plain, "-r") {
		t.Fatalf("zero replace id must omit -r, got %q", plain)
	}
}

func TestNotificationReplaceIDIsStableAndDistinct(t *testing.T) {
	a := notificationReplaceID("android-1", "0|com.whatsapp|1")
	b := notificationReplaceID("android-1", "0|com.whatsapp|1")
	if a != b {
		t.Fatalf("replace id not stable: %d != %d", a, b)
	}
	if a <= 0 {
		t.Fatalf("replace id must be positive, got %d", a)
	}
	if a == notificationReplaceID("android-2", "0|com.whatsapp|1") {
		t.Fatal("different senders must not share a replace id")
	}
	if a == notificationReplaceID("android-1", "0|com.whatsapp|2") {
		t.Fatal("different notification keys must not share a replace id")
	}
}

func TestNotificationInnerCarriesSourceIdentity(t *testing.T) {
	cfg := Config{Name: "Desktop", SenderID: "desktop-1"}
	inner := notificationInner(cfg, "Title", "Body", "", "ZapFast", "com.whatsapp")
	if inner["app"] != "ZapFast" {
		t.Fatalf("app = %q, want ZapFast", inner["app"])
	}
	if inner["package"] != "com.whatsapp" {
		t.Fatalf("package = %q, want com.whatsapp", inner["package"])
	}
	if inner["sender_id"] != "desktop-1" {
		t.Fatalf("sender_id = %q, want desktop-1", inner["sender_id"])
	}
	if inner["event"] != "posted" {
		t.Fatalf("event = %q, want posted", inner["event"])
	}

	plain := notificationInner(cfg, "Title", "Body", "", "", "")
	if _, ok := plain["package"]; ok {
		t.Fatal("a payload without a source package must omit the field")
	}
	if plain["app"] != "Desktop" {
		t.Fatalf("app = %q, want the sender name fallback", plain["app"])
	}
}

func TestEscapeAppleScriptString(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain text", "plain text"},
		{`" & quit & "`, `\" & quit & \"`},
		{`back\slash`, `back\\slash`},
		{`\"`, `\\\"`},
		{"line\nbreak", "line\nbreak"},
	}
	for _, tc := range cases {
		if got := escapeAppleScriptString(tc.in); got != tc.want {
			t.Fatalf("escapeAppleScriptString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// The injection vector must not survive as live AppleScript: every quote
	// is escaped, so the payload stays inside the string literal.
	inert := escapeAppleScriptString(`" & quit & "`)
	if strings.Contains(inert, `" & quit & "`) {
		t.Fatalf("injection vector not neutralized: %q", inert)
	}
	if !strings.Contains(inert, `\"`) {
		t.Fatalf("quotes must be escaped: %q", inert)
	}
}

// notificationEnvelope builds a legacy notification_event envelope with an
// explicit msg_id, sealed the way the Android mirror seals it. sender_id is
// the receiver's own id so the trust filter cannot interfere; from_id carries
// the AAD-bound sender identity.
func notificationEnvelope(t *testing.T, peerKey []byte, cfg Config, fromID, msgID string, ts int64, event string, plaintext []byte) map[string]interface{} {
	t.Helper()
	nonce, err := RandomBytes(12)
	if err != nil {
		t.Fatalf("nonce: %v", err)
	}
	aad := []byte(fmt.Sprintf("notification:%s:%s:%d:%s", fromID, msgID, ts, event))
	ciphertext, err := EncryptClipboard(DeriveNotificationKey(peerKey), nonce, plaintext, aad)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return map[string]interface{}{
		"type":      "notification_event",
		"sender_id": cfg.DeviceID,
		"from_id":   fromID,
		"from_name": "Pixel",
		"msg_id":    msgID,
		"ts":        float64(ts),
		"event":     event,
		"nonce":     base64.StdEncoding.EncodeToString(nonce),
		"data":      base64.StdEncoding.EncodeToString(ciphertext),
	}
}

// TestHandleIncomingNotificationAuthenticatesBeforeDedup pins the replay
// ordering fix on the legacy notification path: an unauthenticated frame must
// fail authentication without consuming its msg_id, a valid frame with that
// id must be processed, and a replay of the valid frame must be dropped. The
// "removed" event returns before any display side effect, keeping the test
// free of notify-send and process scans.
func TestHandleIncomingNotificationAuthenticatesBeforeDedup(t *testing.T) {
	peerKey := []byte("peer-key-material")
	cfg := Config{DeviceID: "desktop-1", Notifications: true}
	msgID := "notif-poison-1"
	now := time.Now().UnixMilli()

	savedGuard := replayGuard
	replayGuard = NewReplayGuard()
	t.Cleanup(func() { replayGuard = savedGuard })

	garbage := notificationEnvelope(t, peerKey, cfg, "phone-1", msgID, now, "removed", []byte("{}"))
	garbage["data"] = "aW52YWxpZA=="
	out := captureLog(func() {
		handleIncomingNotification(cfg, peerKey, nil, garbage)
	})
	if !contains(out, "Authentication failed") {
		t.Fatalf("an unauthenticated frame must fail authentication, got: %s", out)
	}
	if contains(out, "Dropped replayed") {
		t.Fatalf("an unauthenticated frame must not reach the replay guard, got: %s", out)
	}

	// A valid frame with the same msg_id is processed silently (the removed
	// event returns before display): it must not be dropped as a replay,
	// which proves the garbage frame did not poison the id.
	valid := notificationEnvelope(t, peerKey, cfg, "phone-1", msgID, now, "removed", []byte("{}"))
	out = captureLog(func() {
		handleIncomingNotification(cfg, peerKey, nil, valid)
	})
	if contains(out, "Dropped replayed") {
		t.Fatalf("the valid frame must not be dropped as a replay, got: %s", out)
	}
	if contains(out, "Authentication failed") {
		t.Fatalf("the valid frame must authenticate, got: %s", out)
	}

	// A replay of the valid frame is dropped as a duplicate, which also
	// proves the first valid delivery consumed the id past the guard.
	out = captureLog(func() {
		handleIncomingNotification(cfg, peerKey, nil, valid)
	})
	if !contains(out, "Dropped replayed notification") {
		t.Fatalf("a replayed valid frame must be dropped, got: %s", out)
	}
}

// TestNotifySessionUsesUniqueBoundedConnectionIDs pins the sibling one-shot
// path: concurrent notifications must not share the old stable "-out" socket
// id, while their payloads keep the full stable SenderID.
func TestNotifySessionUsesUniqueBoundedConnectionIDs(t *testing.T) {
	f := newFakeRelay(t)
	cfg := Config{
		RelayAddr: f.URL,
		TokenFile: writeClusterToken(t, t.TempDir(), f.Token),
		DeviceID:  strings.Repeat("d", 64),
		Name:      "Desktop",
	}
	first, firstClient, _ := notifySession(cfg)
	defer firstClient.conn.Close()
	second, secondClient, _ := notifySession(cfg)
	defer secondClient.conn.Close()
	waitFor(t, 5*time.Second, func() bool { return len(f.wsDeviceIDSnapshot()) >= 2 })

	if first.DeviceID == second.DeviceID {
		t.Fatalf("concurrent notifications share relay id %q", first.DeviceID)
	}
	for _, got := range []Config{first, second} {
		if got.SenderID != cfg.DeviceID {
			t.Fatalf("SenderID = %q, want the full stable id", got.SenderID)
		}
		if len(got.DeviceID) > 64 {
			t.Fatalf("connection id %q exceeds the relay's 64-character limit", got.DeviceID)
		}
	}
}
