package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// silentPingServer upgrades, then sends pings and nothing else, and closes
// after hold. It models an idle but healthy relay.
func silentPingServer(t *testing.T, pingEvery, hold time.Duration) string {
	t.Helper()
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		deadline := time.Now().Add(hold)
		for time.Now().Before(deadline) {
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
				return
			}
			time.Sleep(pingEvery)
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func dialForTest(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

// TestWithoutPongHandlerAnIdleLinkTimesOut is the bug this pair exists for:
// a read deadline that nothing refreshes fails on a healthy idle link.
func TestWithoutPongHandlerAnIdleLinkTimesOut(t *testing.T) {
	url := silentPingServer(t, 20*time.Millisecond, 800*time.Millisecond)
	conn := dialForTest(t, url)
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, _, err := conn.ReadMessage()
	if err == nil {
		t.Fatal("expected the read to fail once the absolute deadline passed")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

// TestPingHandlerKeepsAnIdleLinkAlive is the fix: pongs arriving inside the
// deadline keep pushing it out, so an idle link survives well past it.
func TestPingHandlerKeepsAnIdleLinkAlive(t *testing.T) {
	url := silentPingServer(t, 20*time.Millisecond, 800*time.Millisecond)
	conn := dialForTest(t, url)
	defer conn.Close()

	const window = 150 * time.Millisecond
	armPingDeadline(conn, window)
	_ = conn.SetReadDeadline(time.Now().Add(window))

	started := time.Now()
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			// The server closed; that is the expected end.
			if strings.Contains(err.Error(), "timeout") {
				t.Fatalf("idle link timed out after %s despite pongs; the handler is not refreshing the deadline",
					time.Since(started).Round(time.Millisecond))
			}
			break
		}
	}
	if elapsed := time.Since(started); elapsed < 3*window {
		t.Fatalf("link ended after %s, before the deadline could be tested", elapsed.Round(time.Millisecond))
	}
}
