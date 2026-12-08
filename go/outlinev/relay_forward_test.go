package outlinev

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jigsaw-Code/outline-sdk/transport"
)

const testRelayTarget = "198.51.100.1:9876"

func testConfigJSON(host string, port int) string {
	return `{"host":"` + host + `","port":` + strconv.Itoa(port) + `,"method":"chacha20-ietf-poly1305","password":"test-password"}`
}

func TestValidateForwardTarget(t *testing.T) {
	tests := []struct {
		name   string
		target string
		ok     bool
	}{
		{"default documentation relay", "198.51.100.1:9876", true},
		{"loopback", "127.0.0.1:9876", true},
		{"ipv6 loopback", "[::1]:9876", true},
		{"private rfc1918", "10.0.0.182:9876", true},
		{"private 172", "172.20.1.4:9876", true},
		{"private 192", "192.168.1.5:9876", true},
		{"link local", "169.254.10.10:9876", true},
		{"test net 1", "192.0.2.10:9876", true},
		{"test net 3", "203.0.113.10:9876", true},
		{"public address", "8.8.8.8:9876", false},
		{"public dns name", "relay.example.com:9876", false},
		{"missing port", "198.51.100.1", false},
		{"non numeric port", "198.51.100.1:https", true},
		{"out of range port", "198.51.100.1:99999", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateForwardTarget(tc.target)
			if tc.ok && err != nil {
				t.Fatalf("expected %q to be accepted, got %v", tc.target, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("expected %q to be refused", tc.target)
			}
		})
	}
}

func TestStartRelayForwarderRefusesUntrustedTarget(t *testing.T) {
	_, err := StartRelayForwarder(testConfigJSON("127.0.0.1", 1), "relay.example.com:9876")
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
	addr, err := StartRelayForwarder(testConfigJSON("127.0.0.1", 1), testRelayTarget)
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

	// A second start with the same target reuses the live listener instead of
	// leaking a second one.
	again, err := StartRelayForwarder(testConfigJSON("127.0.0.1", 1), testRelayTarget)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if again != addr {
		t.Fatalf("expected the live forwarder %q, got %q", addr, again)
	}
}

func TestStopRelayForwarderClosesListener(t *testing.T) {
	addr, err := StartRelayForwarder(testConfigJSON("127.0.0.1", 1), testRelayTarget)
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

func TestIsTunnelIP(t *testing.T) {
	for _, tc := range []struct {
		ip string
		ok bool
	}{
		{"127.0.0.1", true},
		{"10.1.2.3", true},
		{"172.16.0.1", true},
		{"192.168.0.1", true},
		{"169.254.0.1", true},
		{"198.51.100.1", true},
		{"::1", true},
		{"fc00::1", true}, // ULA is private per net.IP.IsPrivate
		{"fe80::1", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"2001:4860:4860::8888", false},
	} {
		if got := isTunnelIP(net.ParseIP(tc.ip)); got != tc.ok {
			t.Fatalf("isTunnelIP(%s) = %v, want %v", tc.ip, got, tc.ok)
		}
	}
}

// stubStreamConn adapts a net.Conn to transport.StreamConn so the relay loop
// can be driven without a Shadowsocks server on the other end.
type stubStreamConn struct{ net.Conn }

func (stubStreamConn) CloseRead() error  { return nil }
func (stubStreamConn) CloseWrite() error { return nil }

type stubDialer struct {
	remote net.Conn
}

func (d stubDialer) Dial(ctx context.Context, addr string) (transport.StreamConn, error) {
	return stubStreamConn{d.remote}, nil
}

func TestForwarderRelaysBytesAndTearsDown(t *testing.T) {
	localSide, remoteSide := net.Pipe()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &relayForward{
		ln:     ln,
		dialer: stubDialer{remote: remoteSide},
		target: testRelayTarget,
		cancel: cancel,
		conns:  make(map[net.Conn]struct{}),
		done:   make(chan struct{}),
	}
	go f.serve(ctx)

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	if _, err := client.Write([]byte("relay-bytes")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len("relay-bytes"))
	if _, err := io.ReadFull(localSide, buf); err != nil {
		t.Fatalf("read through forwarder: %v", err)
	}
	if string(buf) != "relay-bytes" {
		t.Fatalf("got %q, want %q", buf, "relay-bytes")
	}

	// The reverse direction must work too: the relay answers over the same
	// socket.
	if _, err := localSide.Write([]byte("reply")); err != nil {
		t.Fatalf("remote write: %v", err)
	}
	reply := make([]byte, len("reply"))
	if _, err := io.ReadFull(client, reply); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if string(reply) != "reply" {
		t.Fatalf("got %q, want %q", reply, "reply")
	}

	// Closing the client must tear down the relayed pair, not leak it.
	client.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		localSide.SetReadDeadline(deadline)
		_, err := localSide.Read(make([]byte, 1))
		if err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("relayed connection stayed open after the client closed")
		}
	}

	// The handler unregisters on its own goroutine, so poll rather than
	// asserting the instant the client sees EOF.
	deadline = time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		open := len(f.conns)
		f.mu.Unlock()
		if open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d relayed connections still registered after teardown", open)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	ln.Close()
	<-f.done
}
