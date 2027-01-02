package main

// The "cam" command: watch a trusted Android phone's camera live.
//
// Wire spec (camera stream v1, pinned byte-for-byte against the Android
// client — do not deviate):
//
//	request    sealed kind "request"; inner carries kind "camera",
//	           expires_ts = now+120000ms, a gaur-request-grant-v1 grant,
//	           and optional clock_sync=true for timestamps and feedback
//	session    session_id = hex(HMAC-SHA256(K_peer, "gaur-cam-session-v1:"+request_id))
//	           K_cam      = HMAC-SHA256(K_peer, "gaur-camera-v1:"+session_id)
//	video      the relay's existing /pipe endpoint: the phone POSTs
//	           transfer_id=<session_id>&role=sender&flush=1, the desktop GETs
//	           transfer_id=<session_id>&role=receiver&flush=1
//	frame      [4-byte BE length L][12-byte nonce][L-28 ciphertext]
//	           [16-byte GCM tag], AES-256-GCM under K_cam with a fresh nonce
//	           per frame; AAD = "cam:v1:<session_id>:<frame_index>", the index
//	           counting frames from 0 (frame 0 is the HEVC csd); optional
//	           clock_sync adds a versioned timing SEI inside the encrypted frame
//	controls   sealed kind "cam_control" over the same /ws link; inner
//	           {"request_id","session_id","action","on"?,"tier"?,"ts",
//	           "requester_id"?,"echo_ts"?,"received_ts"?,"delay_ms"?,"rtt_ms"?} with
//	           action torch(on) | lens | tier | stop | ping | pong | latency
//	teardown   event-driven: the phone closes its POST body, the relay closes
//	           the receiver GET, the desktop sees stream EOF. A rolling idle
//	           deadline bounds dead paths without limiting a healthy stream.
//	           Local q discards a final partial record cleanly; unexpected
//	           truncation remains a transport error.
//
// The relay never sees anything but the session id and ciphertext: the frames
// are end-to-end encrypted between phone and desktop, like every other
// payload in the cluster.

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Pinned wire values for camera stream v1. Both sides derive these
// independently; changing any label, length, or ordering breaks parity with
// the Android client.
const (
	// camRequestTTL pins expires_ts: the phone's Accept/Decline notification
	// is valid for exactly 120 seconds.
	camRequestTTL = 120 * time.Second
	// camMaxFrameLen is the wire cap on L. A record header promising more
	// than 8 MiB aborts the stream instead of being buffered.
	camMaxFrameLen = 8 << 20
	// camFrameHeaderSize is the 4-byte big-endian length prefix.
	camFrameHeaderSize = 4
	// camNonceSize and camTagSize are the AES-256-GCM constants of the frame
	// record; camFrameOverhead is what L adds over the plaintext.
	camNonceSize     = 12
	camTagSize       = 16
	camFrameOverhead = camNonceSize + camTagSize
	// camControlWriteTimeout bounds one control envelope write so a stalled
	// relay link cannot wedge the key loop or the SIGINT exit path.
	camControlWriteTimeout = 3 * time.Second
	// camPlayerDrainTimeout bounds the wait for the player to exit after its
	// stdin closes; a player that ignores EOF is killed rather than hanging
	// the CLI open. It is local process management, not protocol state.
	camPlayerDrainTimeout = 5 * time.Second
	// camRedialFloor is the minimum spacing between pipe dials. The real
	// relay already waits out its 60-second rendezvous window before the
	// 504, so the floor only stops a hot re-dial loop against a broken relay.
	camRedialFloor = time.Second
	// camReaderBufferBytes bounds read-ahead between the socket and the
	// decrypt loop. Large frames still assemble correctly through io.ReadFull.
	camReaderBufferBytes = 32 * 1024
)

var (
	// camStreamIdleTimeout bounds gaps between frame bytes after the stream
	// starts, not the total stream duration. Package var so tests can shrink it.
	camStreamIdleTimeout = 20 * time.Second
	// Active streams use authenticated control pongs to distinguish a static
	// encoder from a dead transport. These timers exist only during playback.
	camKeepaliveInterval        = 5 * time.Second
	camKeepaliveResponseTimeout = 2 * time.Second
	// camDialHeaderTimeout bounds one rendezvous attempt slightly above the
	// relay's 60 s window and maps to the retriable rendezvous error.
	camDialHeaderTimeout = 65 * time.Second
	// errCamRendezvousTimeout marks a relay 504: the phone has not opened the
	// sender side of the pipe within the relay's rendezvous window.
	errCamRendezvousTimeout = errors.New("pipe rendezvous timeout")
	// errCamRequestExpired marks the accept window closing without a stream.
	errCamRequestExpired = errors.New("camera request expired")
	// errCamRemoteStop is an authenticated phone-initiated Stop, not a transport failure.
	errCamRemoteStop = errors.New("phone stopped the stream")
)

// Reconnect budget for automatic live-stream reconnect. The initial request
// is always allowed; the budget bounds only the fresh-request retries that
// follow a retriable failure. Package vars so tests can shrink them.
var (
	// camMaxReconnectAttempts caps the number of fresh-request retries after
	// the initial attempt. Three retries (four total attempts) absorbs a
	// transient relay or Wi-Fi drop without looping forever against a phone
	// that is genuinely gone.
	camMaxReconnectAttempts = 3
	// camMaxReconnectWindow bounds the wall-clock span from the first request
	// to the last permitted retry, independent of the attempt count.
	camMaxReconnectWindow = 5 * time.Minute
	// camBusyBackoff is the minimum wait before re-requesting after a "busy"
	// decline. The phone is telling us it is mid-session; hammering it with
	// fresh requests would just queue declines behind the active stream.
	camBusyBackoff = 2 * time.Second
	// camTransportRetryBackoff is the wait before re-requesting after a
	// transport-level failure. A short floor stops a hot retry loop against a
	// relay or phone that is genuinely unreachable without adding meaningful
	// delay to a transient drop.
	camTransportRetryBackoff = time.Second
)

// camRetryClass is the retry decision for one failed attempt.
type camRetryClass int

const (
	// camRetryNever means the failure is terminal: local q/SIGINT,
	// authenticated remote Stop, any decline other than busy, request expiry,
	// and frame authentication/format errors all land here.
	camRetryNever camRetryClass = iota
	// camRetryTransport means the pipe or relay link dropped unexpectedly and
	// a fresh request may succeed.
	camRetryTransport
	// camRetryBusy means the phone declined with "busy"; retry only after the
	// camBusyBackoff floor.
	camRetryBusy
)

// camStreamEnd classifies how one streaming attempt terminated. It is
// distinct from the error return because several terminal conditions (clean
// EOF, remote stop, player exit) all return a nil error today and the
// reconnect loop must tell them apart.
type camStreamEnd int

const (
	// camStreamEndClean means the phone closed the stream at a frame boundary.
	camStreamEndClean camStreamEnd = iota
	// camStreamEndRemoteStop means an authenticated phone stop notice arrived.
	camStreamEndRemoteStop
	// camStreamEndPlayerExit means the player process exited on its own.
	camStreamEndPlayerExit
	// camStreamEndLocalStop means the user pressed q or sent SIGINT.
	camStreamEndLocalStop
	// camStreamEndTransport means the pipe read failed outside a frame
	// boundary (mid-frame truncation without a stop, socket reset, idle
	// deadline).
	camStreamEndTransport
	// camStreamEndFrameAuth means a frame failed GCM authentication.
	camStreamEndFrameAuth
	// camStreamEndFrameFormat means a frame violated the pinned wire format
	// (oversize length, short record, length mismatch).
	camStreamEndFrameFormat
)

// camFrameAuthError wraps a GCM authentication failure so the reconnect loop
// can classify it without string matching. Error returns the inner message
// unchanged, so existing log output and test expectations are unaffected.
type camFrameAuthError struct{ err error }

func (e *camFrameAuthError) Error() string { return e.err.Error() }
func (e *camFrameAuthError) Unwrap() error { return e.err }

// camFrameFormatError wraps a wire-format violation (oversize length, short
// record, length mismatch) for the same reason.
type camFrameFormatError struct{ err error }

func (e *camFrameFormatError) Error() string { return e.err.Error() }
func (e *camFrameFormatError) Unwrap() error { return e.err }

// camReconnectBudget tracks the hard attempt and time limits for fresh-request
// retries. The initial attempt is free; each retry consumes one attempt and
// must fit inside the window. The window starts on the first retry, not at
// command launch, so a healthy stream that runs for hours before dropping
// still gets the full reconnect budget.
type camReconnectBudget struct {
	attempts     int
	maxAttempts  int
	windowStart  time.Time
	windowLength time.Duration
}

func newCamReconnectBudget() *camReconnectBudget {
	return &camReconnectBudget{
		maxAttempts:  camMaxReconnectAttempts,
		windowLength: camMaxReconnectWindow,
	}
}

// allow reports whether one more fresh-request retry fits the budget. The
// first retry always fits and starts the clock; subsequent retries must fit
// inside the window that the first retry opened.
func (b *camReconnectBudget) allow() bool {
	if b.attempts >= b.maxAttempts {
		return false
	}
	if b.windowStart.IsZero() {
		return true
	}
	return time.Since(b.windowStart) < b.windowLength
}

// record consumes one retry from the budget, starting the time window on the
// first recorded retry.
func (b *camReconnectBudget) record() {
	if b.windowStart.IsZero() {
		b.windowStart = time.Now()
	}
	b.attempts++
}

// liveProfile names the request, control, and crypto domains for one kind of
// live stream. Transport, pacing, playback, and teardown are shared.
type liveProfile struct {
	requestKind   string
	controlKind   string
	sessionDomain string
	keyDomain     string
	aadPrefix     string
}

