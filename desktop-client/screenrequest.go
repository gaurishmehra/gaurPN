package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// screenCaptureRun is one consent prompt or active desktop capture. The
// registry holds it from the moment a request is accepted for prompting until
// the sender exits, so a second request cannot start a second screen capture.
type screenCaptureRun struct {
	requestID   string
	requesterID string
	trustID     string
	sessionID   string
	ctx         context.Context
	cancel      context.CancelFunc
	started     atomic.Bool
}

// screenCaptureRegistry serializes desktop screen captures and provides the
// request/session binding used to authenticate stop controls.
type screenCaptureRegistry struct {
	mu          sync.Mutex
	active      *screenCaptureRun
	cancelled   map[string]screenCancellation
	cancelOrder []string
}

type screenCancellation struct {
	sessionID string
	expiresTs int64
}

const (
	screenCancelTombstoneTTL      = 5 * time.Minute
	screenCancelTombstoneCapacity = 64
)

func newScreenCaptureRegistry() *screenCaptureRegistry {
	return &screenCaptureRegistry{cancelled: make(map[string]screenCancellation)}
}

// fallbackScreenCaptureRegistry keeps direct callers and older tests safe;
// the daemon passes its own registry explicitly.
var fallbackScreenCaptureRegistry = newScreenCaptureRegistry()

func screenRegistry(registries []*screenCaptureRegistry) *screenCaptureRegistry {
	if len(registries) > 0 && registries[0] != nil {
		return registries[0]
	}
	return fallbackScreenCaptureRegistry
}

func (r *screenCaptureRegistry) purgeCancelledLocked(now int64) {
	for id, cancellation := range r.cancelled {
		if now >= cancellation.expiresTs {
			delete(r.cancelled, id)
		}
	}
	if len(r.cancelOrder) > len(r.cancelled) {
		order := r.cancelOrder[:0]
		for _, id := range r.cancelOrder {
			if _, ok := r.cancelled[id]; ok {
				order = append(order, id)
			}
		}
		r.cancelOrder = order
	}
}

func (r *screenCaptureRegistry) isCancelledLocked(requestID, sessionID string, now int64) bool {
	r.purgeCancelledLocked(now)
	cancellation, ok := r.cancelled[requestID]
	return ok && cancellation.sessionID == sessionID && now < cancellation.expiresTs
}

func (r *screenCaptureRegistry) isCancelled(requestID, sessionID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isCancelledLocked(requestID, sessionID, time.Now().UnixMilli())
}

// rememberCancel closes the request/control goroutine ordering race: a stop
// that arrives just before its request still suppresses that request.
func (r *screenCaptureRegistry) rememberCancel(requestID, sessionID string) {
	if r == nil {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancelled == nil {
		r.cancelled = make(map[string]screenCancellation)
	}
	r.purgeCancelledLocked(now)
	if _, exists := r.cancelled[requestID]; !exists {
		if len(r.cancelled) >= screenCancelTombstoneCapacity && len(r.cancelOrder) > 0 {
			oldest := r.cancelOrder[0]
			r.cancelOrder = r.cancelOrder[1:]
			delete(r.cancelled, oldest)
		}
		r.cancelOrder = append(r.cancelOrder, requestID)
	}
	r.cancelled[requestID] = screenCancellation{
		sessionID: sessionID,
		expiresTs: now + screenCancelTombstoneTTL.Milliseconds(),
	}
}

func (r *screenCaptureRegistry) reserve(requestID, requesterID, trustID, sessionID string) (*screenCaptureRun, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMilli()
	if r.isCancelledLocked(requestID, sessionID, now) || r.active != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &screenCaptureRun{
		requestID:   requestID,
		requesterID: requesterID,
		trustID:     trustID,
		sessionID:   sessionID,
		ctx:         ctx,
		cancel:      cancel,
	}
	r.active = run
	return run, true
}

func (r *screenCaptureRegistry) finish(run *screenCaptureRun) {
	if r == nil || run == nil {
		return
	}
	r.mu.Lock()
	if r.active == run {
		r.active = nil
	}
	r.mu.Unlock()
	run.cancel()
}

// cancel matches both values before stopping a capture. A control for an old
// request must not cancel a newer capture that happens to reuse the registry.
func (r *screenCaptureRegistry) cancel(requestID, sessionID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	run := r.active
	r.mu.Unlock()
	if run == nil || run.requestID != requestID || run.sessionID != sessionID {
		return false
	}
	run.cancel()
	return true
}

func (r *screenCaptureRegistry) cancelAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	run := r.active
	r.mu.Unlock()
	if run != nil {
		run.cancel()
	}
}

