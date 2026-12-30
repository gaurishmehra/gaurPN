package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// stubCapture points the capture seam at fixed bytes for the duration of one
// test and returns a function that reports the backend it claimed.
func stubCapture(t *testing.T, data []byte, err error) {
	t.Helper()
	previous := captureScreen
	captureScreen = func() ([]byte, string, error) {
		return data, "stub", err
	}
	t.Cleanup(func() { captureScreen = previous })
}

// stubSend records what the handler tried to hand to the transfer path.
func stubSend(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	previous := sendScreenshot
	sendScreenshot = func(cfg Config, targetID, path string) error {
		info, statErr := os.Stat(path)
		size := int64(-1)
		if statErr == nil {
			size = info.Size()
		}
		calls = append(calls, targetID+":"+itoa(size))
		return nil
	}
	t.Cleanup(func() { sendScreenshot = previous })
	return &calls
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	if negative {
		return "-" + string(digits)
	}
	return string(digits)
}

// errNoDisplay stands in for a capture failure in tests.
var errNoDisplay = errors.New("no display")

// tinyPNG is a valid PNG signature followed by filler. The handler only checks
// the signature and the size bounds, which is exactly the contract a capture
// tool has to meet.
func tinyPNG() []byte {
	out := append([]byte(nil), pngMagic...)
	return append(out, []byte("IHDR-payload")...)
}

func screenshotRequest(requesterID string) map[string]interface{} {
	return map[string]interface{}{
		"request_id":     "req-0123456789abcdef",
		"requester_id":   requesterID,
		"origin_id":      requesterID,
		"requester_name": "Pixel",
		"target_id":      flowDesktopID,
		"ts":             time.Now().UnixMilli(),
	}
}

func TestScreenshotFlowSendsACaptureToATrustedDevice(t *testing.T) {
	commandFlowFixture(t, "")
	client, _, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	calls := stubSend(t)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID, Name: "Lilac"},
		flowPeerKey, client, screenshotRequest(flowTrustedID))

	if len(*calls) != 1 {
		t.Fatalf("sendScreenshot called %d times, want 1", len(*calls))
	}
	want := flowTrustedID + ":"
	if !strings.HasPrefix((*calls)[0], want) {
		t.Fatalf("capture went to %q, want it addressed to %q", (*calls)[0], flowTrustedID)
	}
	if strings.HasSuffix((*calls)[0], ":-1") {
		t.Fatal("the staged capture did not exist when it was handed to the transfer path")
	}
}

func TestScreenshotFlowRefusesUntrustedDevice(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	calls := stubSend(t)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID},
		flowPeerKey, client, screenshotRequest(flowUntrustedID))

	if len(*calls) != 0 {
		t.Fatal("an untrusted device must never receive a capture")
	}
	reply := awaitReply(t, replies)
	if reply.Kind != "request_declined" {
		t.Fatalf("kind = %q, want a sealed refusal", reply.Kind)
	}
	if inner := reply.open(t); inner["reason"] != "not_allowed" {
		t.Fatalf("reason = %v, want not_allowed", inner["reason"])
	}
}

func TestScreenshotFlowDeclinesWhenCaptureFails(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, nil, errNoDisplay)
	calls := stubSend(t)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID},
		flowPeerKey, client, screenshotRequest(flowTrustedID))

	if len(*calls) != 0 {
		t.Fatal("a failed capture must not produce a send")
	}
	reply := awaitReply(t, replies)
	if inner := reply.open(t); inner["reason"] != "unsupported" {
		t.Fatalf("reason = %v, want unsupported when nothing can capture", inner["reason"])
	}
}

func TestScreenshotFlowRejectsNonPNG(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, []byte("GIF89a not a screenshot"), nil)
	calls := stubSend(t)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID},
		flowPeerKey, client, screenshotRequest(flowTrustedID))

	if len(*calls) != 0 {
		t.Fatal("a non-PNG capture must not be sent")
	}
	if inner := awaitReply(t, replies).open(t); inner["reason"] != "unsupported" {
		t.Fatalf("reason = %v, want unsupported", inner["reason"])
	}
}