var cameraProfile = liveProfile{
	requestKind:   "camera",
	controlKind:   "cam_control",
	sessionDomain: "gaur-cam-session-v1:",
	keyDomain:     "gaur-camera-v1:",
	aadPrefix:     "cam:v1",
}

var screenProfile = liveProfile{
	requestKind:   "screen",
	controlKind:   "screen_control",
	sessionDomain: "gaur-screen-session-v1:",
	keyDomain:     "gaur-screen-v1:",
	aadPrefix:     "screen:v1",
}

func liveNoun(profile liveProfile) string {
	if profile.requestKind == "screen" {
		return "screen"
	}
	return "camera"
}

func liveStatsNoun(profile liveProfile) string {
	if profile.requestKind == "screen" {
		return "screen"
	}
	return "Camera"
}

func liveControlHelp(profile liveProfile) string {
	if profile.requestKind == "screen" {
		return "keys: 1/2/3 tier, q stop"
	}
	return "keys: t torch, f flip lens, 1/2/3 tier, q stop"
}

// camTierSpec is one pinned quality tier. The geometry is documentary for the
// desktop — the phone owns the encoder — but the tier names are wire values,
// and the numbers are pinned so tests can assert them.
type camTierSpec struct {
	Width, Height, FPS, Bitrate int
}

// camTierSpecs is the pinned v1 tier table. The default (and key "1") is high.
var camTierSpecs = map[string]camTierSpec{
	"high":     {Width: 1920, Height: 1080, FPS: 30, Bitrate: 8000000},
	"balanced": {Width: 1280, Height: 720, FPS: 30, Bitrate: 3500000},
	"low":      {Width: 640, Height: 360, FPS: 30, Bitrate: 500000},
}

// deriveCamSessionID returns the camera session id both sides compute from
// the request id: the full hex HMAC under K_peer, in the style of
// DeriveSessionID but without its 16-char truncation — the pipe endpoint and
// K_cam both bind to the whole value.
func deriveLiveSessionID(peerCryptoKey []byte, requestID, domain string) string {
	mac := hmac.New(sha256.New, peerCryptoKey)
	mac.Write([]byte(domain + requestID))
	return hex.EncodeToString(mac.Sum(nil))
}

func deriveCamSessionID(peerCryptoKey []byte, requestID string) string {
	return deriveLiveSessionID(peerCryptoKey, requestID, cameraProfile.sessionDomain)
}

// camFrameKey derives K_cam, the AES-256-GCM key for the frame stream. It is
// domain-separated from the session id, so the relay-visible identifier can
// never be used as key material.
func liveFrameKey(peerCryptoKey []byte, sessionID, domain string) []byte {
	mac := hmac.New(sha256.New, peerCryptoKey)
	mac.Write([]byte(domain + sessionID))
	return mac.Sum(nil)
}

func camFrameKey(peerCryptoKey []byte, sessionID string) []byte {
	return liveFrameKey(peerCryptoKey, sessionID, cameraProfile.keyDomain)
}

// camFrameAAD binds one frame to its session and index. The index is the
// decimal count of frames sent so far, so the receiver's count must equal the
// sender's or authentication fails.
func liveFrameAAD(sessionID string, frameIndex int64, prefix string) []byte {
	return []byte(fmt.Sprintf("%s:%s:%d", prefix, sessionID, frameIndex))
}

func camFrameAAD(sessionID string, frameIndex int64) []byte {
	return liveFrameAAD(sessionID, frameIndex, cameraProfile.aadPrefix)
}

// sealCamFrame encrypts one frame into the pinned wire record. The caller
// supplies a fresh nonce per frame. Used by the tests to pin the format the
// phone emits; the desktop is the receiving side.
func sealCamFrame(key, nonce, plaintext []byte, sessionID string, frameIndex int64) ([]byte, error) {
	return sealLiveFrame(key, nonce, plaintext, sessionID, frameIndex, cameraProfile.aadPrefix)
}

func sealLiveFrame(key, nonce, plaintext []byte, sessionID string, frameIndex int64, prefix string) ([]byte, error) {
	if len(nonce) != camNonceSize {
		return nil, fmt.Errorf("camera frame nonce is %d bytes, want %d", len(nonce), camNonceSize)
	}
	if uint64(len(plaintext))+camFrameOverhead > camMaxFrameLen {
		return nil, fmt.Errorf("camera frame of %d bytes exceeds the %d MiB wire cap", len(plaintext), camMaxFrameLen>>20)
	}
	aead, err := NewAEAD(key)
	if err != nil {
		return nil, err
	}
	sealed := aead.Seal(nil, nonce, plaintext, liveFrameAAD(sessionID, frameIndex, prefix))
	record := make([]byte, camFrameHeaderSize, camFrameHeaderSize+camNonceSize+len(sealed))
	binary.BigEndian.PutUint32(record, uint32(camNonceSize+len(sealed)))
	record = append(record, nonce...)
	record = append(record, sealed...)
	return record, nil
}

// parseCamFrame splits one complete frame record into its nonce and sealed
// body. The record shape is pinned: [4-byte BE length L][12-byte nonce]
// [L-28 ciphertext][16-byte GCM tag], so L must cover at least the nonce and
// tag, must never exceed the 8 MiB cap, and the record must be exactly as
// long as L promises.
func parseCamFrame(record []byte) (nonce, sealed []byte, err error) {
	if len(record) < camFrameHeaderSize {
		return nil, nil, &camFrameFormatError{fmt.Errorf("camera frame record is %d bytes, too short for a length prefix", len(record))}
	}
	length := binary.BigEndian.Uint32(record[:camFrameHeaderSize])
	if length > camMaxFrameLen {
		return nil, nil, &camFrameFormatError{fmt.Errorf("camera frame length %d exceeds the %d MiB wire cap", length, camMaxFrameLen>>20)}
	}
	if length < camFrameOverhead {
		return nil, nil, &camFrameFormatError{fmt.Errorf("camera frame length %d is below the %d-byte frame overhead", length, camFrameOverhead)}
	}
	if len(record) != camFrameHeaderSize+int(length) {
		return nil, nil, &camFrameFormatError{fmt.Errorf("camera frame record is %d bytes, want exactly %d", len(record), camFrameHeaderSize+int(length))}
	}
	return record[camFrameHeaderSize : camFrameHeaderSize+camNonceSize],
		record[camFrameHeaderSize+camNonceSize:], nil
}

// openCamFrame decrypts one frame body under the caller's receive count. A
// nonce of the wrong length is rejected explicitly: GCM panics on one. The
// AAD carries the index, so a frame sealed for any other position fails here.
func openCamFrame(key, nonce, sealed []byte, sessionID string, frameIndex int64) ([]byte, error) {
	return openLiveFrame(key, nonce, sealed, sessionID, frameIndex, cameraProfile.aadPrefix)
}

func openLiveFrame(key, nonce, sealed []byte, sessionID string, frameIndex int64, prefix string) ([]byte, error) {
	if len(nonce) != camNonceSize {
		return nil, fmt.Errorf("camera frame nonce is %d bytes, want %d", len(nonce), camNonceSize)
	}
	aead, err := NewAEAD(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nonce, sealed, liveFrameAAD(sessionID, frameIndex, prefix))
}

// camFrameReader decodes the length-prefixed frame stream coming off the
// relay pipe. count is the receiver's frame tally; every frame must have been
// sealed for exactly that index, so a relay cannot reorder, drop, or splice
// frames without failing authentication. The body buffer is reused across
// frames to keep the steady state allocation-free.
type camFrameReader struct {
	br        *bufio.Reader
	key       []byte
	sessionID string
	aadPrefix string
	count     int64
	body      []byte
}

func newCamFrameReader(body io.Reader, key []byte, sessionID string) *camFrameReader {
	return newLiveFrameReader(body, key, sessionID, cameraProfile.aadPrefix)
}

func newLiveFrameReader(body io.Reader, key []byte, sessionID, prefix string) *camFrameReader {
	return &camFrameReader{
		br:        bufio.NewReaderSize(body, camReaderBufferBytes),
		key:       key,
		sessionID: sessionID,
		aadPrefix: prefix,
	}
}

