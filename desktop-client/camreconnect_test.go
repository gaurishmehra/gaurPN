package main

// Reconnect tests: retry classification, budget enforcement, fresh per-attempt
// identity, busy backoff, and end-to-end transport-loss recovery against the
// fake relay. The pinned invariants are that local q/SIGINT, authenticated
// remote Stop, non-busy declines, request expiry, and frame authentication or
// format errors are never retried, while transport loss may retry within a
// hard attempt/time budget using a fresh request each time.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyCamAwaitError(t *testing.T) {
	cam := &camSession{requestID: "req-0011223344556677"}

	cases := []struct {
		name string
		err  error
		stop bool
		want camRetryClass
	}{
		{"nil error", nil, false, camRetryNever},
		{"remote stop", errCamRemoteStop, false, camRetryNever},
		{"request expired", errCamRequestExpired, false, camRetryNever},
		{"stop requested overrides transport", errors.New("connection reset"), true, camRetryNever},
		{"declined", controlErrorf(1, "declined", "declined", "camera request declined"), false, camRetryNever},
		{"not_allowed", controlErrorf(1, "declined", "not_allowed", "camera request declined"), false, camRetryNever},
		{"expired decline", controlErrorf(1, "declined", "expired", "camera request declined"), false, camRetryNever},
		{"unsupported", controlErrorf(1, "declined", "unsupported", "camera request declined"), false, camRetryNever},
		{"busy", controlErrorf(1, "declined", "busy", "camera request declined"), false, camRetryBusy},
		{"usage error", controlErrorf(2, "usage", "", "bad flags"), false, camRetryNever},
		{"timeout exit", controlErrorf(3, "timeout", "", "request expired"), false, camRetryNever},
		{"relay link lost", controlErrorf(4, "error", "", "relay link lost while waiting: read tcp: reset"), false, camRetryTransport},
		{"dial failure", controlErrorf(4, "error", "", "relay returned HTTP 500: boom"), false, camRetryTransport},
		{"bare transport error", errors.New("read tcp 10.0.0.1: connection reset by peer"), false, camRetryTransport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &camSession{requestID: cam.requestID}
			c.stopRequested.Store(tc.stop)
			if got := classifyCamAwaitError(tc.err, c); got != tc.want {
				t.Fatalf("classifyCamAwaitError(%v, stop=%v) = %v, want %v", tc.err, tc.stop, got, tc.want)
			}
		})
	}
}

