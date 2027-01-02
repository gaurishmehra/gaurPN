package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A queued sealed envelope is delivered when its target joins.
//
// This is the property the whole "send it while the device is asleep" feature
// rests on: the desktop uploads, the relay holds the offer, and the phone
// collects it on the next connection with no polling and no user action. The
// failure mode is silent, which is why it needs its own test: an offer that is
// never delivered looks exactly like an offer that was never sent.

func TestQueuedEnvelopeArrivesWhenTheTargetJoins(t *testing.T) {
	const token = "queue-token"
	const target = "device-queued"

	mailbox := NewMailbox(time.Hour, 4<<20, 4<<20)
	defer mailbox.Close()
	hub := NewHub([]byte(token), mustChunkStore(t, "", 0, 0), mailbox)

	payload := []byte(`{"type":"sealed","kind":"offer","target_id":"device-queued","msg_id":"seal-1"}`)
	mailbox.Put(target, append([]byte(nil), payload...))

	server := httptest.NewServer(http.HandlerFunc(hub.handleWS))
	defer server.Close()
	wsBase := "ws" + strings.TrimPrefix(server.URL, "http")

	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"?device_id="+target+"&token="+token, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("reading the queued envelope: %v", err)
		}
		if messageType != websocket.TextMessage {
			continue
		}
		// The join broadcast arrives first on a busy hub; the queued frame is
		// the one that matches the payload we staged.
		if string(data) != string(payload) {
			continue
		}
		break
	}

	// The client can read the frame after the socket write but before the
	// server executes the post-write removal. Wait for that removal instead
	// of weakening Drain's at-least-once ordering by removing before write.
	deadline := time.Now().Add(time.Second)
	for {
		mailbox.mu.Lock()
		remaining := len(mailbox.entries[target])
		mailbox.mu.Unlock()
		if remaining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mailbox still holds %d entries after delivery, want 0", remaining)
		}
		time.Sleep(time.Millisecond)
	}
}

// A second join must not replay what the first join already consumed.
func TestQueuedEnvelopeIsDeliveredOnce(t *testing.T) {
	const token = "once-token"
	const target = "device-once"

	mailbox := NewMailbox(time.Hour, 4<<20, 4<<20)
	defer mailbox.Close()
	hub := NewHub([]byte(token), mustChunkStore(t, "", 0, 0), mailbox)

	payload := []byte(`{"type":"sealed","kind":"offer","target_id":"device-once","msg_id":"seal-2"}`)
	mailbox.Put(target, append([]byte(nil), payload...))

	server := httptest.NewServer(http.HandlerFunc(hub.handleWS))
	defer server.Close()
	wsBase := "ws" + strings.TrimPrefix(server.URL, "http")

	dial := func() *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial(wsBase+"?device_id="+target+"&token="+token, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return conn
	}

	first := dial()
	seen := 0
	_ = first.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		_, data, err := first.ReadMessage()
		if err != nil {
			break
		}
		if string(data) == string(payload) {
			seen++
		}
	}
	_ = first.Close()
	if seen != 1 {
		t.Fatalf("first join saw the queued envelope %d times, want 1", seen)
	}

	second := dial()
	defer second.Close()
	_ = second.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	for {
		_, data, err := second.ReadMessage()
		if err != nil {
			break
		}
		if string(data) == string(payload) {
			t.Fatal("the queued envelope was replayed on a later join")
		}
	}
}