// next returns the next frame's plaintext, io.EOF on a clean stream end
// (frame boundary), and an error for anything else. An oversize length or an
// authentication failure is terminal: the caller aborts with exit 4. Format
// and authentication failures are wrapped in typed errors so the reconnect
// loop can classify them without string matching.
func (r *camFrameReader) next() ([]byte, error) {
	var head [camFrameHeaderSize]byte
	if _, err := io.ReadFull(r.br, head[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("camera stream read failed: %w", err)
	}
	length := binary.BigEndian.Uint32(head[:])
	if length > camMaxFrameLen {
		return nil, &camFrameFormatError{fmt.Errorf("camera frame length %d exceeds the %d MiB wire cap", length, camMaxFrameLen>>20)}
	}
	total := camFrameHeaderSize + int(length)
	if cap(r.body) < total {
		r.body = make([]byte, total)
	}
	record := r.body[:total]
	copy(record, head[:])
	if _, err := io.ReadFull(r.br, record[camFrameHeaderSize:]); err != nil {
		return nil, fmt.Errorf("camera stream ended mid-frame: %w", err)
	}
	nonce, sealed, err := parseCamFrame(record)
	if err != nil {
		return nil, err
	}
	plain, err := openLiveFrame(r.key, nonce, sealed, r.sessionID, r.count, r.aadPrefix)
	if err != nil {
		return nil, &camFrameAuthError{fmt.Errorf("camera frame %d failed authentication: %w", r.count, err)}
	}
	r.count++
	return plain, nil
}

// camControl is one sealed cam_control envelope's inner payload. The pinned
// shape is {"request_id","session_id","action","on"?,"tier"?,"ts"}; the phone
// applies a control only when request_id and session_id match its live
// session and drops anything else silently.
type camControl struct {
	requestID   string
	sessionID   string
	action      string // "torch", "lens", "tier", "stop", "ping", "pong", "latency"
	on          bool
	hasOn       bool
	tier        string
	hasTier     bool
	ts          int64
	requesterID string
	echoTs      int64
	receivedTs  int64
	delayMs     int64
	rttMs       int64
}

// newCamControl builds the control for one action. on is read only for
// torch; tier only for the tier action.
func newCamControl(requestID, sessionID, action string, on bool, tier string) (camControl, error) {
	ctl := camControl{requestID: requestID, sessionID: sessionID, action: action}
	switch action {
	case "torch":
		ctl.hasOn, ctl.on = true, on
	case "lens", "stop":
	case "tier":
		if _, ok := camTierSpecs[tier]; !ok {
			return camControl{}, fmt.Errorf("unknown camera tier %q", tier)
		}
		ctl.hasTier, ctl.tier = true, tier
	default:
		return camControl{}, fmt.Errorf("unknown camera action %q", action)
	}
	return ctl, nil
}

func newCamPing(cam *camSession, sentMs int64) camControl {
	return camControl{
		requestID: cam.requestID, sessionID: cam.sessionID, action: "ping",
		ts: sentMs, requesterID: cam.sess.requesterID,
	}
}

func newCamLatencyControl(cam *camSession, delayMs, rttMs int64) (camControl, error) {
	if delayMs <= 0 || delayMs > 600_000 || rttMs <= 0 || rttMs > 10_000 {
		return camControl{}, fmt.Errorf("invalid latency report delay=%d rtt=%d", delayMs, rttMs)
	}
	return camControl{
		requestID: cam.requestID, sessionID: cam.sessionID, action: "latency",
		delayMs: delayMs, rttMs: rttMs,
	}, nil
}

// inner is the wire payload. ts is minted here so every envelope is fresh.
func (c camControl) inner() map[string]interface{} {
	ts := c.ts
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}
	inner := map[string]interface{}{
		"request_id": c.requestID,
		"session_id": c.sessionID,
		"action":     c.action,
		"ts":         ts,
	}
	if c.requesterID != "" {
		inner["requester_id"] = c.requesterID
	}
	if c.echoTs != 0 {
		inner["echo_ts"] = c.echoTs
	}
	if c.receivedTs != 0 {
		inner["received_ts"] = c.receivedTs
	}
	if c.delayMs != 0 {
		inner["delay_ms"] = c.delayMs
	}
	if c.rttMs != 0 {
		inner["rtt_ms"] = c.rttMs
	}
	if c.hasOn {
		inner["on"] = c.on
	}
	if c.hasTier {
		inner["tier"] = c.tier
	}
	return inner
}

// parseCamControl validates a cam_control inner payload against the pinned
// v1 shape: torch carries a boolean on, tier carries one of the pinned tier
// names, lens and stop carry neither. It mirrors the phone's acceptance
// check minus the live-session match, which only the phone can make.
func parseCamControl(inner map[string]interface{}) (camControl, bool) {
	ctl := camControl{
		requestID: envelopeString(inner, "request_id"),
		sessionID: envelopeString(inner, "session_id"),
		action:    envelopeString(inner, "action"),
		ts:        envelopeInt64(inner, "ts"),
	}
	if ctl.requestID == "" || ctl.sessionID == "" || ctl.ts <= 0 {
		return camControl{}, false
	}
	if raw, exists := inner["requester_id"]; exists {
		value, ok := raw.(string)
		if !ok || !isValidDeviceID(value) {
			return camControl{}, false
		}
		ctl.requesterID = value
	}
	var valid bool
	if ctl.echoTs, valid = controlOptionalTs(inner, "echo_ts"); !valid {
		return camControl{}, false
	}
	if ctl.receivedTs, valid = controlOptionalTs(inner, "received_ts"); !valid {
		return camControl{}, false
	}
	if ctl.delayMs, valid = controlOptionalTs(inner, "delay_ms"); !valid {
		return camControl{}, false
	}
	if ctl.rttMs, valid = controlOptionalTs(inner, "rtt_ms"); !valid {
		return camControl{}, false
	}
	if ctl.action != "pong" && (ctl.echoTs != 0 || ctl.receivedTs != 0) {
		return camControl{}, false
	}
	if ctl.action != "latency" && (ctl.delayMs != 0 || ctl.rttMs != 0) {
		return camControl{}, false
	}
	onRaw, hasOn := inner["on"]
	tierRaw, hasTier := inner["tier"]
	switch ctl.action {
	case "torch":
		on, ok := onRaw.(bool)
		if !hasOn || !ok || hasTier {
			return camControl{}, false
		}
		ctl.hasOn, ctl.on = true, on
	case "lens", "stop":
		if hasOn || hasTier {
			return camControl{}, false
		}
	case "tier":
		tier, ok := tierRaw.(string)
		if !hasTier || hasOn || !ok {
			return camControl{}, false
		}
		if _, valid := camTierSpecs[tier]; !valid {
			return camControl{}, false
		}
		ctl.hasTier, ctl.tier = true, tier
	case "ping":
		if ctl.requesterID == "" || hasOn || hasTier {
			return camControl{}, false
		}
	case "pong":
		if ctl.echoTs <= 0 || ctl.receivedTs <= 0 || hasOn || hasTier {
			return camControl{}, false
		}
	case "latency":
		if ctl.delayMs <= 0 || ctl.rttMs <= 0 || hasOn || hasTier {
			return camControl{}, false
		}
	default:
		return camControl{}, false
	}
	return ctl, true
}

func controlOptionalTs(inner map[string]interface{}, key string) (int64, bool) {
	raw, exists := inner[key]
	if !exists {
		return 0, true
	}
	switch raw.(type) {
	case float64, int, int64:
		return envelopeInt64(inner, key), true
	default:
		return 0, false
	}
}

type clockSyncSample struct {
	offsetMs int64
	rttMs    int64
}

func computeClockSync(sentMs, receivedMs, replyMs, nowMs int64) (clockSyncSample, bool) {
	if sentMs <= 0 || receivedMs <= 0 || replyMs < receivedMs || nowMs < sentMs {
		return clockSyncSample{}, false
	}
	rtt := (nowMs - sentMs) - (replyMs - receivedMs)
	if rtt < 0 || rtt > 10_000 {
		return clockSyncSample{}, false
	}
	offset := ((receivedMs - sentMs) + (replyMs - nowMs)) / 2
	if offset < -86_400_000 || offset > 86_400_000 {
		return clockSyncSample{}, false
	}
	return clockSyncSample{offsetMs: offset, rttMs: rtt}, true
}

// sendCamControl seals one cam_control envelope and writes it on the
// session's relay link — the same link that carried the request. The write is
// deadline-bounded so a stalled relay cannot wedge the caller.
func sendCamControl(sess *requesterSession, cam *camSession, ctl camControl) error {
	envelope, err := sealEnvelope(sess.peerCryptoKey, sess.targetID, cam.profile.controlKind, ctl.inner())
	if err != nil {
		return fmt.Errorf("could not seal cam_control: %w", err)
	}
	if err := sess.client.WriteJSONWithDeadline(envelope, camControlWriteTimeout); err != nil {
		return fmt.Errorf("could not send cam_control: %w", err)
	}
	return nil
}

// camSession is the state one cam command carries from request to teardown.
type camSession struct {
	sess             *requesterSession
	profile          liveProfile
	requestID        string
	sessionID        string
	frameKey         []byte
	expiresTs        int64
	stopRequested    atomic.Bool
	clockOffsetMs    atomic.Int64
	clockRttMs       atomic.Int64
	clockOffsetValid atomic.Bool
	pingSentMs       atomic.Int64
}

// camAttempt bundles one request attempt's immutable identity with the
// channels its outcomes arrive on. The WS pump and key loop load the current
// attempt through an atomic.Pointer, so a retry swaps in a fresh requestID,
// sessionID, frame key, and expiry without tearing down the relay link.
// Controls from a stale attempt never match the current one because every
// identifier is per-attempt and immutable.
type camAttempt struct {
	cam        *camSession
	grant      string
	declinedCh chan string
	pongCh     chan clockSyncSample
	livenessCh chan int64
	stoppedCh  chan struct{}
}

// newCamAttempt mints a fresh request identity: a new NewRequestID, a new
// expiry, a new grant, and the session ID and frame key derived from them.
// The frame index implicitly restarts at 0 (CSD) because the frame reader is
// constructed fresh per attempt inside camPumpStream.
func newCamAttempt(sess *requesterSession, profile liveProfile) (*camAttempt, error) {
	requestID, err := NewRequestID()
	if err != nil {
		return nil, fmt.Errorf("could not create camera request id: %w", err)
	}
	expiresTs := time.Now().Add(camRequestTTL).UnixMilli()
	grant := ComputeRequestGrant(sess.peerCryptoKey, requestID, sess.requesterID, sess.targetID, expiresTs)
	sessionID := deriveLiveSessionID(sess.peerCryptoKey, requestID, profile.sessionDomain)
	cam := &camSession{
		sess:      sess,
		profile:   profile,
		requestID: requestID,
		sessionID: sessionID,
		frameKey:  liveFrameKey(sess.peerCryptoKey, sessionID, profile.keyDomain),
		expiresTs: expiresTs,
	}
	return &camAttempt{
		cam:        cam,
		grant:      grant,
		declinedCh: make(chan string, 1),
		pongCh:     make(chan clockSyncSample, 1),
		livenessCh: make(chan int64, 1),
		stoppedCh:  make(chan struct{}, 1),
	}, nil
}

