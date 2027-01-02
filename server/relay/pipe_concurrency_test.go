package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Integration coverage for simultaneous live (flush=1) pipe sessions.
//
// This file adds tests only: it changes no relay code and opens no listener
// beyond httptest's loopback-bound server, so the zero-knowledge and
// loopback-only invariants are untouched. Payloads are synthetic patterns
// and the token is the same fake value every relay test uses; failure
// messages report lengths and byte offsets, never payload contents or
// tokens, so test output carries no plaintext secrets.
//
// Run with: go test -count=1 -run 'TestPipeConcurrent|TestPipeDuplicate' -v ./...

// patternFrames builds nFrames deterministic frames of frameSize bytes each.
// Every frame differs from every other frame of every transfer, so any
// cross-session interleaving, frame swap, or truncation breaks the byte
// equality the receivers assert.
func patternFrames(tag string, nFrames, frameSize int) [][]byte {
	frames := make([][]byte, nFrames)
	for i := range frames {
		unit := []byte(fmt.Sprintf("%s|frame-%02d|", tag, i))
		f := make([]byte, frameSize)
		for j := range f {
			f[j] = unit[j%len(unit)]
		}
		frames[i] = f
	}
	return frames
}

// firstDiff returns the index of the first differing byte, the shared length
// when one input is a prefix of the other, or -1 when the inputs are equal.
func firstDiff(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return n
	}
	return -1
}

// waitForPipeRole polls the hub's session table until the role slot on
// transferID reaches the wanted state; a missing session counts as
// inactive. White-box polling is the established pattern in this package
// (see TestPipeSenderFlushParamSelectsBufferAtSessionCreation) and avoids
// racing the HTTP layer to learn when a handler has claimed its role.
func waitForPipeRole(t *testing.T, hub *Hub, transferID, role string, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		hub.pipeMu.Lock()
		session, ok := hub.pipes[transferID]
		active := false
		if ok {
			switch role {
			case "sender":
				active = session.senderActive
			case "receiver":
				active = session.receiverActive
			}
		}
		hub.pipeMu.Unlock()
		if want {
			if ok && active {
				return
			}
		} else if !ok || !active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("role %q on transfer %s: active never became %v within 3s", role, transferID, want)
}