// screenConsentPrompt is a seam for tests. The production prompt is a single
// event-driven zenity invocation; it is not a polling loop and is killed when
// the request is canceled or its consent window expires.
var screenConsentPrompt = func(ctx context.Context, requesterLabel string) (bool, error) {
	path, err := exec.LookPath("zenity")
	if err != nil {
		return false, fmt.Errorf("zenity is unavailable: %w", err)
	}
	cmd := exec.CommandContext(
		ctx,
		path,
		"--question",
		"--title=Screen share request",
		"--text="+requesterLabel+" is asking to view this desktop's screen.",
		"--ok-label=Allow",
		"--cancel-label=Decline",
	)
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// screenSender is the transport seam used by the request handler. The
// callback runs after the first sealed frame is written, the point after
// which a failure must not be turned into a decline.
var screenSender = runScreenSenderWithStarted

// screenNotifyUser is replaceable in tests so a started-stream assertion does
// not open a real desktop notification.
var screenNotifyUser = notifyUser

// handleIncomingScreen serves a trusted Android request for this desktop's
// live screen. The request grant, expiry, stable origin, and replay checks are
// repeated after consent because the user may leave the dialog open.
func handleIncomingScreen(
	cfg Config,
	peerCryptoKey []byte,
	client *wsClient,
	inner map[string]interface{},
	registries ...*screenCaptureRegistry,
) {
	registry := screenRegistry(registries)
	requestID := envelopeString(inner, "request_id")
	requesterID := envelopeString(inner, "requester_id")
	originID := envelopeString(inner, "origin_id")
	targetID := envelopeString(inner, "target_id")
	expiresTs := envelopeInt64(inner, "expires_ts")
	grant := envelopeString(inner, "grant")

	if !isRequestID(requestID) || !isValidDeviceID(requesterID) || requesterID == "" {
		log.Printf("[SCREEN] Dropped malformed screen request from %s", singleLineDisplayName(requesterID))
		return
	}
	requesterName := singleLineDisplayName(envelopeString(inner, "requester_name"))
	if requesterName == "" {
		requesterName = singleLineDisplayName(requesterID)
	}
	trustID := requesterID
	if originID != "" {
		trustID = originID
	}
	requesterLabel := peerLabel(requesterName, trustID)
	decline := func(reason string) {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, reason)
	}

	if !isValidDeviceID(targetID) || (originID != "" && !isValidDeviceID(originID)) {
		decline("not_allowed")
		return
	}
	if targetID != cfg.DeviceID {
		log.Printf("[SCREEN] Dropped screen request for %s, not this device (%s)", singleLineDisplayName(targetID), cfg.DeviceID)
		return
	}
	if requesterID == cfg.DeviceID || originID == cfg.DeviceID {
		log.Printf("[SCREEN] Dropped self-addressed screen request %s", requestID)
		return
	}
	if !isTrustedDevice(trustID) {
		decline("not_allowed")
		log.Printf("[SCREEN] declined %s from untrusted %s", requestID, requesterLabel)
		return
	}
	now := time.Now().UnixMilli()
	if expiresTs <= 0 || now >= expiresTs {
		decline("expired")
		return
	}
	if !VerifyRequestGrant(peerCryptoKey, requestID, requesterID, targetID, expiresTs, grant) {
		decline("not_allowed")
		return
	}
	if replayGuard.Seen("screen:" + requestID) {
		return
	}

	sessionID := deriveLiveSessionID(peerCryptoKey, requestID, screenProfile.sessionDomain)
	run, ok := registry.reserve(requestID, requesterID, trustID, sessionID)
	if !ok {
		if registry.isCancelled(requestID, sessionID) {
			return
		}
		decline("busy")
		return
	}
	finished := false
	finish := func() {
		if !finished {
			finished = true
			registry.finish(run)
		}
	}
	defer finish()

	if !cfg.AllowPromptlessScreen {
		// The consent dialog gets the remainder of the request window, but
		// the capture itself may outlive that window once it has started.
		consentWindow := time.Until(time.UnixMilli(expiresTs))
		if consentWindow <= 0 {
			decline("expired")
			return
		}
		consentCtx, consentCancel := context.WithTimeout(run.ctx, consentWindow)
		accepted, consentErr := screenConsentPrompt(consentCtx, requesterLabel)
		consentCancel()
		if run.ctx.Err() != nil {
			return
		}
		if consentErr != nil {
			if time.Now().UnixMilli() >= expiresTs {
				decline("expired")
			} else {
				decline("unsupported")
			}
			log.Printf("[SCREEN] consent failed for %s: %v", requesterLabel, consentErr)
			return
		}
		if !accepted {
			decline("declined")
			return
		}
	} else {
		// This is deliberately a separate local opt-in, not a consequence of
		// cluster membership. Trust and the grant are still re-checked below.
		log.Printf("[SCREEN] promptless capture authorized by local opt-in for %s", requesterLabel)
	}

	// Consent is not authority by itself. Re-check every policy and the grant
	// before starting capture, just as the Android MediaProjection path does.
	if !isTrustedDevice(trustID) {
		decline("not_allowed")
		return
	}
	if time.Now().UnixMilli() >= expiresTs {
		decline("expired")
		return
	}
	if !VerifyRequestGrant(peerCryptoKey, requestID, requesterID, targetID, expiresTs, grant) {
		decline("not_allowed")
		return
	}

	var startedOnce sync.Once
	markStarted := func() {
		startedOnce.Do(func() {
			run.started.Store(true)
			screenNotifyUser("Screen sharing", "Sharing this desktop with "+requesterLabel)
			log.Printf("[SCREEN] streaming to %s (%s)", requesterLabel, requestID)
		})
	}
	err := screenSender(run.ctx, cfg, peerCryptoKey, requestID, markStarted)
	ctxErr := run.ctx.Err()
	started := run.started.Load()
	finish()
	if started {
		screenNotifyUser("Screen sharing stopped", "Stopped sharing this desktop with "+requesterLabel)
	}
	if err != nil {
		log.Printf("[SCREEN] capture for %s ended: %v", requesterLabel, err)
	}
	// Once the pipe has started, the receiver owns teardown through EOF or a
	// screen_control stop. A late error must never be reported as a decline.
	if !started && ctxErr == nil {
		decline("unsupported")
	}
}

// handleIncomingScreenControl stops only the active request and derived
// session named by the control. Other actions are intentionally ignored:
// desktop capture currently has one fixed 720p profile and no torch/lens.
func handleIncomingScreenControl(
	cfg Config,
	peerCryptoKey []byte,
	inner map[string]interface{},
	registries ...*screenCaptureRegistry,
) {
	control, ok := parseCamControl(inner)
	if !ok || control.action != "stop" {
		return
	}
	registry := screenRegistry(registries)
	expectedSession := deriveLiveSessionID(peerCryptoKey, control.requestID, screenProfile.sessionDomain)
	if control.sessionID != expectedSession {
		return
	}
	registry.mu.Lock()
	run := registry.active
	registry.mu.Unlock()
	if run == nil || run.requestID != control.requestID || run.sessionID != expectedSession {
		registry.rememberCancel(control.requestID, control.sessionID)
		return
	}
	registry.cancel(control.requestID, control.sessionID)
}