// classifyCamAwaitError maps a camAwaitStream failure to its retry class.
// Explicit stops, non-busy declines, and request expiry are terminal;
// transport failures and busy declines are retriable within the budget.
func classifyCamAwaitError(err error, cam *camSession) camRetryClass {
	if err == nil {
		return camRetryNever
	}
	// An explicit stop always wins over any transport-level retry.
	if cam.stopRequested.Load() {
		return camRetryNever
	}
	if errors.Is(err, errCamRemoteStop) {
		return camRetryNever
	}
	if errors.Is(err, errCamRequestExpired) {
		return camRetryNever
	}
	var ce *controlError
	if errors.As(err, &ce) {
		switch ce.code {
		case 1: // declined
			if ce.reason == "busy" {
				return camRetryBusy
			}
			return camRetryNever
		case 2, 3: // usage, request expired
			return camRetryNever
		}
	}
	// Anything else (relay link lost, dial failure, rendezvous exhaustion)
	// is a transport-level failure that a fresh request may survive.
	return camRetryTransport
}

// classifyCamFrameError maps a frame-reader failure to its stream-end class.
// Authentication and format violations are terminal; read failures and
// mid-frame truncation are transport-level and retriable.
func classifyCamFrameError(err error) camStreamEnd {
	if err == nil || errors.Is(err, io.EOF) {
		return camStreamEndClean
	}
	var authErr *camFrameAuthError
	if errors.As(err, &authErr) {
		return camStreamEndFrameAuth
	}
	var formatErr *camFrameFormatError
	if errors.As(err, &formatErr) {
		return camStreamEndFrameFormat
	}
	return camStreamEndTransport
}

// runCam asks a trusted phone for its camera using the shared live profile.
func runCam(cfg Config, targetQuery, loopDev, playerOverride string) error {
	return runLive(cfg, targetQuery, loopDev, playerOverride, cameraProfile)
}

// runScreen asks a trusted phone for its screen using the same player and
// transport as runCam, with independent session and control domains.
func runScreen(cfg Config, targetQuery, loopDev, playerOverride string) error {
	return runLive(cfg, targetQuery, loopDev, playerOverride, screenProfile)
}

// runLive pulls an encrypted HEVC stream and pipes decrypted frames into a
// player. Exit status mirrors ask: 0 clean end, 1 declined, 2 usage, 3 request
// expired without a stream, 4 transport error; SIGINT exits 130 after stop.
//
// Transport loss during the wait or the stream triggers a bounded reconnect:
// a fresh request with a new request ID, expiry, grant, derived session ID,
// and frame key, a frame index restarting at CSD/0, fresh clock sync and
// latency/dropper state, and a decoder-safe player restart. Local q/SIGINT,
// authenticated remote Stop, declines other than busy, request expiry, and
// frame authentication/format errors are never retried.
//
// Clean EOF is deliberately NOT retried. A clean EOF at a frame boundary
// means the sender closed its POST body after delivering every frame byte —
// on Android that only happens on intentional teardown (phone-side stop, app
// backgrounded, session ended). An unexpected network drop manifests as a TCP
// reset or mid-frame truncation (io.ErrUnexpectedEOF), which IS retried via
// the transport path. Retrying clean EOF would ring the phone again after it
// deliberately hung up. The phone-initiated stop notice remains the
// authoritative deliberate-teardown signal, and neither clean EOF nor any
// retry ever overrides q/SIGINT or an authenticated remote Stop.
//
// The relay link is re-opened when its WS pump exits: each new session gets
// exactly one new WS pump, the previous pump is confirmed dead before the new
// one starts, and control state (controlsDead) resets with the new session.
// One key loop serves the command lifetime, loading the current session and
// attempt through getters so a re-opened link swaps in without a restart.
func runLive(cfg Config, targetQuery, loopDev, playerOverride string, profile liveProfile) error {
	targetQuery = strings.TrimSpace(targetQuery)
	if targetQuery == "" {
		return usageControlError("cam needs a target device")
	}
	// Resolve the player before the phone is asked: a desktop that cannot
	// display the stream should fail fast instead of ringing the phone.
	player, err := buildCamPlayer(loopDev, playerOverride)
	if err != nil {
		return err
	}

	term := enterCamRawMode()
	defer term.restore()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Session lifecycle: the requester session is re-opened whenever its WS
	// pump has exited (socket dead). At most one pump reads a given socket;
	// the old pump is confirmed dead via pumpDone before a new one starts.
	var sessMu sync.Mutex
	var sess *requesterSession
	var pumpDone chan struct{}
	var pumpCancel context.CancelFunc

	wsErrCh := make(chan error, 1)
	currentAttempt := &atomic.Pointer[camAttempt]{}
	controlsDead := &atomic.Bool{}

	// pumpRunning counts live WS pumps for the single-reader invariant.
	var pumpRunning atomic.Int32

	startPump := func(s *requesterSession) {
		pumpCtx, cancel := context.WithCancel(ctx)
		pumpCancel = cancel
		pumpDone = make(chan struct{})
		done := pumpDone
		go func() {
			pumpRunning.Add(1)
			defer pumpRunning.Add(-1)
			defer close(done)
			camWSPump(pumpCtx, s, currentAttempt, wsErrCh)
		}()
	}

	getSess := func() *requesterSession {
		sessMu.Lock()
		defer sessMu.Unlock()
		return sess
	}

	// ensureSession returns the live requester session, re-opening it when
	// the previous WS pump has exited. Control state resets with the new
	// session so keys work again on the fresh link.
	ensureSession := func() (*requesterSession, error) {
		sessMu.Lock()
		defer sessMu.Unlock()
		if sess != nil {
			select {
			case <-pumpDone:
				// Pump exited; the socket is dead. Fall through to re-open.
			default:
				return sess, nil
			}
		}
		if pumpCancel != nil {
			pumpCancel()
			pumpCancel = nil
		}
		if sess != nil {
			sess.close()
			sess = nil
		}
		// Drain any stale error the dead pump left behind.
		select {
		case <-wsErrCh:
		default:
		}
		newSess, err := openRequesterSession(cfg, targetQuery)
		if err != nil {
			return nil, err
		}
		sess = newSess
		controlsDead.Store(false)
		startPump(newSess)
		return newSess, nil
	}

	// Open the initial session before the loop so usage and resolution errors
	// fail fast, before any request goes out.
	initialSess, err := ensureSession()
	if err != nil {
		return controlErrorf(4, "error", "", "%v", err)
	}
	_ = initialSess
	defer func() {
		sessMu.Lock()
		defer sessMu.Unlock()
		if pumpCancel != nil {
			pumpCancel()
		}
		if sess != nil {
			sess.close()
		}
	}()

	// One key loop for the command lifetime; it loads the current session and
	// attempt through getters so a re-opened link needs no restart.
	go camKeyLoop(os.Stdin, getSess, currentAttempt, controlsDead)

	// Stop targets whichever attempt and session are current when it fires.
	// Player exit, transport errors, and normal returns all stop the phone;
	// this runs before the deferred session close so the socket is still live.
	stopAttempt := func(s *requesterSession, attempt *camAttempt) {
		if s == nil || attempt == nil {
			return
		}
		cam := attempt.cam
		if ctl, err := newCamControl(cam.requestID, cam.sessionID, "stop", false, ""); err == nil {
			_ = sendCamControl(s, cam, ctl)
		}
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stopAttempt(getSess(), currentAttempt.Load())
		})
	}
	defer stop()

	camTakeOverSignals(ctx, stop, term.restore)

	budget := newCamReconnectBudget()

	for {
		curSess, err := ensureSession()
		if err != nil {
			return controlErrorf(4, "error", "", "could not reach the relay: %v", err)
		}
		attempt, err := newCamAttempt(curSess, profile)
		if err != nil {
			return controlErrorf(4, "error", "", "%v", err)
		}
		currentAttempt.Store(attempt)
		cam := attempt.cam

		inner := curSess.baseInner(cam.requestID)
		inner["kind"] = profile.requestKind
		inner["expires_ts"] = cam.expiresTs
		inner["grant"] = attempt.grant
		if curSess.cfg.ClockSync && profile.requestKind == "camera" {
			inner["clock_sync"] = true
		}
		if err := curSess.seal("request", inner); err != nil {
			return controlErrorf(4, "error", "", "%v", err)
		}

		fmt.Printf("Waiting for %s to accept the %s request...\n", peerLabel(curSess.targetName, curSess.targetID), liveNoun(profile))

		resp, err := camAwaitStream(ctx, cfg, attempt, wsErrCh)
		if err != nil {
			class := classifyCamAwaitError(err, cam)
			switch class {
			case camRetryNever:
				if errors.Is(err, errCamRemoteStop) {
					return nil
				}
				return err
			case camRetryBusy:
				if !budget.allow() {
					return err
				}
				budget.record()
				fmt.Fprintf(os.Stderr, "phone busy; retrying in %s...\n", camBusyBackoff)
				select {
				case <-time.After(camBusyBackoff):
				case <-ctx.Done():
					return err
				}
				continue
			case camRetryTransport:
				if !budget.allow() {
					return err
				}
				budget.record()
				fmt.Fprintf(os.Stderr, "stream request failed (%v); reconnecting in %s...\n", err, camTransportRetryBackoff)
				select {
				case <-time.After(camTransportRetryBackoff):
				case <-ctx.Done():
					return err
				}
				continue
			}
		}

		if profile.requestKind == "camera" && curSess.cfg.ClockSync {
			camClockSync(ctx, curSess, cam, attempt.pongCh)
		}
		fmt.Printf("Streaming %s from %s — %s\n", liveNoun(profile), curSess.targetName, liveControlHelp(profile))

		stopKeepalive := camKeepalive(ctx, attempt.livenessCh, func(sentMs int64) error {
			cam.pingSentMs.Store(sentMs)
			return sendCamControl(curSess, cam, newCamPing(cam, sentMs))
		}, func() {
			if body, ok := resp.Body.(*pipeIdleBody); ok {
				body.reset()
			}
		})
		end, streamErr := camPumpStream(ctx, resp.Body, curSess, cam, player, wsErrCh, attempt.stoppedCh, controlsDead)
		stopKeepalive()
		_ = resp.Body.Close()

		switch end {
		case camStreamEndClean:
			// Deliberate policy: clean EOF is never retried. See the runLive
			// doc comment for the rationale.
			return streamErr
		case camStreamEndRemoteStop, camStreamEndPlayerExit, camStreamEndLocalStop:
			// Authenticated remote stop, player exit, and local q/SIGINT are
			// all terminal; no retry ever overrides an explicit stop.
			return streamErr
		case camStreamEndFrameAuth, camStreamEndFrameFormat:
			// Authentication and format failures indicate a protocol
			// violation or attack; retrying would just repeat it.
			return streamErr
		case camStreamEndTransport:
			if cam.stopRequested.Load() {
				// An explicit stop wins over any transport-level retry.
				return streamErr
			}
			// The old phone capture can outlive its broken pipe. Stop that exact
			// request before minting a replacement, or the phone correctly answers
			// busy and the original capture/lease leaks.
			stopAttempt(curSess, attempt)
			if !budget.allow() {
				return streamErr
			}
			budget.record()
			fmt.Fprintf(os.Stderr, "stream lost (%v); reconnecting in %s with a fresh request...\n", streamErr, camTransportRetryBackoff)
			select {
			case <-time.After(camTransportRetryBackoff):
			case <-ctx.Done():
				return streamErr
			}
			continue
		}
	}
}

