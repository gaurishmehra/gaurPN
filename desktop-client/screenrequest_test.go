package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func testScreenRequest(requestID, requesterID, originID string, expiresTs int64) map[string]interface{} {
	return map[string]interface{}{
		"request_id":     requestID,
		"requester_id":   requesterID,
		"origin_id":      originID,
		"requester_name": "Pixel",
		"target_id":      flowDesktopID,
		"kind":           "screen",
		"expires_ts":     expiresTs,
		"grant":          ComputeRequestGrant(flowPeerKey, requestID, requesterID, flowDesktopID, expiresTs),
		"ts":             time.Now().UnixMilli(),
	}
}

func stubScreenConsent(t *testing.T, prompt func(context.Context, string) (bool, error)) {
	t.Helper()
	previous := screenConsentPrompt
	screenConsentPrompt = prompt
	t.Cleanup(func() { screenConsentPrompt = previous })
}

func stubScreenSender(t *testing.T, sender func(context.Context, Config, []byte, string, func()) error) {
	t.Helper()
	previous := screenSender
	screenSender = sender
	t.Cleanup(func() { screenSender = previous })
	previousNotify := screenNotifyUser
	screenNotifyUser = func(string, string) {}
	t.Cleanup(func() { screenNotifyUser = previousNotify })
}

func TestScreenCaptureRegistrySerializesAndBindsStop(t *testing.T) {
	registry := newScreenCaptureRegistry()
	run, ok := registry.reserve("req-0123456789abcdef", "requester", "trusted", "session")
	if !ok {
		t.Fatal("first capture was not reserved")
	}
	if _, ok := registry.reserve("req-fedcba9876543210", "other", "other", "other-session"); ok {
		t.Fatal("a second capture was allowed while the first was pending")
	}
	if registry.cancel("req-fedcba9876543210", "session") {
		t.Fatal("a different request canceled the active capture")
	}
	if registry.cancel(run.requestID, "wrong-session") {
		t.Fatal("a different session canceled the active capture")
	}
	if !registry.cancel(run.requestID, run.sessionID) {
		t.Fatal("the matching stop did not cancel the capture")
	}
	if run.ctx.Err() == nil {
		t.Fatal("matching stop left the capture context running")
	}
	registry.finish(run)
	if _, ok := registry.reserve("req-fedcba9876543210", "other", "other", "other-session"); !ok {
		t.Fatal("finishing the capture did not release the registry")
	}
}

func TestIncomingScreenDeclinesConsentWithoutStartingCapture(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	var prompts atomic.Int32
	stubScreenConsent(t, func(context.Context, string) (bool, error) {
		prompts.Add(1)
		return false, nil
	})
	var calls atomic.Int32
	stubScreenSender(t, func(context.Context, Config, []byte, string, func()) error {
		calls.Add(1)
		return nil
	})
	registry := newScreenCaptureRegistry()
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest("req-0123456789abcdef", flowTrustedID, flowTrustedID, expires)

	handleIncomingScreen(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner, registry)

	if prompts.Load() != 1 {
		t.Fatalf("default config prompted %d times, want once", prompts.Load())
	}
	reply := awaitReply(t, replies)
	if reply.Kind != "request_declined" || reply.open(t)["reason"] != "declined" {
		t.Fatalf("unexpected reply: kind=%q inner=%v", reply.Kind, reply.open(t))
	}
	if calls.Load() != 0 {
		t.Fatal("capture started after consent was declined")
	}
	if registry.active != nil {
		t.Fatal("declined consent left an active capture")
	}
}

func TestIncomingScreenUsesStableOriginForTrustAndGrant(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubScreenConsent(t, func(context.Context, string) (bool, error) { return false, nil })
	stubScreenSender(t, func(context.Context, Config, []byte, string, func()) error {
		t.Fatal("capture started during consent refusal")
		return nil
	})
	registry := newScreenCaptureRegistry()
	expires := time.Now().Add(time.Minute).UnixMilli()
	requesterID := "reqdev-1234"
	inner := testScreenRequest("req-0123456789abcdef", requesterID, flowTrustedID, expires)

	handleIncomingScreen(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner, registry)

	reply := awaitReply(t, replies)
	if reply.Target != requesterID {
		t.Fatalf("decline target = %q, want ephemeral requester %q", reply.Target, requesterID)
	}
	if reason := reply.open(t)["reason"]; reason != "declined" {
		t.Fatalf("reason = %v, want declined", reason)
	}
}

func TestIncomingScreenDoesNotDeclineAfterPipeStarts(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubScreenConsent(t, func(context.Context, string) (bool, error) { return true, nil })
	stubScreenSender(t, func(_ context.Context, _ Config, _ []byte, _ string, started func()) error {
		started()
		return errors.New("receiver disconnected")
	})
	registry := newScreenCaptureRegistry()
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest("req-0123456789abcdef", flowTrustedID, flowTrustedID, expires)

	handleIncomingScreen(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner, registry)

	select {
	case reply := <-replies:
		t.Fatalf("started stream received a late decline: %v", reply.open(t))
	case <-time.After(150 * time.Millisecond):
	}
	if registry.active != nil {
		t.Fatal("finished stream left an active capture")
	}
}

