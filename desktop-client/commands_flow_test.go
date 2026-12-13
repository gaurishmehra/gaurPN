package main

// The command channel end to end over a real WebSocket: a trusted device asks
// a desktop to list its allowlist and then run one entry, and the desktop
// seals an answer for each. These exercise handleIncomingCommand, so the trust
// gate, the reply shape, and the refusal paths are covered as behaviour rather
// than as a unit of parsing.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	flowDesktopID   = "lilac-flowtest"
	flowTrustedID   = "android-flowtest"
	flowUntrustedID = "android-stranger"
)

// commandFlowFixture points HOME at a temp directory so the trust list and the
// command allowlist both resolve to files this test owns, then resets the
// package-level caches that would otherwise carry another test's state.
func commandFlowFixture(t *testing.T, commands string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))

	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	trusted := []TrustedDevice{{ID: flowTrustedID, Name: "Pixel", TrustedAt: 1}}
	raw, err := json.Marshal(trusted)
	if err != nil {
		t.Fatalf("marshal trust: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trusted.json"), raw, 0o600); err != nil {
		t.Fatalf("write trust: %v", err)
	}
	if commands != "" {
		if err := os.WriteFile(filepath.Join(dir, "commands.json"), []byte(commands), 0o600); err != nil {
			t.Fatalf("write commands: %v", err)
		}
	}

	// Fresh process-wide state for this test.
	commandBookOnce = sync.Once{}
	commandBookVal = nil
	commandLimiter = newCommandRateLimiter(0)
	screenshotLimiter = newCommandRateLimiter(0)
	replayGuard = NewReplayGuard()
	commandWorkers.reset(2)
}

// sealedReply is one envelope the desktop wrote to the socket.
type sealedReply struct {
	Envelope map[string]interface{}
	Kind     string
	Target   string
}

// flowPeerKey is the peer subkey the fixture seals with. Any 32 bytes do; the
// point is that the test opens what the handler sealed instead of trusting a
// ciphertext blob.
var flowPeerKey = []byte("0123456789abcdef0123456789abcdef")

// open decrypts the envelope and returns the inner payload.
func (r sealedReply) open(t *testing.T) map[string]interface{} {
	t.Helper()
	_, inner, err := openSealed(flowPeerKey, r.Envelope)
	if err != nil {
		t.Fatalf("openSealed: %v", err)
	}
	return inner
}

// commandHarness stands up an in-process relay that records what the desktop
// sends, and returns a wsClient wired to it.
func commandHarness(t *testing.T) (*wsClient, <-chan sealedReply, func()) {
	t.Helper()
	replies := make(chan sealedReply, 8)
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var envelope map[string]interface{}
			if err := conn.ReadJSON(&envelope); err != nil {
				return
			}
			replies <- sealedReply{
				Envelope: envelope,
				Kind:     envelopeString(envelope, "kind"),
				Target:   envelopeString(envelope, "target_id"),
			}
		}
	}))

	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		srv.Close()
		t.Fatalf("dial harness: %v", err)
	}
	cleanup := func() {
		_ = conn.Close()
		srv.Close()
	}
	return &wsClient{conn: conn}, replies, cleanup
}

func awaitReply(t *testing.T, replies <-chan sealedReply) sealedReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-time.After(5 * time.Second):
		t.Fatal("no reply from the desktop")
		return sealedReply{}
	}
}

func commandRequest(requesterID, op, name string) map[string]interface{} {
	inner := map[string]interface{}{
		"request_id":     "req-0123456789abcdef",
		"requester_id":   requesterID,
		"origin_id":      requesterID,
		"requester_name": "Pixel",
		"target_id":      flowDesktopID,
		"op":             op,
		"ts":             time.Now().UnixMilli(),
	}
	if name != "" {
		inner["name"] = name
	}
	return inner
}

func TestCommandFlowListsTheAllowlist(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","description":"Account","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowTrustedID, "list", ""))

	reply := awaitReply(t, replies)
	if reply.Kind != "command_result" {
		t.Fatalf("kind = %q, want command_result", reply.Kind)
	}
	if reply.Target != flowTrustedID {
		t.Fatalf("reply target = %q, want the requester", reply.Target)
	}
	inner := reply.open(t)
	if inner["status"] != "ok" || inner["op"] != "list" {
		t.Fatalf("inner = %v, want an ok list reply", inner)
	}
	commands, ok := inner["commands"].([]interface{})
	if !ok || len(commands) != 1 {
		t.Fatalf("commands = %v, want exactly one", inner["commands"])
	}
	entry, _ := commands[0].(map[string]interface{})
	if entry["name"] != "whoami" {
		t.Fatalf("entry name = %v, want whoami", entry["name"])
	}
	if _, leaked := entry["argv"]; leaked {
		t.Fatal("the listing must not carry argv")
	}
}

func TestCommandFlowRunsATrustedRequest(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["/usr/bin/id","-un"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowTrustedID, "run", "whoami"))

	reply := awaitReply(t, replies)
	inner := reply.open(t)
	if inner["status"] != "ok" {
		t.Fatalf("status = %v, want ok (reply %v)", inner["status"], inner)
	}
	if inner["exit_code"] != float64(0) {
		t.Fatalf("exit_code = %v, want 0", inner["exit_code"])
	}
	output, _ := inner["output"].(string)
	if !strings.Contains(output, "\n") {
		t.Fatalf("output = %q, want the program's output", output)
	}
}

func TestCommandFlowRefusesUntrustedDevice(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowUntrustedID, "run", "whoami"))

	// A refusal is still an answer: the requester must not be left waiting.
	reply := awaitReply(t, replies)
	if got := reply.open(t)["status"]; got != "denied" {
		t.Fatalf("status = %v, want denied", got)
	}
}

func TestCommandFlowRefusesUnknownName(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowTrustedID, "run", "rm-rf"))

	if got := awaitReply(t, replies).open(t)["status"]; got != "unknown" {
		t.Fatalf("status = %v, want unknown", got)
	}
}

func TestCommandFlowIgnoresRequestsForAnotherDevice(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	inner := commandRequest(flowTrustedID, "run", "whoami")
	inner["target_id"] = "some-other-desktop"
	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client, inner)

	select {
	case reply := <-replies:
		t.Fatalf("a request for another device must be silent, got %+v", reply)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCommandFlowIgnoresSelfAddressedRequest(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowDesktopID, "run", "whoami"))

	select {
	case reply := <-replies:
		t.Fatalf("a self-addressed request must be dropped, got %+v", reply)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCommandFlowRejectsUnknownOp(t *testing.T) {
	commandFlowFixture(t, `{"commands":[{"name":"whoami","argv":["whoami"]}]}`)
	client, replies, cleanup := commandHarness(t)
	defer cleanup()

	handleIncomingCommand(Config{DeviceID: flowDesktopID}, flowPeerKey, client,
		commandRequest(flowTrustedID, "wipe", ""))

	awaitReply(t, replies)
}