// camKeepalive sends one non-picture ping at a time while a stream is active.
// Only a matching authenticated pong resets the pipe's idle deadline. A peer
// that does not implement pings keeps the old timeout behaviour. The returned
// stop function cancels and joins the timer goroutine before teardown continues.
func camKeepalive(
	ctx context.Context,
	pongs <-chan int64,
	sendPing func(int64) error,
	resetIdle func(),
) func() {
	keepCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(camKeepaliveInterval)
		defer timer.Stop()
		for {
			select {
			case <-keepCtx.Done():
				return
			case <-timer.C:
				sentMs := time.Now().UnixMilli()
				if err := sendPing(sentMs); err != nil {
					return
				}
				responseTimer := time.NewTimer(camKeepaliveResponseTimeout)
			waitForPong:
				for {
					select {
					case echo := <-pongs:
						if echo == sentMs {
							resetIdle()
							break waitForPong
						}
					case <-responseTimer.C:
						break waitForPong
					case <-keepCtx.Done():
						responseTimer.Stop()
						return
					}
				}
				responseTimer.Stop()
				timer.Reset(camKeepaliveInterval)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

var camClockSyncTimeout = 750 * time.Millisecond

func camClockSync(ctx context.Context, sess *requesterSession, cam *camSession, pongCh <-chan clockSyncSample) {
	sentMs := time.Now().UnixMilli()
	cam.pingSentMs.Store(sentMs)
	if err := sendCamControl(sess, cam, newCamPing(cam, sentMs)); err != nil {
		return
	}
	timer := time.NewTimer(camClockSyncTimeout)
	defer timer.Stop()
	select {
	case sample := <-pongCh:
		cam.clockOffsetMs.Store(sample.offsetMs)
		cam.clockRttMs.Store(sample.rttMs)
		cam.clockOffsetValid.Store(true)
	case <-timer.C:
	case <-ctx.Done():
	}
}

func camStopMatches(sess *requesterSession, cam *camSession, ctl camControl) bool {
	return ctl.action == "stop" && ctl.requestID == cam.requestID &&
		ctl.sessionID == cam.sessionID && ctl.requesterID == sess.requesterID
}

// camWSPump keeps the requester's relay link drained for declines and
// session-bound clock replies across every reconnect attempt. Other traffic
// is ignored. Teardown stays event-driven: no read deadline, and the loop
// ends with the link or context. The pump loads the current attempt through
// an atomic pointer on each message, so a retry swaps in fresh immutable IDs
// without restarting the reader; a decline or stop notice is routed to the
// attempt that owns it and the pump keeps running for the next attempt.
func camWSPump(
	ctx context.Context,
	sess *requesterSession,
	current *atomic.Pointer[camAttempt],
	wsErrCh chan<- error,
) {
	for {
		_, msgBytes, err := sess.client.ReadMessage()
		if err != nil {
			select {
			case wsErrCh <- err:
			case <-ctx.Done():
			}
			return
		}
		var envelope map[string]interface{}
		if json.Unmarshal(msgBytes, &envelope) != nil {
			continue
		}
		if envelopeString(envelope, "type") != "sealed" {
			continue
		}
		// The seal key is shared cluster-wide, so only envelopes addressed
		// to this ephemeral requester identity may be opened here.
		if envelopeString(envelope, "target_id") != sess.requesterID {
			continue
		}
		kind, inner, err := openSealed(sess.peerCryptoKey, envelope)
		if err != nil {
			continue
		}
		attempt := current.Load()
		if attempt == nil {
			continue
		}
		cam := attempt.cam
		switch kind {
		case "request_declined":
			if envelopeString(inner, "request_id") != cam.requestID {
				continue
			}
			reason := sanitizeDeclineReason(envelopeString(inner, "reason"))
			select {
			case attempt.declinedCh <- reason:
			case <-ctx.Done():
				return
			}
			// Keep pumping: a busy decline may be followed by a retry.
		case cam.profile.controlKind:
			ctl, ok := parseCamControl(inner)
			if !ok {
				continue
			}
			if ctl.action == "stop" {
				if !camStopMatches(sess, cam, ctl) {
					continue
				}
				cam.stopRequested.Store(true)
				fmt.Fprintln(os.Stderr, "phone stop notice received")
				select {
				case attempt.stoppedCh <- struct{}{}:
				case <-ctx.Done():
					return
				}
				// Keep pumping: the attempt loop decides whether the stop is
				// terminal; a stale stop must not kill a newer attempt.
				continue
			}
			if ctl.action != "pong" ||
				ctl.requestID != cam.requestID || ctl.sessionID != cam.sessionID ||
				ctl.requesterID != sess.requesterID || ctl.echoTs != cam.pingSentMs.Load() {
				continue
			}
			// Liveness is independent of optional clock math and of whether a
			// camera clock-sync consumer exists. Neither channel may block the
			// sole WebSocket reader during a static screen session.
			select {
			case attempt.livenessCh <- ctl.echoTs:
			default:
			}
			sample, ok := computeClockSync(ctl.echoTs, ctl.receivedTs, ctl.ts, time.Now().UnixMilli())
			if !ok {
				continue
			}
			select {
			case attempt.pongCh <- sample:
			default:
			}
		}
	}
}

// camStreamClient is the receiver's dedicated client. Dial-phase and
// started-stream deadlines are separate so a slow accept keeps its full
// window. The request context cancels the dial when the command ends. The
// dialer bounds both socket buffers: a default multi-megabyte
// receive buffer silently stages seconds of camera frames in the kernel
// when the reader falls behind, and the viewer watches the past. The 256 KiB
// live-video bound matches the relay's low-latency pipe and the phone's
// dedicated live socket; control and file transports keep their larger buffers.
var camStreamClient = &http.Client{
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := &net.Dialer{
				Control: func(network, address string, c syscall.RawConn) error {
					_ = c.Control(func(fd uintptr) {
						setCamSocketBuffers(int(fd))
					})
					return nil
				},
			}
			conn, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetNoDelay(true)
			}
			return conn, nil
		},
	},
}

// camSocketBufferBytes bounds the receiver's kernel socket queue. Best
// effort: a stack that refuses the size keeps its default rather than
// failing the connection.
const camSocketBufferBytes = 256 * 1024

// camPipeURL is the desktop's receiver address on the relay's existing /pipe
// endpoint; transfer_id is the derived camera session id.
// camPipeURL builds the receiver's GET.
//
// It must dial through the same route the WebSocket used — chunkBaseAddr, not
// cfg.RelayAddr. The configured address is only reachable inside the VPN
// tunnel; off-tunnel the relay is reached through the access key's forwarder
// on loopback. Dialling the raw address with the VPN off meant the GET never
// reached the relay: the phone accepted, started the camera, and the desktop
// sat on "Waiting to accept" forever, because the rendezvous could never pair
// the two sides. Same defect the chunk transport had.
func camPipeURL(cfg Config, sessionID string) string {
	return fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=receiver&flush=1",
		chunkBaseAddr(cfg), url.QueryEscape(sessionID))
}