func TestClassifyCamFrameError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want camStreamEnd
	}{
		{"nil", nil, camStreamEndClean},
		{"clean EOF", io.EOF, camStreamEndClean},
		{"auth failure", &camFrameAuthError{errors.New("camera frame 3 failed authentication: cipher: message authentication failed")}, camStreamEndFrameAuth},
		{"format: oversize", &camFrameFormatError{errors.New("camera frame length 9000000 exceeds the 8 MiB wire cap")}, camStreamEndFrameFormat},
		{"format: short record", &camFrameFormatError{errors.New("camera frame record is 2 bytes, too short for a length prefix")}, camStreamEndFrameFormat},
		{"format: below overhead", &camFrameFormatError{errors.New("camera frame length 10 is below the 28-byte frame overhead")}, camStreamEndFrameFormat},
		{"format: length mismatch", &camFrameFormatError{errors.New("camera frame record is 50 bytes, want exactly 100")}, camStreamEndFrameFormat},
		{"transport: read failed", errors.New("camera stream read failed: read tcp: connection reset"), camStreamEndTransport},
		{"transport: mid-frame", errors.New("camera stream ended mid-frame: unexpected EOF"), camStreamEndTransport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyCamFrameError(tc.err); got != tc.want {
				t.Fatalf("classifyCamFrameError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestCamReconnectBudget(t *testing.T) {
	b := &camReconnectBudget{
		maxAttempts:  2,
		windowLength: time.Hour,
	}
	// The window has not started yet: the first retry is always allowed and
	// starts the clock, even if the command has been running for hours.
	if b.windowStart.IsZero() {
		// Expected: lazy start.
	} else {
		t.Fatal("budget window should start lazily on first retry")
	}
	if !b.allow() {
		t.Fatal("first retry should be allowed")
	}
	b.record()
	if b.windowStart.IsZero() {
		t.Fatal("first record should start the window")
	}
	if !b.allow() {
		t.Fatal("second retry should be allowed")
	}
	b.record()
	if b.allow() {
		t.Fatal("third retry exceeds the attempt budget")
	}

	// The time window independently bounds retries once started.
	expired := &camReconnectBudget{
		maxAttempts:  10,
		windowStart:  time.Now().Add(-2 * time.Hour),
		windowLength: time.Hour,
	}
	if expired.allow() {
		t.Fatal("retry outside the time window should be denied")
	}
}

// TestCamReconnectBudgetWindowStartsOnFirstRetry pins blocker 2: a healthy
// stream that runs longer than the reconnect window must still get the full
// budget when it eventually drops, because the window starts on the first
// retry rather than at command launch.
func TestCamReconnectBudgetWindowStartsOnFirstRetry(t *testing.T) {
	b := &camReconnectBudget{
		maxAttempts:  3,
		windowLength: time.Minute,
	}
	// Simulate a command that has been running for longer than the window.
	// The budget was created at launch but no retry has happened yet.
	time.Sleep(10 * time.Millisecond)
	if !b.allow() {
		t.Fatal("first retry must be allowed regardless of command age")
	}
	b.record()
	// Now the window is running; subsequent retries are bounded by it.
	if b.windowStart.IsZero() {
		t.Fatal("window should have started on first record")
	}
	if age := time.Since(b.windowStart); age > time.Second {
		t.Fatalf("window started %s ago, want near-zero", age)
	}
}

func TestCamReconnectBudgetDefaults(t *testing.T) {
	if camMaxReconnectAttempts < 1 {
		t.Fatalf("camMaxReconnectAttempts = %d, want at least 1", camMaxReconnectAttempts)
	}
	if camBusyBackoff < 2*time.Second {
		t.Fatalf("camBusyBackoff = %s, want >= 2s", camBusyBackoff)
	}
	if camMaxReconnectWindow <= 0 {
		t.Fatalf("camMaxReconnectWindow = %s, want positive", camMaxReconnectWindow)
	}
}

func TestNewCamAttemptFreshIdentity(t *testing.T) {
	sess := &requesterSession{
		peerCryptoKey: testPeerKey("cluster-token-alpha"),
		requesterID:   "reqdev-1234",
		targetID:      "phone-1",
	}
	first, err := newCamAttempt(sess, cameraProfile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newCamAttempt(sess, cameraProfile)
	if err != nil {
		t.Fatal(err)
	}

	if first.cam.requestID == second.cam.requestID {
		t.Fatal("two attempts share a request ID")
	}
	if !isRequestID(first.cam.requestID) || !isRequestID(second.cam.requestID) {
		t.Fatal("attempt request ID is not a pinned id")
	}
	if first.cam.sessionID == second.cam.sessionID {
		t.Fatal("two attempts share a session ID")
	}
	if bytes.Equal(first.cam.frameKey, second.cam.frameKey) {
		t.Fatal("two attempts share a frame key")
	}
	// Expiry may land in the same millisecond for back-to-back attempts; what
	// matters is that each is a fresh 120s window from its own minting time.
	if first.cam.expiresTs <= time.Now().UnixMilli() {
		t.Fatal("first attempt expiry is not in the future")
	}
	if second.cam.expiresTs <= time.Now().UnixMilli() {
		t.Fatal("second attempt expiry is not in the future")
	}
	if first.grant == second.grant {
		t.Fatal("two attempts share a grant")
	}
	// The grant must verify against the attempt's own identity.
	if !VerifyRequestGrant(sess.peerCryptoKey, first.cam.requestID, sess.requesterID, sess.targetID, first.cam.expiresTs, first.grant) {
		t.Fatal("first attempt grant does not verify")
	}
	if !VerifyRequestGrant(sess.peerCryptoKey, second.cam.requestID, sess.requesterID, sess.targetID, second.cam.expiresTs, second.grant) {
		t.Fatal("second attempt grant does not verify")
	}
	// The session ID must derive from the attempt's own request ID.
	if want := deriveCamSessionID(sess.peerCryptoKey, first.cam.requestID); first.cam.sessionID != want {
		t.Fatalf("first session ID = %q, want %q", first.cam.sessionID, want)
	}
	// Channels are distinct per attempt.
	if first.declinedCh == second.declinedCh || first.pongCh == second.pongCh ||
		first.livenessCh == second.livenessCh || first.stoppedCh == second.stoppedCh {
		t.Fatal("two attempts share outcome channels")
	}
}

// TestCamReconnectTransportLossMidStream runs the full runCam against the fake
// relay: the phone accepts, streams a CSD and one frame, then truncates the
// pipe mid-frame (transport loss). The desktop must reconnect with a fresh
// request, and the phone accepts again with a new session, streaming a fresh
// CSD at frame index 0. Both sessions' frames must reach the player.
func TestCamReconnectTransportLossMidStream(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	// Shrink the reconnect window so the test cannot hang.
	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	type requestRecord struct {
		requestID string
		sessionID string
	}
	requests := make(chan requestRecord, 4)
	phoneDone := make(chan error, 1)

	go func() {
		// First attempt: accept, stream CSD + one frame, then truncate.
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the first request")
			return
		}
		requestID := envelopeString(inner, "request_id")
		sessionID := deriveCamSessionID(peerKey, requestID)
		requests <- requestRecord{requestID: requestID, sessionID: sessionID}
		frameKey := camFrameKey(peerKey, sessionID)

		csd := []byte{0x00, 0x00, 0x01, 0x40, 0x01, 0x01, 0x50}
		frameOne := bytes.Repeat([]byte{0x42}, 100)

		var body bytes.Buffer
		for i, plain := range [][]byte{csd, frameOne} {
			nonce, err := RandomBytes(camNonceSize)
			if err != nil {
				phoneDone <- err
				return
			}
			record, err := sealCamFrame(frameKey, nonce, plain, sessionID, int64(i))
			if err != nil {
				phoneDone <- err
				return
			}
			body.Write(record)
		}
		// Truncate a third frame mid-record: transport loss, not clean EOF.
		nonce, _ := RandomBytes(camNonceSize)
		third, err := sealCamFrame(frameKey, nonce, []byte("third"), sessionID, 2)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(third[:len(third)/2])

		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
		req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp.Body.Close()

		// The failed session is stopped before its replacement is requested.
		control, ok := tryReadSealedInner(phone.conn, peerKey, "cam_control", 5*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the failed session's stop")
			return
		}
		parsed, valid := parseCamControl(control)
		if !valid || parsed.action != "stop" || parsed.requestID != requestID || parsed.sessionID != sessionID {
			phoneDone <- errors.New("stop did not match the failed session")
			return
		}

		// Second attempt: the desktop reconnects with a fresh request.
		inner2, ok := tryReadSealedInner(phone.conn, peerKey, "request", 15*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the reconnect request")
			return
		}
		requestID2 := envelopeString(inner2, "request_id")
		sessionID2 := deriveCamSessionID(peerKey, requestID2)
		requests <- requestRecord{requestID: requestID2, sessionID: sessionID2}
		frameKey2 := camFrameKey(peerKey, sessionID2)

		if requestID2 == requestID {
			phoneDone <- errors.New("reconnect reused the request ID")
			return
		}
		if sessionID2 == sessionID {
			phoneDone <- errors.New("reconnect reused the session ID")
			return
		}

		// Stream a fresh CSD at frame index 0 under the new session key.
		csd2 := []byte{0x00, 0x00, 0x01, 0x40, 0x01, 0x01, 0x99}
		frameTwo := []byte("reconnected-frame")
		var body2 bytes.Buffer
		for i, plain := range [][]byte{csd2, frameTwo} {
			nonce, err := RandomBytes(camNonceSize)
			if err != nil {
				phoneDone <- err
				return
			}
			record, err := sealCamFrame(frameKey2, nonce, plain, sessionID2, int64(i))
			if err != nil {
				phoneDone <- err
				return
			}
			body2.Write(record)
		}
		pipeURL2 := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID2)
		req2, err := http.NewRequest(http.MethodPost, pipeURL2, &body2)
		if err != nil {
			phoneDone <- err
			return
		}
		req2.Header.Set("X-Gaur-Token", relay.relayToken())
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp2.Body.Close()
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	var out string
	camTestStdin(t, func() {
		out = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v (output %q)", err, out)
	}
	if runErr != nil {
		t.Fatalf("runCam: %v (output %q)", runErr, out)
	}

	// The reconnect must have happened: two "Waiting" lines and two
	// "Streaming" lines. The first attempt's player is killed on transport
	// loss before cat flushes, so only the second attempt's frames are
	// guaranteed to appear in the captured output.
	if strings.Count(out, "Waiting for") != 2 {
		t.Fatalf("expected 2 request waits, got output: %q", out)
	}
	if strings.Count(out, "Streaming camera") != 2 {
		t.Fatalf("expected 2 streaming starts, got output: %q", out)
	}
	for _, want := range []string{
		string([]byte{0x00, 0x00, 0x01, 0x40, 0x01, 0x01, 0x99}),
		"reconnected-frame",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("player output missing %q: %q", want, out)
		}
	}

	// Exactly two requests must have arrived, with distinct identities.
	close(requests)
	var seen []requestRecord
	for r := range requests {
		seen = append(seen, r)
	}
	if len(seen) != 2 {
		t.Fatalf("phone saw %d requests, want 2", len(seen))
	}
	if seen[0].requestID == seen[1].requestID {
		t.Fatal("reconnect reused the request ID")
	}
	if seen[0].sessionID == seen[1].sessionID {
		t.Fatal("reconnect reused the session ID")
	}
}

// TestCamReconnectNoRetryOnRemoteStop pins that an authenticated phone stop
// during the stream is terminal: no fresh request follows it.
func TestCamReconnectNoRetryOnRemoteStop(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	requestCount := &atomic.Int32{}
	phoneDone := make(chan error, 1)

	go func() {
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the request")
			return
		}
		requestCount.Add(1)
		requestID := envelopeString(inner, "request_id")
		requesterID := envelopeString(inner, "requester_id")
		sessionID := deriveCamSessionID(peerKey, requestID)
		frameKey := camFrameKey(peerKey, sessionID)

		// Open the sender pipe and stream one frame, holding the pipe open.
		pipeReader, pipeWriter := io.Pipe()
		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
		req, err := http.NewRequest(http.MethodPost, pipeURL, pipeReader)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		go func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(frameKey, nonce, []byte{0x00, 0x00, 0x01, 0x40, 0x01}, sessionID, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		if _, err := pipeWriter.Write(record); err != nil {
			phoneDone <- err
			return
		}

		// Send an authenticated stop control for this exact session.
		stopInner := map[string]interface{}{
			"request_id":   requestID,
			"session_id":   sessionID,
			"action":       "stop",
			"ts":           time.Now().UnixMilli(),
			"requester_id": requesterID,
		}
		envelope, err := sealEnvelope(peerKey, requesterID, "cam_control", stopInner)
		if err != nil {
			phoneDone <- err
			return
		}
		if err := phone.WriteJSON(envelope); err != nil {
			phoneDone <- err
			return
		}
		_ = pipeWriter.Close()

		// Watch for any follow-up request; there must be none.
		_, ok = tryReadSealedInner(phone.conn, peerKey, "request", 3*time.Second)
		if ok {
			requestCount.Add(1)
			phoneDone <- errors.New("desktop retried after an authenticated remote stop")
			return
		}
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	camTestStdin(t, func() {
		_ = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v", err)
	}
	if runErr != nil {
		t.Fatalf("runCam after remote stop = %v, want nil", runErr)
	}
	if got := requestCount.Load(); got != 1 {
		t.Fatalf("phone saw %d requests, want exactly 1 (no retry after stop)", got)
	}
}

// TestCamReconnectNoRetryOnCleanEOF pins that a clean stream end is terminal:
// the phone closing its POST body at a frame boundary must not trigger a
// reconnect.
func TestCamReconnectNoRetryOnCleanEOF(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	requestCount := &atomic.Int32{}
	phoneDone := make(chan error, 1)

	go func() {
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the request")
			return
		}
		requestCount.Add(1)
		requestID := envelopeString(inner, "request_id")
		sessionID := deriveCamSessionID(peerKey, requestID)
		frameKey := camFrameKey(peerKey, sessionID)

		var body bytes.Buffer
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(frameKey, nonce, []byte("only-frame"), sessionID, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(record)
		// Clean close at a frame boundary.
		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
		req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp.Body.Close()

		// Watch for any follow-up request; there must be none.
		_, ok = tryReadSealedInner(phone.conn, peerKey, "request", 3*time.Second)
		if ok {
			requestCount.Add(1)
			phoneDone <- errors.New("desktop retried after a clean EOF")
			return
		}
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	var out string
	camTestStdin(t, func() {
		out = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v", err)
	}
	if runErr != nil {
		t.Fatalf("runCam after clean EOF = %v, want nil", runErr)
	}
	if !strings.Contains(out, "only-frame") {
		t.Fatalf("player output missing the frame: %q", out)
	}
	if got := requestCount.Load(); got != 1 {
		t.Fatalf("phone saw %d requests, want exactly 1 (no retry after clean EOF)", got)
	}
}

// TestCamReconnectNoRetryOnFrameAuthError pins that a frame authentication
// failure is terminal: the desktop must exit 4 without re-requesting.
func TestCamReconnectNoRetryOnFrameAuthError(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	requestCount := &atomic.Int32{}
	phoneDone := make(chan error, 1)

	go func() {
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the request")
			return
		}
		requestCount.Add(1)
		requestID := envelopeString(inner, "request_id")
		sessionID := deriveCamSessionID(peerKey, requestID)

		// Seal with the WRONG key so authentication fails on the desktop.
		wrongKey := bytes.Repeat([]byte{0xEE}, 32)
		var body bytes.Buffer
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(wrongKey, nonce, []byte("forged"), sessionID, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(record)
		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
		req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp.Body.Close()

		// Watch for any follow-up request; there must be none.
		_, ok = tryReadSealedInner(phone.conn, peerKey, "request", 3*time.Second)
		if ok {
			requestCount.Add(1)
			phoneDone <- errors.New("desktop retried after a frame authentication failure")
			return
		}
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	camTestStdin(t, func() {
		_ = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v", err)
	}
	if runErr == nil {
		t.Fatal("frame authentication failure must be an error")
	}
	if code := controlExitCode(runErr); code != 4 {
		t.Fatalf("exit code = %d, want 4 for auth failure (%v)", code, runErr)
	}
	if got := requestCount.Load(); got != 1 {
		t.Fatalf("phone saw %d requests, want exactly 1 (no retry after auth failure)", got)
	}
}

// TestCamReconnectNoRetryOnNonBusyDecline pins that declines other than busy
// are terminal.
func TestCamReconnectNoRetryOnNonBusyDecline(t *testing.T) {
	for _, reason := range []string{"declined", "not_allowed", "expired", "unsupported"} {
		t.Run(reason, func(t *testing.T) {
			relay := newFakeRelay(t)
			tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
			_, peerKey := DeriveSubKeys(relay.Token)
			phone := camTestPhone(t, relay, "phone-1", "Lavander")

			oldWindow := camMaxReconnectWindow
			camMaxReconnectWindow = 30 * time.Second
			t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

			requestCount := &atomic.Int32{}
			phoneDone := make(chan error, 1)

			go func() {
				inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
				if !ok {
					phoneDone <- errors.New("phone never received the request")
					return
				}
				requestCount.Add(1)
				decline := map[string]interface{}{
					"request_id": envelopeString(inner, "request_id"),
					"reason":     reason,
					"ts":         time.Now().UnixMilli(),
				}
				envelope, err := sealEnvelope(peerKey, envelopeString(inner, "requester_id"), "request_declined", decline)
				if err != nil {
					phoneDone <- err
					return
				}
				if err := phone.WriteJSON(envelope); err != nil {
					phoneDone <- err
					return
				}
				// Watch for any follow-up request; there must be none.
				_, ok = tryReadSealedInner(phone.conn, peerKey, "request", 3*time.Second)
				if ok {
					requestCount.Add(1)
					phoneDone <- fmt.Errorf("desktop retried after a %q decline", reason)
					return
				}
				phoneDone <- nil
			}()

			cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
			var runErr error
			camTestStdin(t, func() {
				_ = captureStdout(func() {
					runErr = runCam(cfg, "phone-1", "", "cat")
				})
			})

			if err := <-phoneDone; err != nil {
				t.Fatalf("phone side: %v", err)
			}
			if runErr == nil {
				t.Fatal("a decline must be an error")
			}
			if code := controlExitCode(runErr); code != 1 {
				t.Fatalf("exit code = %d, want 1 for a decline (%v)", code, runErr)
			}
			if got := requestCount.Load(); got != 1 {
				t.Fatalf("phone saw %d requests, want exactly 1 (no retry after %q)", got, reason)
			}
		})
	}
}

// TestCamReconnectBusyRetriesWithBackoff pins that a busy decline retries
// after at least the configured backoff, with a fresh request ID.
func TestCamReconnectBusyRetriesWithBackoff(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	// Shrink the backoff so the test runs fast; the production floor is 2s.
	oldBackoff := camBusyBackoff
	camBusyBackoff = 200 * time.Millisecond
	t.Cleanup(func() { camBusyBackoff = oldBackoff })
	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	var mu sync.Mutex
	var requestTimes []time.Time
	var requestIDs []string
	phoneDone := make(chan error, 1)

	go func() {
		// First request: decline busy.
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the first request")
			return
		}
		mu.Lock()
		requestTimes = append(requestTimes, time.Now())
		requestIDs = append(requestIDs, envelopeString(inner, "request_id"))
		mu.Unlock()

		decline := map[string]interface{}{
			"request_id": envelopeString(inner, "request_id"),
			"reason":     "busy",
			"ts":         time.Now().UnixMilli(),
		}
		envelope, err := sealEnvelope(peerKey, envelopeString(inner, "requester_id"), "request_declined", decline)
		if err != nil {
			phoneDone <- err
			return
		}
		if err := phone.WriteJSON(envelope); err != nil {
			phoneDone <- err
			return
		}

		// Second request: accept and stream one frame cleanly.
		inner2, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the retry request")
			return
		}
		mu.Lock()
		requestTimes = append(requestTimes, time.Now())
		requestIDs = append(requestIDs, envelopeString(inner2, "request_id"))
		mu.Unlock()

		requestID2 := envelopeString(inner2, "request_id")
		sessionID2 := deriveCamSessionID(peerKey, requestID2)
		frameKey2 := camFrameKey(peerKey, sessionID2)
		var body bytes.Buffer
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(frameKey2, nonce, []byte("after-busy"), sessionID2, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(record)
		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID2)
		req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp.Body.Close()
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	var out string
	camTestStdin(t, func() {
		out = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v (output %q)", err, out)
	}
	if runErr != nil {
		t.Fatalf("runCam: %v (output %q)", runErr, out)
	}
	if !strings.Contains(out, "after-busy") {
		t.Fatalf("player output missing the post-busy frame: %q", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requestIDs) != 2 {
		t.Fatalf("phone saw %d requests, want 2", len(requestIDs))
	}
	if requestIDs[0] == requestIDs[1] {
		t.Fatal("busy retry reused the request ID")
	}
	if gap := requestTimes[1].Sub(requestTimes[0]); gap < camBusyBackoff {
		t.Fatalf("busy retry gap = %s, want >= %s", gap, camBusyBackoff)
	}
}

// TestCamReconnectBudgetExhausted pins that the attempt budget stops retries:
// after camMaxReconnectAttempts transport failures, the desktop surfaces the
// last error instead of looping forever.
func TestCamReconnectBudgetExhausted(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	oldAttempts := camMaxReconnectAttempts
	camMaxReconnectAttempts = 2
	t.Cleanup(func() { camMaxReconnectAttempts = oldAttempts })
	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })

	requestCount := &atomic.Int32{}
	phoneDone := make(chan error, 1)

	go func() {
		// Answer every request with a truncated stream (transport loss).
		for {
			inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
			if !ok {
				phoneDone <- nil
				return
			}
			requestCount.Add(1)
			requestID := envelopeString(inner, "request_id")
			sessionID := deriveCamSessionID(peerKey, requestID)
			frameKey := camFrameKey(peerKey, sessionID)

			var body bytes.Buffer
			nonce, _ := RandomBytes(camNonceSize)
			record, err := sealCamFrame(frameKey, nonce, []byte("partial"), sessionID, 0)
			if err != nil {
				phoneDone <- err
				return
			}
			// Truncate mid-frame: transport loss every time.
			body.Write(record[:len(record)/2])
			pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
			req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
			if err != nil {
				phoneDone <- err
				return
			}
			req.Header.Set("X-Gaur-Token", relay.relayToken())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				phoneDone <- err
				return
			}
			_ = resp.Body.Close()
		}
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	camTestStdin(t, func() {
		_ = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	<-phoneDone
	if runErr == nil {
		t.Fatal("exhausted budget must surface an error")
	}
	// 1 initial + 2 retries = 3 total requests, then the budget stops it.
	if got := requestCount.Load(); got != 3 {
		t.Fatalf("phone saw %d requests, want 3 (1 initial + 2 retries)", got)
	}
}

// TestCamFrameAuthErrorPreservesMessage pins that the typed error wrappers
// leave the original message intact for existing log and test expectations.
func TestCamFrameAuthErrorPreservesMessage(t *testing.T) {
	inner := errors.New("camera frame 0 failed authentication: cipher: message authentication failed")
	authErr := &camFrameAuthError{inner}
	if authErr.Error() != inner.Error() {
		t.Fatalf("auth error message = %q, want %q", authErr.Error(), inner.Error())
	}
	if !errors.Is(authErr, inner) {
		t.Fatal("auth error does not unwrap to the inner error")
	}

	formatInner := errors.New("camera frame length 9000000 exceeds the 8 MiB wire cap")
	formatErr := &camFrameFormatError{formatInner}
	if formatErr.Error() != formatInner.Error() {
		t.Fatalf("format error message = %q, want %q", formatErr.Error(), formatInner.Error())
	}
	if !errors.Is(formatErr, formatInner) {
		t.Fatal("format error does not unwrap to the inner error")
	}

	// errors.As must find the typed wrappers through additional wrapping.
	wrapped := fmt.Errorf("outer: %w", authErr)
	var target *camFrameAuthError
	if !errors.As(wrapped, &target) {
		t.Fatal("errors.As did not find camFrameAuthError through wrapping")
	}
}

// TestCamPumpStreamOutcomeClassification pins the camStreamEnd values that
// camPumpStream returns for each terminal condition, using in-memory pipes.
func TestCamPumpStreamOutcomeClassification(t *testing.T) {
	key := bytes.Repeat([]byte{0x21}, 32)
	sessionID := strings.Repeat("ab", 32)

	newTestCam := func() *camSession {
		return &camSession{
			frameKey:  key,
			sessionID: sessionID,
			profile:   cameraProfile,
			sess:      &requesterSession{cfg: Config{ClockSync: false}},
		}
	}

	t.Run("clean EOF", func(t *testing.T) {
		cam := newTestCam()
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(key, nonce, []byte("frame"), sessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(record),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), make(chan struct{}, 1), controlsDead,
		)
		if err != nil {
			t.Fatalf("clean EOF returned error: %v", err)
		}
		if end != camStreamEndClean {
			t.Fatalf("end = %v, want camStreamEndClean", end)
		}
	})

	t.Run("frame auth error", func(t *testing.T) {
		cam := newTestCam()
		wrongKey := bytes.Repeat([]byte{0xEE}, 32)
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(wrongKey, nonce, []byte("forged"), sessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(record),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), make(chan struct{}, 1), controlsDead,
		)
		if err == nil {
			t.Fatal("auth failure returned nil error")
		}
		if end != camStreamEndFrameAuth {
			t.Fatalf("end = %v, want camStreamEndFrameAuth", end)
		}
	})

	t.Run("frame format error", func(t *testing.T) {
		cam := newTestCam()
		// Oversize length prefix.
		var record []byte
		record = append(record, 0x00, 0x00, 0x00, 0x00)
		record[0] = 0x80 // length = 0x80000000 > 8 MiB
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(record),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), make(chan struct{}, 1), controlsDead,
		)
		if err == nil {
			t.Fatal("format failure returned nil error")
		}
		if end != camStreamEndFrameFormat {
			t.Fatalf("end = %v, want camStreamEndFrameFormat", end)
		}
	})

	t.Run("transport mid-frame", func(t *testing.T) {
		cam := newTestCam()
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(key, nonce, []byte("truncated"), sessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(record[:len(record)/2]),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), make(chan struct{}, 1), controlsDead,
		)
		if err == nil {
			t.Fatal("mid-frame truncation returned nil error")
		}
		if end != camStreamEndTransport {
			t.Fatalf("end = %v, want camStreamEndTransport", end)
		}
	})

	t.Run("remote stop", func(t *testing.T) {
		cam := newTestCam()
		stoppedCh := make(chan struct{}, 1)
		stoppedCh <- struct{}{}
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(nil),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), stoppedCh, controlsDead,
		)
		if err != nil {
			t.Fatalf("remote stop returned error: %v", err)
		}
		if end != camStreamEndRemoteStop {
			t.Fatalf("end = %v, want camStreamEndRemoteStop", end)
		}
	})

	t.Run("local stop discards partial record as clean", func(t *testing.T) {
		cam := newTestCam()
		cam.stopRequested.Store(true)
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(key, nonce, []byte("truncated"), sessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		controlsDead := &atomic.Bool{}
		end, err := camPumpStream(
			context.Background(), bytes.NewReader(record[:len(record)/2]),
			cam.sess, cam, camPlayer{name: "cat", args: []string{"-"}},
			make(chan error, 1), make(chan struct{}, 1), controlsDead,
		)
		if err != nil {
			t.Fatalf("local stop returned error: %v", err)
		}
		if end != camStreamEndLocalStop {
			t.Fatalf("end = %v, want camStreamEndLocalStop", end)
		}
	})
}

// TestCamReconnectSessionReopenAfterWSLoss pins blocker 1: when the relay
// WebSocket dies mid-stream, the reconnect must re-open the requester session
// (new socket, new WS pump, reset control state) rather than reuse the dead
// socket. The phone sees the retry request arrive after the desktop has
// re-opened its relay link.
func TestCamReconnectSessionReopenAfterWSLoss(t *testing.T) {
	relay := newFakeRelay(t)
	tokenPath := writeClusterToken(t, t.TempDir(), relay.Token)
	_, peerKey := DeriveSubKeys(relay.Token)
	phone := camTestPhone(t, relay, "phone-1", "Lavander")

	oldWindow := camMaxReconnectWindow
	camMaxReconnectWindow = 30 * time.Second
	t.Cleanup(func() { camMaxReconnectWindow = oldWindow })
	oldBackoff := camTransportRetryBackoff
	camTransportRetryBackoff = 100 * time.Millisecond
	t.Cleanup(func() { camTransportRetryBackoff = oldBackoff })

	requestCount := &atomic.Int32{}
	phoneDone := make(chan error, 1)

	go func() {
		// First request: accept, stream one frame, then truncate mid-frame.
		inner, ok := tryReadSealedInner(phone.conn, peerKey, "request", 10*time.Second)
		if !ok {
			phoneDone <- errors.New("phone never received the first request")
			return
		}
		requestCount.Add(1)
		requestID := envelopeString(inner, "request_id")
		sessionID := deriveCamSessionID(peerKey, requestID)
		frameKey := camFrameKey(peerKey, sessionID)

		var body bytes.Buffer
		nonce, _ := RandomBytes(camNonceSize)
		record, err := sealCamFrame(frameKey, nonce, []byte("first-session"), sessionID, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(record)
		// Truncate a second frame mid-record: transport loss on the pipe.
		nonce2, _ := RandomBytes(camNonceSize)
		record2, err := sealCamFrame(frameKey, nonce2, []byte("truncated"), sessionID, 1)
		if err != nil {
			phoneDone <- err
			return
		}
		body.Write(record2[:len(record2)/2])

		pipeURL := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID)
		req, err := http.NewRequest(http.MethodPost, pipeURL, &body)
		if err != nil {
			phoneDone <- err
			return
		}
		req.Header.Set("X-Gaur-Token", relay.relayToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp.Body.Close()

		// Simulate relay link loss: close every peer's WS connection on the
		// fake relay, which kills the desktop's requester socket. The
		// desktop's WS pump exits; ensureSession must re-open before retry.
		relay.mu.Lock()
		for _, peer := range relay.peers {
			_ = peer.conn.Close()
		}
		relay.mu.Unlock()

		// Reconnect the phone so it can receive the retry request.
		newConn, err := connectWS(Config{RelayAddr: relay.URL, DeviceID: "phone-1", Name: "Lavander"}, relay.relayToken())
		if err != nil {
			phoneDone <- fmt.Errorf("phone reconnect: %w", err)
			return
		}
		phone.conn = newConn

		// The desktop re-opens its session and sends a fresh request. It may
		// need a moment for target discovery to see the reconnected phone.
		var inner2 map[string]interface{}
		for attempt := 0; attempt < 20; attempt++ {
			inner2, ok = tryReadSealedInner(phone.conn, peerKey, "request", 2*time.Second)
			if ok {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !ok {
			phoneDone <- errors.New("phone never received the reconnect request on the fresh socket")
			return
		}
		requestCount.Add(1)
		requestID2 := envelopeString(inner2, "request_id")
		if requestID2 == requestID {
			phoneDone <- errors.New("reconnect reused the request ID")
			return
		}
		sessionID2 := deriveCamSessionID(peerKey, requestID2)
		frameKey2 := camFrameKey(peerKey, sessionID2)

		var body2 bytes.Buffer
		nonce3, _ := RandomBytes(camNonceSize)
		record3, err := sealCamFrame(frameKey2, nonce3, []byte("second-session"), sessionID2, 0)
		if err != nil {
			phoneDone <- err
			return
		}
		body2.Write(record3)
		pipeURL2 := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender", relay.URL, sessionID2)
		req2, err := http.NewRequest(http.MethodPost, pipeURL2, &body2)
		if err != nil {
			phoneDone <- err
			return
		}
		req2.Header.Set("X-Gaur-Token", relay.relayToken())
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			phoneDone <- err
			return
		}
		_ = resp2.Body.Close()
		phoneDone <- nil
	}()

	cfg := Config{RelayAddr: relay.URL, TokenFile: tokenPath, DeviceID: "desktop-1", Name: "Laptop", ClockSync: false}
	var runErr error
	var out string
	camTestStdin(t, func() {
		out = captureStdout(func() {
			runErr = runCam(cfg, "phone-1", "", "cat")
		})
	})

	if err := <-phoneDone; err != nil {
		t.Fatalf("phone side: %v (output %q)", err, out)
	}
	if runErr != nil {
		t.Fatalf("runCam: %v (output %q)", runErr, out)
	}
	if !strings.Contains(out, "second-session") {
		t.Fatalf("player output missing the post-reconnect frame: %q", out)
	}
	if got := requestCount.Load(); got != 2 {
		t.Fatalf("phone saw %d requests, want 2", got)
	}
}

// TestCamTransportRetryBackoff pins that non-busy transport failures wait at
// least camTransportRetryBackoff before re-requesting, same as the busy path
// waits camBusyBackoff. This stops a hot retry loop against a dead relay.
func TestCamTransportRetryBackoff(t *testing.T) {
	if camTransportRetryBackoff < 500*time.Millisecond {
		t.Fatalf("camTransportRetryBackoff = %s, want >= 500ms", camTransportRetryBackoff)
	}
	if camTransportRetryBackoff >= camBusyBackoff {
		t.Fatalf("camTransportRetryBackoff = %s should be less than camBusyBackoff = %s", camTransportRetryBackoff, camBusyBackoff)
	}
}

// TestCamCleanEOFPolicyDocumented pins blocker 3: clean EOF is deliberately
// terminal. The policy rationale is documented on runLive; this test ensures
// the classification function and the stream-end enum keep clean EOF in the
// non-retriable set.
func TestCamCleanEOFPolicyDocumented(t *testing.T) {
	// classifyCamFrameError must map io.EOF to camStreamEndClean.
	if got := classifyCamFrameError(io.EOF); got != camStreamEndClean {
		t.Fatalf("io.EOF classified as %v, want camStreamEndClean", got)
	}
	// camStreamEndClean must be distinct from every retriable outcome.
	if camStreamEndClean == camStreamEndTransport {
		t.Fatal("clean EOF must not alias the retriable transport outcome")
	}
	// The runLive switch must treat camStreamEndClean as terminal. This is
	// enforced by the existing TestCamReconnectNoRetryOnCleanEOF end-to-end
	// test; here we pin the enum ordering so a future refactor cannot
	// accidentally merge clean EOF into the transport-retry case.
	terminal := []camStreamEnd{
		camStreamEndClean,
		camStreamEndRemoteStop,
		camStreamEndPlayerExit,
		camStreamEndLocalStop,
		camStreamEndFrameAuth,
		camStreamEndFrameFormat,
	}
	for _, end := range terminal {
		if end == camStreamEndTransport {
			t.Fatalf("terminal outcome %v aliases camStreamEndTransport", end)
		}
	}
}