func TestScreenshotFlowIgnoresAnotherDevicesRequest(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	calls := stubSend(t)

	inner := screenshotRequest(flowTrustedID)
	inner["target_id"] = "some-other-desktop"
	handleIncomingScreenshot(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner)

	if len(*calls) != 0 {
		t.Fatal("a request for another device must not be served")
	}
	select {
	case reply := <-replies:
		t.Fatalf("expected silence, got %+v", reply)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestScreenshotFlowIgnoresSelfAddressedRequest(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	calls := stubSend(t)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID},
		flowPeerKey, client, screenshotRequest(flowDesktopID))

	if len(*calls) != 0 {
		t.Fatal("a self-addressed request must not capture")
	}
	select {
	case reply := <-replies:
		t.Fatalf("expected silence, got %+v", reply)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestScreenshotFlowRateLimits(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	calls := stubSend(t)
	previousLimiter := screenshotLimiter
	t.Cleanup(func() { screenshotLimiter = previousLimiter })
	screenshotLimiter = newCommandRateLimiter(time.Minute)

	handleIncomingScreenshot(Config{DeviceID: flowDesktopID},
		flowPeerKey, client, screenshotRequest(flowTrustedID))
	// A second request with a fresh id inside the cooldown.
	inner := screenshotRequest(flowTrustedID)
	inner["request_id"] = "req-fedcba9876543210"
	handleIncomingScreenshot(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner)

	if len(*calls) != 1 {
		t.Fatalf("captures = %d, want 1 inside the cooldown", len(*calls))
	}
	if inner := awaitReply(t, replies).open(t); inner["reason"] != "busy" {
		t.Fatalf("reason = %v, want busy", inner["reason"])
	}
}

func TestValidatePNGRejectsShortAndLargeInput(t *testing.T) {
	if err := validatePNG([]byte("not a png")); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if err := validatePNG(pngMagic); err != nil {
		t.Fatalf("a bare signature is a valid (if useless) PNG: %v", err)
	}
	big := make([]byte, screenshotMaxBytes+1)
	copy(big, pngMagic)
	if err := validatePNG(big); err == nil {
		t.Fatal("an oversized capture must be rejected")
	}
}

// TestCaptureScreenProducesAPNG exercises the real backend. It only runs when
// a display exists, because CI has none.
func TestCaptureScreenProducesAPNG(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
		t.Skip("no display in this environment")
	}
	data, backend, err := captureScreenNow()
	if err != nil {
		t.Skipf("no working capture backend here: %v", err)
	}
	if err := validatePNG(data); err != nil {
		t.Fatalf("%s produced an invalid capture: %v", backend, err)
	}
	if len(data) < 1024 {
		t.Fatalf("%s produced only %d bytes, which is not a screen", backend, len(data))
	}
	t.Logf("captured %d bytes with %s", len(data), backend)
}

// sealRequestEnvelope seals a legacy "request" envelope around the given
// inner payload — the shape runScreenshot and runCam produce on the wire.
func sealRequestEnvelope(t *testing.T, inner map[string]interface{}) map[string]interface{} {
	t.Helper()
	envelope, err := sealEnvelope(flowPeerKey, flowDesktopID, "request", inner)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return envelope
}

// channelSendStub replaces the sendScreenshot seam with a channel send so a
// test can synchronize with the handler goroutine the sealed dispatch spawns,
// without polling shared state (which would race under -race).
func channelSendStub(t *testing.T) <-chan string {
	t.Helper()
	sent := make(chan string, 1)
	previous := sendScreenshot
	sendScreenshot = func(cfg Config, targetID, path string) error {
		sent <- targetID
		return nil
	}
	t.Cleanup(func() { sendScreenshot = previous })
	return sent
}

// TestSealedDispatchRoutesScreenshotInnerKind pins the dispatch fix end to
// end through handleIncomingSealed: a legacy "request" envelope whose inner
// kind is "screenshot" — the shape runScreenshot puts on the wire — must
// reach the trust-gated screenshot handler, not the legacy decline path.
func TestSealedDispatchRoutesScreenshotInnerKind(t *testing.T) {
	commandFlowFixture(t, "")
	client, _, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	sent := channelSendStub(t)

	inner := screenshotRequest(flowTrustedID)
	inner["kind"] = "screenshot"
	handleIncomingSealed(Config{DeviceID: flowDesktopID, Name: "Lilac"}, "", flowPeerKey, client, nil, nil,
		sealRequestEnvelope(t, inner))

	select {
	case target := <-sent:
		if target != flowTrustedID {
			t.Fatalf("capture addressed to %q, want %q", target, flowTrustedID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a sealed request with inner kind screenshot must reach the screenshot handler")
	}
}

// TestSealedDispatchDeclinesOtherLegacyRequestKinds pins the other half of
// the dispatch fix: legacy "request" envelopes with any other inner kind
// (camera, picker, or none) must still be declined "unsupported" and must
// never reach the capture path.
func TestSealedDispatchDeclinesOtherLegacyRequestKinds(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubCapture(t, tinyPNG(), nil)
	sent := channelSendStub(t)

	for _, kind := range []string{"camera", "picker", ""} {
		inner := screenshotRequest(flowTrustedID)
		if kind != "" {
			inner["kind"] = kind
		}
		handleIncomingSealed(Config{DeviceID: flowDesktopID, Name: "Lilac"}, "", flowPeerKey, client, nil, nil,
			sealRequestEnvelope(t, inner))
		reply := awaitReply(t, replies)
		if reply.Kind != "request_declined" {
			t.Fatalf("inner kind %q: reply kind = %q, want request_declined", kind, reply.Kind)
		}
		if reason := reply.open(t)["reason"]; reason != "unsupported" {
			t.Fatalf("inner kind %q: reason = %v, want unsupported", kind, reason)
		}
	}
	select {
	case target := <-sent:
		t.Fatalf("a non-screenshot legacy request must not capture, got a send to %q", target)
	case <-time.After(300 * time.Millisecond):
	}
}