// camDialStream performs one receiver GET. The token rides in a header, not
// the URL. A 504 is the relay's rendezvous timeout, not an error to surface.
func camDialStream(ctx context.Context, cfg Config, relayToken, sessionID string) (*http.Response, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	headerTimer := time.AfterFunc(camDialHeaderTimeout, cancel)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, camPipeURL(cfg, sessionID), nil)
	if err != nil {
		headerTimer.Stop()
		cancel()
		return nil, err
	}
	req.Header.Set("X-Gaur-Token", relayToken)
	resp, err := camStreamClient.Do(req)
	if err != nil {
		rendezvous := !headerTimer.Stop() && ctx.Err() == nil
		cancel()
		if rendezvous {
			return nil, errCamRendezvousTimeout
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		if !headerTimer.Stop() {
			_ = resp.Body.Close()
			cancel()
			return nil, errCamRendezvousTimeout
		}
		// Only a started stream gets the rolling idle deadline. A slow manual
		// accept still gets the relay's full rendezvous window and redial loop.
		idleTimer := time.AfterFunc(camStreamIdleTimeout, cancel)
		resp.Body = &pipeIdleBody{
			ReadCloser:  resp.Body,
			timer:       idleTimer,
			idleTimeout: camStreamIdleTimeout,
			cancel:      cancel,
		}
		return resp, nil
	}
	headerTimer.Stop()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
	cancel()
	if resp.StatusCode == http.StatusGatewayTimeout {
		return nil, errCamRendezvousTimeout
	}
	return nil, fmt.Errorf("relay returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

// camAwaitStream dials the pipe until the phone opens the sender side or the
// accept window closes. The relay bounds one rendezvous attempt at its own
// 60-second timeout with a 504; the desktop re-dials on each 504 until
// expires_ts and never starts a dial after it. A decline arriving on the
// relay link wins over any dial outcome. All attempt-scoped channels come
// from the camAttempt so a retry gets fresh ones.
func camAwaitStream(
	ctx context.Context,
	cfg Config,
	attempt *camAttempt,
	wsErrCh <-chan error,
) (*http.Response, error) {
	cam := attempt.cam
	streamCh := make(chan *http.Response, 1)
	dialErrCh := make(chan error, 1)

	go func() {
		for {
			started := time.Now()
			resp, err := camDialStream(ctx, cfg, cam.sess.relayToken, cam.sessionID)
			if err == nil {
				select {
				case streamCh <- resp:
				case <-ctx.Done():
					_ = resp.Body.Close()
				}
				return
			}
			if errors.Is(err, errCamRendezvousTimeout) {
				if time.Now().UnixMilli() >= cam.expiresTs {
					err = errCamRequestExpired
				} else {
					if elapsed := time.Since(started); elapsed < camRedialFloor {
						select {
						case <-time.After(camRedialFloor - elapsed):
						case <-ctx.Done():
						}
					}
					continue
				}
			}
			select {
			case dialErrCh <- err:
			case <-ctx.Done():
			}
			return
		}
	}()

	for {
		select {
		case resp := <-streamCh:
			return resp, nil
		case err := <-dialErrCh:
			return nil, camDialFailure(err, cam.sess.targetName, cam.profile)
		case reason := <-attempt.declinedCh:
			return nil, controlErrorf(1, "declined", reason, "camera request declined")
		case err := <-wsErrCh:
			return nil, controlErrorf(4, "error", "", "relay link lost while waiting: %v", err)
		case <-attempt.stoppedCh:
			cam.stopRequested.Store(true)
			return nil, errCamRemoteStop
		}
	}
}

// camDialFailure maps a dialer outcome to its pinned exit code: expiry
// without a stream is the timeout exit (3), anything else a transport
// failure (4).
func camDialFailure(err error, targetName string, profiles ...liveProfile) error {
	profile := cameraProfile
	if len(profiles) > 0 {
		profile = profiles[0]
	}
	if errors.Is(err, errCamRequestExpired) {
		return controlErrorf(3, "timeout", "", "%s request expired before %s started the stream", liveNoun(profile), targetName)
	}
	return controlErrorf(4, "error", "", "%v", err)
}

// camFrameResult is one decrypted frame off the pump goroutine, or the
// terminal error that ended the stream.
type camFrameResult struct {
	data []byte
	// at is when the frame finished arriving and authenticating, which is the
	// latest point the pipeline can be blamed for. Everything after this is
	// the player.
	at        time.Time
	timestamp *liveTimestamp
	err       error
}

// camPumpFrames decrypts every frame of the pipe body and forwards the
// plaintext records on ch. It stops at the first error, including the clean
// io.EOF at a frame boundary.
func camPumpFrames(ctx context.Context, body io.Reader, cam *camSession, ch chan<- camFrameResult) {
	reader := newLiveFrameReader(body, cam.frameKey, cam.sessionID, cam.profile.aadPrefix)
	for {
		data, err := reader.next()
		if err != nil && cam.stopRequested.Load() && errors.Is(err, io.ErrUnexpectedEOF) {
			// An intentional local or authenticated remote stop can close the
			// sender between records. Discard only that incomplete final record;
			// unexpected network truncation still follows the transport-error
			// path when stop was not requested.
			data, err = nil, io.EOF
		}
		result := camFrameResult{data: data, at: time.Now(), err: err}
		if err == nil {
			result.timestamp = parseLiveTimestamp(data)
		}
		select {
		case ch <- result:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// camPumpStream decrypts the frame stream into the player and reports how the
// attempt ended. The camStreamEnd return lets the reconnect loop distinguish
// a clean EOF (no retry) from a transport drop (retry within budget) and from
// a frame authentication/format failure (never retry). Clean stream EOF,
// remote stop, local stop, and player exit all print the stats line; a
// framing or authentication failure aborts after killing the player. The key
// loop is owned by runLive for the command lifetime, not per attempt.
func camPumpStream(
	ctx context.Context,
	body io.Reader,
	sess *requesterSession,
	cam *camSession,
	player camPlayer,
	wsErrCh <-chan error,
	stoppedCh <-chan struct{},
	controlsDead *atomic.Bool,
) (camStreamEnd, error) {
	cmd, stdin, err := startCamPlayer(player)
	if err != nil {
		return camStreamEndTransport, controlErrorf(4, "error", "", "could not start %s: %v", player.name, err)
	}

	latencySending := &atomic.Bool{}

	// Two frames of slack. Every queued frame is a frame the viewer has not
	// seen, so depth is delay: four was 133 ms at 30 fps. Two absorbs a
	// scheduling hiccup without letting the queue become the latency. Arbitrary
	// dropping would corrupt HEVC references; the backlog filter below resumes
	// only at a fresh IDR.
	frameCh := make(chan camFrameResult, 2)
	go camPumpFrames(ctx, body, cam, frameCh)
	playerCh := make(chan error, 1)
	go func() { playerCh <- cmd.Wait() }()

	started := time.Now()
	var frames int
	var payload int64
	playerGone := false
	lat := &camLatency{}
	dropper := &camBacklogDropper{}
	stats := func() {
		// Closing stdin is the player's own stream end: mpv and ffmpeg both
		// exit on their own; anything that ignores EOF is killed after the
		// drain window instead of hanging the CLI open. When the player
		// already exited there is nothing left to wait for — the single
		// exit report was consumed by the select below.
		_ = stdin.Close()
		if !playerGone {
			select {
			case <-playerCh:
			case <-time.After(camPlayerDrainTimeout):
				_ = cmd.Process.Kill()
				<-playerCh
			}
		}
		fmt.Println(camStatsLineForProfile(cam.profile, frames, payload, time.Since(started)))
		if line := lat.line(); line != "" {
			fmt.Println(line)
		}
		if line := lat.emittedLine(); line != "" {
			fmt.Println(line)
		}
		if dropper.droppedFrames > 0 {
			fmt.Printf("backlog: dropped %d frames in %d sync catch(es)\n", dropper.droppedFrames, dropper.dropEpisodes)
		}
	}

	for {
		select {
		case res := <-frameCh:
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					stats()
					if cam.stopRequested.Load() {
						return camStreamEndLocalStop, nil
					}
					return camStreamEndClean, nil
				}
				end := classifyCamFrameError(res.err)
				_ = cmd.Process.Kill()
				<-playerCh
				return end, controlErrorf(4, "error", "", "%v", res.err)
			}
			frames++
			payload += int64(len(res.data))
			lat.arrive(res.at)
			lat.clockOffsetMs = cam.clockOffsetMs.Load()
			lat.clockRttMs = cam.clockRttMs.Load()
			lat.clockOffsetValid = sess.cfg.ClockSync && cam.clockOffsetValid.Load()
			encodeDelay, hasEncodeDelay := lat.timestamp(res.at, res.timestamp)
			if sess.cfg.ClockSync && !controlsDead.Load() {
				reportAt := time.Now()
				var delayMs, rttMs int64
				var ok bool
				if hasEncodeDelay {
					delayMs, rttMs, ok = lat.congestionReport(reportAt, encodeDelay)
				}
				if !ok {
					delayMs, rttMs, ok = lat.latencyReport(reportAt)
				}
				if ok {
					if ctl, err := newCamLatencyControl(cam, delayMs, rttMs); err == nil &&
						latencySending.CompareAndSwap(false, true) {
						go func(control camControl) {
							defer latencySending.Store(false)
							if err := sendCamControl(sess, cam, control); err != nil {
								controlsDead.Store(true)
							}
						}(ctl)
					}
				}
			}
			stale := hasEncodeDelay && encodeDelay >= camBacklogDropThreshold
			emitted := dropper.filter(res.data, stale)
			for _, frame := range emitted {
				if _, err := stdin.Write(frame); err != nil {
					// The player went away (window closed). The phone notices
					// through the relay as the receiver GET drops; nothing more
					// is sent.
					stats()
					return camStreamEndPlayerExit, nil
				}
			}
			if len(emitted) > 0 {
				lat.emitted(res.at, encodeDelay, hasEncodeDelay)
				lat.handoff(time.Since(res.at))
			}
		case <-stoppedCh:
			stats()
			return camStreamEndRemoteStop, nil
		case <-playerCh:
			playerGone = true
			stats()
			return camStreamEndPlayerExit, nil
		case err := <-wsErrCh:
			controlsDead.Store(true)
			fmt.Fprintf(os.Stderr, "control channel lost (%v); keys are disabled, stream continues\n", err)
		}
	}
}

// camKeyLoop turns raw keypresses into sealed cam_control envelopes while the
// stream runs: t toggles the torch, f flips the lens, 1/2/3 switch the
// quality tier, q stops the session. Unknown bytes — including the newlines
// a cooked terminal insists on — are ignored. The desktop owns the torch
// alternation because the phone reports nothing back: each press flips the
// state this side last requested. The loop runs for the command lifetime and
// loads both the current attempt and the current session through atomic /
// mutex-protected getters, so a reconnect that re-opens the relay link swaps
// in fresh immutable IDs and a live socket without restarting the reader;
// keys pressed between attempts are ignored.
func camKeyLoop(in io.Reader, getSess func() *requesterSession, current *atomic.Pointer[camAttempt], dead *atomic.Bool) {
	torchOn := false
	buf := make([]byte, 1)
	for {
		if _, err := in.Read(buf); err != nil {
			return
		}
		attempt := current.Load()
		if attempt == nil {
			continue
		}
		sess := getSess()
		if sess == nil {
			continue
		}
		cam := attempt.cam
		var (
			ctl camControl
			err error
		)
		if cam.profile.requestKind == "screen" && (buf[0] == 't' || buf[0] == 'T' || buf[0] == 'f' || buf[0] == 'F') {
			continue // torch and lens are camera-only controls
		}
		switch buf[0] {
		case 't', 'T':
			torchOn = !torchOn
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "torch", torchOn, "")
		case 'f', 'F':
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "lens", false, "")
		case '1':
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "tier", false, "high")
		case '2':
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "tier", false, "balanced")
		case '3':
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "tier", false, "low")
		case 'q', 'Q':
			cam.stopRequested.Store(true)
			ctl, err = newCamControl(cam.requestID, cam.sessionID, "stop", false, "")
		default:
			continue
		}
		if err != nil {
			continue // unreachable: every case passes a pinned action
		}
		if dead.Load() {
			fmt.Fprintln(os.Stderr, "control channel lost; key ignored")
			continue
		}
		if err := sendCamControl(sess, cam, ctl); err != nil {
			dead.Store(true)
			fmt.Fprintln(os.Stderr, "control channel lost; further keys are disabled")
		}
	}
}

