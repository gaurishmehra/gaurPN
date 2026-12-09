package outlinev

import (
	"net"
	"strings"
	"testing"
)

const testRelayTarget = "198.51.100.1:9876"

func testConfigJSON() string {
	return `{"host":"127.0.0.1","port":1,"method":"chacha20-ietf-poly1305","password":"test-password"}`
}

func TestStartRelayForwarderRefusesUntrustedTarget(t *testing.T) {
	_, err := StartRelayForwarder(testConfigJSON(), "relay.example.com:9876")
	if err == nil {
		t.Fatal("expected a hostname target to be refused")
	}
	if !strings.Contains(err.Error(), "IP literal") {
		t.Fatalf("unexpected error: %v", err)
	}
	if relayForwardCurrent != nil {
		t.Fatal("a refused start must not leave a listener behind")
	}
}

func TestStartRelayForwarderRefusesBadConfig(t *testing.T) {
	for _, cfg := range []string{
		``,
		`{}`,
		`{"host":"127.0.0.1","port":0,"method":"chacha20-ietf-poly1305","password":"x"}`,
		`{"host":"127.0.0.1","port":1,"method":"chacha20-ietf-poly1305","password":""}`,
		`{"host":"127.0.0.1","port":1,"method":"not-a-cipher","password":"x"}`,
	} {
		if _, err := StartRelayForwarder(cfg, testRelayTarget); err == nil {
			t.Fatalf("expected config %q to be refused", cfg)
		}
	}
}

func TestStartRelayForwarderBindsLoopbackOnly(t *testing.T) {
	addr, err := StartRelayForwarder(testConfigJSON(), testRelayTarget)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer StopRelayForwarder()

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("forwarder must bind loopback, got %q", host)
	}
	if port == "0" || port == "" {
		t.Fatalf("forwarder must bind a real port, got %q", addr)
	}

	// A second start with the same target reuses the live listener.
	again, err := StartRelayForwarder(testConfigJSON(), testRelayTarget)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if again != addr {
		t.Fatalf("expected the live forwarder %q, got %q", addr, again)
	}
}

func TestStopRelayForwarderClosesListener(t *testing.T) {
	addr, err := StartRelayForwarder(testConfigJSON(), testRelayTarget)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	StopRelayForwarder()
	StopRelayForwarder() // idempotent

	conn, err := net.Dial("tcp", addr)
	if err == nil {
		conn.Close()
		t.Fatal("expected the listener to be closed")
	}
	if relayForwardCurrent != nil {
		t.Fatal("stop must clear the current forwarder")
	}
}