// TestPipeConcurrentFlushSessionsStreamIndependently proves that two live
// flush=1 pipe sessions with distinct transfer_id values stream independent
// payloads concurrently without interleaving.
//
// Transfer A connects receiver-first and transfer B sender-first, so both
// rendezvous orders are exercised while the streams overlap. Each sender
// delivers frame 0 and then holds at a shared barrier until both receivers
// confirm their own frame 0: both pipes are provably live at the same time
// before either bulk phase starts. The remaining frames then flow
// concurrently, and each receiver must reproduce its own transfer's payload
// byte for byte — any byte crossing between the two sessions corrupts the
// comparison. Payloads are 256 KiB each, four times the 64 KiB flush=1
// buffer, so every stream cycles the bounded pipe several times.
func TestPipeConcurrentFlushSessionsStreamIndependently(t *testing.T) {
	token := []byte("test-secret-token")
	hub := NewHub(token, mustChunkStore(t, "", 0, 0))
	t.Cleanup(hub.Close)

	// httptest.NewServer binds 127.0.0.1 only.
	srv := httptest.NewServer(http.HandlerFunc(hub.handlePipe))
	t.Cleanup(srv.Close)

	const (
		nFrames   = 8
		frameSize = 32 * 1024
	)

	type liveStream struct {
		tag        string
		transferID string
		frames     [][]byte
		recvURL    string
		senderURL  string
	}
	newLiveStream := func(tag string) *liveStream {
		id := fmt.Sprintf("tx-concurrent-%s-%d", tag, time.Now().UnixNano())
		return &liveStream{
			tag:        tag,
			transferID: id,
			frames:     patternFrames(tag, nFrames, frameSize),
			recvURL:    srv.URL + "/pipe?transfer_id=" + id + "&role=receiver&token=test-secret-token&flush=1",
			senderURL:  srv.URL + "/pipe?transfer_id=" + id + "&role=sender&token=test-secret-token&flush=1",
		}
	}
	streamA := newLiveStream("A")
	streamB := newLiveStream("B")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	release := make(chan struct{})
	var (
		wg  sync.WaitGroup
		pws []*io.PipeWriter
	)
	// Registered last so it runs first (LIFO): unwind every goroutine
	// while the server and hub are still up.
	t.Cleanup(func() {
		cancel()
		for _, pw := range pws {
			_ = pw.Close()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("pipe goroutines did not unwind within 5s of cancel")
		}
	})

	firstSeen := make(chan string, 2)
	type recvResult struct {
		tag string
		err error
	}
	recvResults := make(chan recvResult, 2)

	startReceiver := func(s *liveStream) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.recvURL, nil)
			if err != nil {
				recvResults <- recvResult{s.tag, err}
				return
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				recvResults <- recvResult{s.tag, err}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				recvResults <- recvResult{s.tag, fmt.Errorf("receiver status = %d, want 200", resp.StatusCode)}
				return
			}
			got := make([]byte, 0, nFrames*frameSize)
			buf := make([]byte, frameSize)
			if _, err := io.ReadFull(resp.Body, buf); err != nil {
				recvResults <- recvResult{s.tag, fmt.Errorf("reading frame 0: %w", err)}
				return
			}
			got = append(got, buf...)
			if !bytes.Equal(buf, s.frames[0]) {
				recvResults <- recvResult{s.tag, fmt.Errorf("frame 0 is corrupt or belongs to another stream (first diff at %d)", firstDiff(buf, s.frames[0]))}
				return
			}
			// This transfer's frame 0 arrived intact. Report it so the
			// test holds both senders at the barrier until both streams
			// are provably live at the same time.
			firstSeen <- s.tag
			rest, err := io.ReadAll(resp.Body)
			got = append(got, rest...)
			if err != nil {
				recvResults <- recvResult{s.tag, fmt.Errorf("draining stream: %w", err)}
				return
			}
			want := bytes.Join(s.frames, nil)
			if !bytes.Equal(got, want) {
				recvResults <- recvResult{s.tag, fmt.Errorf("payload mismatch: got %d bytes, want %d, first diff at %d", len(got), len(want), firstDiff(got, want))}
				return
			}
			recvResults <- recvResult{s.tag, nil}
		}()
	}

	type senderResult struct {
		tag    string
		status int
		err    error
	}
	senderResults := make(chan senderResult, 2)

	startSender := func(s *liveStream) {
		pr, pw := io.Pipe()
		pws = append(pws, pw)
		wg.Add(1)
		go func() {
			// Writer: deliver frame 0, then hold at the barrier until
			// both receivers confirm their first frame, so the bulk of
			// both payloads flows concurrently.
			defer wg.Done()
			defer pw.Close()
			if _, err := pw.Write(s.frames[0]); err != nil {
				return
			}
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			for _, f := range s.frames[1:] {
				if _, err := pw.Write(f); err != nil {
					return
				}
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.senderURL, pr)
			if err != nil {
				senderResults <- senderResult{s.tag, 0, err}
				return
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				senderResults <- senderResult{s.tag, 0, err}
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			senderResults <- senderResult{s.tag, resp.StatusCode, nil}
		}()
	}

	// Receiver-first ordering for transfer A.
	startReceiver(streamA)
	waitForPipeRole(t, hub, streamA.transferID, "receiver", true)
	startSender(streamA)

	// Sender-first ordering for transfer B.
	startSender(streamB)
	waitForPipeRole(t, hub, streamB.transferID, "sender", true)
	startReceiver(streamB)

	// Both sessions are live. Neither bulk phase starts until each
	// receiver has read its own transfer's frame 0.
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case tag := <-firstSeen:
			if seen[tag] {
				t.Fatalf("receiver %s reported frame 0 twice", tag)
			}
			seen[tag] = true
		case r := <-recvResults:
			t.Fatalf("receiver %s failed before the barrier: %v", r.tag, r.err)
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of 2 receivers saw their frame 0 within 10s", len(seen))
		}
	}
	close(release)

	for i := 0; i < 2; i++ {
		select {
		case r := <-recvResults:
			if r.err != nil {
				t.Errorf("receiver %s: %v", r.tag, r.err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("receiver %d of 2 did not finish within 15s", i+1)
		}
	}
	for i := 0; i < 2; i++ {
		select {
		case s := <-senderResults:
			if s.err != nil {
				t.Errorf("sender %s: %v", s.tag, s.err)
			} else if s.status != http.StatusOK {
				t.Errorf("sender %s status = %d, want 200", s.tag, s.status)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("sender %d of 2 did not finish within 15s", i+1)
		}
	}
}

// TestPipeDuplicateRoleConflict pins the one-live-sender / one-live-receiver
// rule: a second connection claiming an occupied role on the same
// transfer_id must get HTTP 409, while the slot frees when its connection
// closes. The duplicate-sender case is sender-first ordering (the first
// sender waits for a receiver that never comes) and the duplicate-receiver
// case is receiver-first ordering (the first receiver waits for a sender
// that never comes).
func TestPipeDuplicateRoleConflict(t *testing.T) {
	token := []byte("test-secret-token")
	hub := NewHub(token, mustChunkStore(t, "", 0, 0))
	t.Cleanup(hub.Close)
	srv := httptest.NewServer(http.HandlerFunc(hub.handlePipe))
	t.Cleanup(srv.Close)

	urls := func(id string) (sender, receiver string) {
		base := srv.URL + "/pipe?transfer_id=" + id + "&token=test-secret-token&flush=1"
		return base + "&role=sender", base + "&role=receiver"
	}

	// holdOpen runs one request whose handler stays live until ctx is
	// canceled, and reports when the client side has unwound.
	holdOpen := func(ctx context.Context, method, url string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			req, err := http.NewRequestWithContext(ctx, method, url, http.NoBody)
			if err != nil {
				return
			}
			resp, err := srv.Client().Do(req)
			if err == nil {
				defer resp.Body.Close()
				_, _ = io.Copy(io.Discard, resp.Body)
			}
		}()
		return done
	}

	// expectConflict issues a second request on an occupied role and
	// asserts the 409 and its message.
	expectConflict := func(t *testing.T, ctx context.Context, method, url string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, url, http.NoBody)
		if err != nil {
			t.Fatalf("building duplicate request: %v", err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("duplicate request failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("duplicate status = %d, want %d", resp.StatusCode, http.StatusConflict)
		}
		if !strings.Contains(string(body), "Role already active") {
			t.Fatalf("duplicate body = %q, want the role-conflict message", string(body))
		}
	}

	t.Run("duplicate sender gets 409", func(t *testing.T) {
		id := fmt.Sprintf("tx-dup-sender-%d", time.Now().UnixNano())
		senderURL, _ := urls(id)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		firstDone := holdOpen(ctx, http.MethodPost, senderURL)
		waitForPipeRole(t, hub, id, "sender", true)

		expectConflict(t, ctx, http.MethodPost, senderURL)

		cancel()
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Fatal("first sender did not unwind after cancel")
		}
	})

	t.Run("duplicate receiver gets 409", func(t *testing.T) {
		id := fmt.Sprintf("tx-dup-receiver-%d", time.Now().UnixNano())
		_, recvURL := urls(id)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		firstDone := holdOpen(ctx, http.MethodGet, recvURL)
		waitForPipeRole(t, hub, id, "receiver", true)

		expectConflict(t, ctx, http.MethodGet, recvURL)

		cancel()
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Fatal("first receiver did not unwind after cancel")
		}
	})

	t.Run("released role can be reclaimed", func(t *testing.T) {
		id := fmt.Sprintf("tx-reclaim-%d", time.Now().UnixNano())
		_, recvURL := urls(id)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		firstDone := holdOpen(ctx, http.MethodGet, recvURL)
		waitForPipeRole(t, hub, id, "receiver", true)

		// Disconnect the first receiver; its deferred cleanup must free
		// the slot so a later receiver is not refused.
		cancel()
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Fatal("first receiver did not unwind after cancel")
		}
		waitForPipeRole(t, hub, id, "receiver", false)

		ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel2()
		secondDone := holdOpen(ctx2, http.MethodGet, recvURL)
		// A 409 would leave the slot unclaimed; reaching active=true
		// proves the reclaimed connection passed the role gate.
		waitForPipeRole(t, hub, id, "receiver", true)

		cancel2()
		select {
		case <-secondDone:
		case <-time.After(5 * time.Second):
			t.Fatal("second receiver did not unwind after cancel")
		}
	})
}