// camTakeOverSignals reroutes SIGINT and SIGTERM for the life of the cam
// command. main's global handler exits 130 on the spot; a live camera stream
// must first deliver the sealed "stop" control so the phone tears its session
// down instead of streaming into the relay's buffer until the idle sweep,
// and only then exit with the conventional interrupt code.
func camTakeOverSignals(ctx context.Context, stop func(), restore func()) {
	sigCh := make(chan os.Signal, 1)
	signal.Reset(syscall.SIGINT, syscall.SIGTERM)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			stop()
			restore()
			os.Exit(130)
		case <-ctx.Done():
			signal.Stop(sigCh)
		}
	}()
}

// camTerminal is the raw-mode handle for the key loop. A zero value restores
// nothing.
type camTerminal struct {
	restoreFn func()
}

func (t camTerminal) restore() {
	if t.restoreFn != nil {
		t.restoreFn()
	}
}

// enterCamRawMode puts a terminal stdin into raw mode so single keypresses
// reach the control loop without Enter. The standard library has no portable
// termios, so this shells out to stty; anywhere stty is missing or stdin is
// not a terminal it is a no-op and keys need Enter instead. The saved state
// is restored on every exit path of the command.
func enterCamRawMode() camTerminal {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return camTerminal{}
	}
	saved, err := camStty("-g")
	if err != nil || saved == "" {
		return camTerminal{}
	}
	if _, err := camStty("raw", "-echo"); err != nil {
		return camTerminal{}
	}
	return camTerminal{restoreFn: func() { _, _ = camStty(saved) }}
}

// camStty runs stty against the command's own stdin.
func camStty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// camPlayer is the resolved sink for the decrypted HEVC elementary stream.
type camPlayer struct {
	name string
	args []string
}

// camLoopbackPattern pins the v4l2 loopback device shape: the ffmpeg command
// writes into a real kernel video device node, not an arbitrary path.
var camLoopbackPattern = regexp.MustCompile(`^/dev/video[0-9]+$`)

// camPlayerArgs builds the player command line for the three output modes
// without touching the filesystem: the pinned low-latency mpv window by
// default, ffmpeg into a v4l2 loopback device for --loopback, or the
// caller's own command for --player, which receives the HEVC stream on stdin
// verbatim.
func camPlayerArgs(loopDev, playerOverride string) (camPlayer, error) {
	switch {
	case loopDev != "" && playerOverride != "":
		return camPlayer{}, usageControlError("--loopback and --player are mutually exclusive")
	case playerOverride != "":
		fields := strings.Fields(playerOverride)
		if len(fields) == 0 {
			return camPlayer{}, usageControlError("--player needs a command")
		}
		// A bare player command (e.g. "--player mpv") has no stdin
		// positional, so the player would print its usage and exit before
		// the first frame. Append "-" — the ffmpeg-family stdin target —
		// unless the override already names one, in which case the caller
		// knows exactly what they want.
		args := fields[1:]
		if !slices.Contains(args, "-") {
			args = append(args, "-")
		}
		return camPlayer{name: fields[0], args: args}, nil
	case loopDev != "":
		if !camLoopbackPattern.MatchString(loopDev) {
			return camPlayer{}, usageControlError("--loopback expects a /dev/videoN device node")
		}
		return camPlayer{
			name: "ffmpeg",
			args: []string{
				// AVFMT_FLAG_NOBUFFER discards probe packets and parameter sets on
				// raw HEVC input, starting the decoder mid-GOP. Keep probing enabled.
				"-analyzeduration", "0", "-probesize", "4096",
				"-f", "hevc", "-i", "-", "-pix_fmt", "yuv420p",
				"-flush_packets", "1", "-f", "v4l2", loopDev,
			},
		}, nil
	default:
		return camPlayer{
			name: "mpv",
			args: []string{
				"--no-cache",
				"--profile=low-latency",
				// Untimed renders each frame the moment it arrives
				// instead of pacing to the stream's frame rate, which
				// alone was worth tens of milliseconds of lag.
				"--untimed",
				"--demuxer-lavf-format=hevc",
				"--demuxer-lavf-analyzeduration=0",
				"--demuxer-lavf-probesize=4096",
				// --no-cache turns off the stream cache but leaves the
				// demuxer's own read-ahead, which is sized for playback
				// rather than for a live view. Bound it: a live view has
				// nothing to seek and nothing to read ahead for.
				"--demuxer-max-bytes=64KiB",
				"--demuxer-max-back-bytes=0",
				"--hwdec=auto",
				"-",
			},
		}, nil
	}
}

// buildCamPlayer resolves the player executable after building its command
// line, so a missing player is a fast, clear failure.
func buildCamPlayer(loopDev, playerOverride string) (camPlayer, error) {
	player, err := camPlayerArgs(loopDev, playerOverride)
	if err != nil {
		return camPlayer{}, err
	}
	if _, err := exec.LookPath(player.name); err != nil {
		hint := "install it to view the camera stream (e.g. sudo apt install mpv)"
		if player.name == "ffmpeg" {
			hint = "install ffmpeg for --loopback output (e.g. sudo apt install ffmpeg)"
		}
		return camPlayer{}, controlErrorf(4, "error", "", "%s is not installed or not in PATH; %s", player.name, hint)
	}
	return player, nil
}