func TestIncomingScreenStopCancelsPendingConsent(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	consentStarted := make(chan struct{})
	stubScreenConsent(t, func(ctx context.Context, _ string) (bool, error) {
		close(consentStarted)
		<-ctx.Done()
		return false, ctx.Err()
	})
	var calls atomic.Int32
	stubScreenSender(t, func(context.Context, Config, []byte, string, func()) error {
		calls.Add(1)
		return nil
	})
	registry := newScreenCaptureRegistry()
	requestID := "req-0123456789abcdef"
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest(requestID, flowTrustedID, flowTrustedID, expires)
	done := make(chan struct{})
	go func() {
		handleIncomingScreen(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner, registry)
		close(done)
	}()
	<-consentStarted

	sessionID := deriveLiveSessionID(flowPeerKey, requestID, screenProfile.sessionDomain)
	handleIncomingScreenControl(Config{DeviceID: flowDesktopID}, flowPeerKey, map[string]interface{}{
		"request_id": requestID,
		"session_id": sessionID,
		"action":     "stop",
		"ts":         time.Now().UnixMilli(),
	}, registry)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop did not cancel the consent prompt")
	}
	if calls.Load() != 0 {
		t.Fatal("capture started after its consent prompt was stopped")
	}
	select {
	case reply := <-replies:
		t.Fatalf("canceled consent sent a decline: %v", reply.open(t))
	case <-time.After(150 * time.Millisecond):
	}
}

func TestIncomingScreenStopBeforeRequestSuppressesPrompt(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	var prompts atomic.Int32
	stubScreenConsent(t, func(context.Context, string) (bool, error) {
		prompts.Add(1)
		return true, nil
	})
	stubScreenSender(t, func(context.Context, Config, []byte, string, func()) error {
		t.Fatal("capture started for a canceled request")
		return nil
	})
	registry := newScreenCaptureRegistry()
	requestID := "req-0123456789abcdef"
	sessionID := deriveLiveSessionID(flowPeerKey, requestID, screenProfile.sessionDomain)
	handleIncomingScreenControl(Config{DeviceID: flowDesktopID}, flowPeerKey, map[string]interface{}{
		"request_id": requestID,
		"session_id": sessionID,
		"action":     "stop",
		"ts":         time.Now().UnixMilli(),
	}, registry)
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest(requestID, flowTrustedID, flowTrustedID, expires)

	handleIncomingScreen(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner, registry)

	if prompts.Load() != 0 {
		t.Fatal("a stop that arrived first did not suppress consent")
	}
	select {
	case reply := <-replies:
		t.Fatalf("canceled request received a reply: %v", reply.open(t))
	case <-time.After(150 * time.Millisecond):
	}
}

func TestIncomingScreenPromptlessOptInSkipsOnlyConsent(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	var prompts atomic.Int32
	stubScreenConsent(t, func(context.Context, string) (bool, error) {
		prompts.Add(1)
		return false, nil
	})
	var calls atomic.Int32
	stubScreenSender(t, func(_ context.Context, _ Config, _ []byte, _ string, started func()) error {
		calls.Add(1)
		started()
		return nil
	})
	registry := newScreenCaptureRegistry()
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest("req-0123456789abcdef", flowTrustedID, flowTrustedID, expires)

	handleIncomingScreen(Config{
		DeviceID:              flowDesktopID,
		AllowPromptlessScreen: true,
	}, flowPeerKey, client, inner, registry)

	if prompts.Load() != 0 {
		t.Fatal("explicit promptless opt-in still showed a consent prompt")
	}
	if calls.Load() != 1 {
		t.Fatalf("capture started %d times, want once", calls.Load())
	}
	select {
	case reply := <-replies:
		t.Fatalf("promptless capture received an unexpected reply: %v", reply.open(t))
	case <-time.After(150 * time.Millisecond):
	}
}

func TestIncomingScreenPromptlessStillRejectsUntrusted(t *testing.T) {
	commandFlowFixture(t, "")
	client, replies, cleanup := commandHarness(t)
	defer cleanup()
	stubScreenConsent(t, func(context.Context, string) (bool, error) {
		t.Fatal("untrusted request reached the consent prompt")
		return false, nil
	})
	stubScreenSender(t, func(context.Context, Config, []byte, string, func()) error {
		t.Fatal("untrusted request started capture")
		return nil
	})
	registry := newScreenCaptureRegistry()
	expires := time.Now().Add(time.Minute).UnixMilli()
	inner := testScreenRequest("req-0123456789abcdef", flowUntrustedID, flowUntrustedID, expires)

	handleIncomingScreen(Config{
		DeviceID:              flowDesktopID,
		AllowPromptlessScreen: true,
	}, flowPeerKey, client, inner, registry)

	reply := awaitReply(t, replies)
	if reason := reply.open(t)["reason"]; reason != "not_allowed" {
		t.Fatalf("reason = %v, want not_allowed", reason)
	}
}