// startCamPlayer launches the player with the HEVC elementary stream on
// stdin. The player owns the terminal's output; the CLI adds only its own
// one-line status messages.
func startCamPlayer(player camPlayer) (*exec.Cmd, io.WriteCloser, error) {
	cmd := exec.Command(player.name, player.args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return cmd, stdin, nil
}

// camStatsLine is the short teardown summary: frames received (== decrypted),
// wall-clock seconds of the stream, and the approximate plaintext bitrate.
// camStallGap is the inter-frame gap that reads as a visible freeze at the
// bitrates this stream runs at. A 30 fps stream delivers a frame every 33 ms;
// anything over three frame times is the pipeline hiccuping, not the camera.
const camStallGap = 100 * time.Millisecond

// camLatencyWindow bounds the sample buffer. A long session produces
// millions of frames and the interesting question is "how is it now", so the
// window keeps the most recent samples and forgets the rest.
const camLatencyWindow = 4096

// camLatency measures arrival gaps and player handoff directly. When the
// phone includes optional SEI timestamps and session clock sync succeeds, it
// also reports encode-to-arrival and capture-to-arrival. Monotonic deltas keep
// later wall-clock adjustments from poisoning the baseline; implausible values
// are discarded instead of being presented as latency.
type camLatency struct {
	last                time.Time
	frames              int
	stalls              int
	total               time.Duration
	gaps                []time.Duration
	handoffs            []time.Duration
	encodeDelays        []time.Duration
	captureDelays       []time.Duration
	emittedEncodeDelays []time.Duration
	emittedGaps         []time.Duration
	emittedLast         time.Time
	emittedStalls       int
	encodeBaseline      liveLatencyBaseline
	captureBaseline     liveLatencyBaseline
	clockOffsetMs       int64
	clockRttMs          int64
	clockOffsetValid    bool
	lastLatencyReport   time.Time
}

type liveLatencyBaseline struct {
	at          time.Time
	monotonicUs int64
	delay       time.Duration
	initialized bool
}

func (l *camLatency) arrive(at time.Time) {
	if !l.last.IsZero() {
		gap := at.Sub(l.last)
		if gap > camStallGap {
			l.stalls++
		}
		l.total += gap
		l.gaps = appendSample(l.gaps, gap)
	}
	l.last = at
	l.frames++
}

func (l *camLatency) handoff(d time.Duration) {
	l.handoffs = appendSample(l.handoffs, d)
}

func (l *camLatency) emitted(at time.Time, delay time.Duration, ok bool) {
	if !l.emittedLast.IsZero() {
		gap := at.Sub(l.emittedLast)
		if gap > camStallGap {
			l.emittedStalls++
		}
		l.emittedGaps = appendSample(l.emittedGaps, gap)
	}
	l.emittedLast = at
	if ok {
		l.emittedEncodeDelays = appendSample(l.emittedEncodeDelays, delay)
	}
}

func (l *camLatency) emittedLine() string {
	if len(l.emittedGaps) < 2 {
		return ""
	}
	p50, p95 := camPercentiles(l.emittedGaps)
	return fmt.Sprintf("emitted: gap p50=%s p95=%s max=%s · %d stalls (>%s)",
		ms(p50), ms(p95), ms(camMax(l.emittedGaps)), l.emittedStalls, camStallGap)
}

func (l *camLatency) timestamp(at time.Time, sample *liveTimestamp) (time.Duration, bool) {
	if sample == nil || !l.clockOffsetValid {
		return 0, false
	}
	before := len(l.encodeDelays)
	l.encodeDelays = appendLiveLatencySample(
		l.encodeDelays, &l.encodeBaseline, at, sample.encodeUnixMs-l.clockOffsetMs, sample.encodeMonotonicUs,
	)
	encodeOK := len(l.encodeDelays) > before
	if sample.captureValid {
		var captureMonotonicUs int64
		if sample.version >= 2 {
			captureMonotonicUs = sample.presentationUs
		}
		l.captureDelays = appendLiveLatencySample(
			l.captureDelays, &l.captureBaseline, at, sample.captureUnixMs-l.clockOffsetMs, captureMonotonicUs,
		)
	}
	if !encodeOK {
		return 0, false
	}
	return l.encodeDelays[len(l.encodeDelays)-1], true
}

func (l *camLatency) latencyReport(now time.Time) (int64, int64, bool) {
	if !l.clockOffsetValid || len(l.encodeDelays) < 10 ||
		now.Sub(l.lastLatencyReport) < 2*time.Second {
		return 0, 0, false
	}
	start := len(l.encodeDelays) - 30
	if start < 0 {
		start = 0
	}
	median, _ := camPercentiles(l.encodeDelays[start:])
	delayMs, rttMs := l.reportValues(median)
	l.lastLatencyReport = now
	return delayMs, rttMs, true
}

// congestionReport emits the current frame's delay immediately, bounded to
// one report per interval. The periodic median remains useful for sustained
// congestion, but it can miss a short stall and its entire backlog drain.
func (l *camLatency) congestionReport(now time.Time, delay time.Duration) (int64, int64, bool) {
	if !l.clockOffsetValid || len(l.encodeDelays) == 0 || delay < camBacklogDropThreshold ||
		now.Sub(l.lastLatencyReport) < camCongestionReportInterval {
		return 0, 0, false
	}
	delayMs, rttMs := l.reportValues(delay)
	l.lastLatencyReport = now
	return delayMs, rttMs, true
}

func (l *camLatency) reportValues(delay time.Duration) (int64, int64) {
	delayMs := delay.Milliseconds()
	if delayMs < 1 {
		delayMs = 1
	}
	if delayMs > 600_000 {
		delayMs = 600_000
	}
	rttMs := l.clockRttMs
	if rttMs < 1 {
		rttMs = 1
	}
	return delayMs, rttMs
}

func appendLiveLatencySample(
	window []time.Duration,
	baseline *liveLatencyBaseline,
	at time.Time,
	unixMs int64,
	monotonicUs int64,
) []time.Duration {
	raw, ok := liveClockDelay(at, unixMs)
	if !ok {
		return window
	}
	if !baseline.initialized {
		baseline.at = at
		baseline.monotonicUs = monotonicUs
		baseline.delay = raw
		baseline.initialized = true
		return appendSample(window, raw)
	}
	if monotonicUs > 0 && baseline.monotonicUs > 0 {
		delta, ok := liveMonotonicDelay(at, baseline.at, monotonicUs, baseline.monotonicUs)
		if !ok {
			return window
		}
		return appendSample(window, baseline.delay+delta)
	}
	// Version 1 has no encode monotonic timestamp. Capture has always carried
	// presentationUs, so only the encode side needs this compatibility path.
	return appendSample(window, raw)
}

func liveMonotonicDelay(at, baselineAt time.Time, monotonicUs, baselineUs int64) (time.Duration, bool) {
	elapsedUs := monotonicUs - baselineUs
	if elapsedUs < 0 || elapsedUs > 86_400_000_000 {
		return 0, false
	}
	wall := at.Sub(baselineAt)
	if wall < -24*time.Hour || wall > 24*time.Hour {
		return 0, false
	}
	delta := wall - time.Duration(elapsedUs)*time.Microsecond
	if delta < -24*time.Hour || delta > 24*time.Hour {
		return 0, false
	}
	return delta, true
}

func liveClockDelay(at time.Time, unixMs int64) (time.Duration, bool) {
	delta := at.UnixMilli() - unixMs
	// A bad clock or a forged timestamp must not overflow Duration or poison
	// the percentile window. Legitimate clock offsets are reported separately
	// during device verification rather than hidden by clamping.
	if delta < -86_400_000 || delta > 86_400_000 {
		return 0, false
	}
	return time.Duration(delta) * time.Millisecond, true
}

// line is empty until there are enough frames for a percentile to mean
// anything, so a one-frame session prints no pipeline line at all.
func (l *camLatency) line() string {
	if len(l.gaps) < 2 {
		return ""
	}
	gapP50, gapP95 := camPercentiles(l.gaps)
	handP50, handP95 := camPercentiles(l.handoffs)
	mean := time.Duration(0)
	if l.frames > 1 {
		mean = l.total / time.Duration(l.frames-1)
	}
	line := fmt.Sprintf(
		"pipeline: gap p50=%s p95=%s mean=%s · handoff p50=%s p95=%s · %d stalls (>%s)",
		ms(gapP50), ms(gapP95), ms(mean), ms(handP50), ms(handP95), l.stalls, camStallGap,
	)
	if l.clockOffsetValid {
		line += fmt.Sprintf(" · clock rtt=%dms", l.clockRttMs)
	}
	if len(l.encodeDelays) >= 2 {
		p50, p95 := camPercentiles(l.encodeDelays)
		line += fmt.Sprintf(" · encode p50=%s p95=%s max=%s", ms(p50), ms(p95), ms(camMax(l.encodeDelays)))
	}
	if len(l.emittedEncodeDelays) >= 2 {
		p50, p95 := camPercentiles(l.emittedEncodeDelays)
		line += fmt.Sprintf(" · emitted encode p50=%s p95=%s max=%s", ms(p50), ms(p95), ms(camMax(l.emittedEncodeDelays)))
	}
	if len(l.captureDelays) >= 2 {
		p50, p95 := camPercentiles(l.captureDelays)
		line += fmt.Sprintf(" · capture p50=%s p95=%s", ms(p50), ms(p95))
	}
	return line
}

func appendSample(window []time.Duration, d time.Duration) []time.Duration {
	if len(window) < camLatencyWindow {
		return append(window, d)
	}
	copy(window, window[1:])
	window[len(window)-1] = d
	return window
}

func camMax(samples []time.Duration) time.Duration {
	var max time.Duration
	for _, sample := range samples {
		if sample > max {
			max = sample
		}
	}
	return max
}

// camPercentiles returns p50 and p95, sorting a copy so the caller's window
// keeps its insertion order.
func camPercentiles(samples []time.Duration) (time.Duration, time.Duration) {
	if len(samples) == 0 {
		return 0, 0
	}
	sorted := append([]time.Duration(nil), samples...)
	slices.Sort(sorted)
	at := func(p float64) time.Duration {
		idx := int(float64(len(sorted)-1) * p)
		return sorted[idx]
	}
	return at(0.50), at(0.95)
}

// ms renders a duration at millisecond resolution, which is the scale these
// numbers live at; sub-millisecond precision would just be noise.
func ms(d time.Duration) string {
	return fmt.Sprintf("%dms", d.Milliseconds())
}

func camStatsLine(frames int, payloadBytes int64, elapsed time.Duration) string {
	return camStatsLineForProfile(cameraProfile, frames, payloadBytes, elapsed)
}

func camStatsLineForProfile(profile liveProfile, frames int, payloadBytes int64, elapsed time.Duration) string {
	secs := elapsed.Seconds()
	bitrateSecs := secs
	if bitrateSecs < 0.1 {
		bitrateSecs = 0.1
	}
	kbps := int64(float64(payloadBytes) * 8 / 1000 / bitrateSecs)
	return fmt.Sprintf("%s stream ended: %d frames, %.1fs, ~%d kbps", liveStatsNoun(profile), frames, secs, kbps)
}

// camExit prints the cam command's failure form and exits. A decline prints
// the pinned bare word "declined" (exit 1); every other failure uses the
// control-error line with its mapped code.
func camExit(err error) {
	if controlExitCode(err) == 1 {
		fmt.Println("declined")
		os.Exit(1)
	}
	printControlError(err, false)
}
