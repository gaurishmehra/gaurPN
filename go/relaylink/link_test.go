package relaylink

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

const testTarget = "198.51.100.1:9876"

func testProxy() Proxy {
	return Proxy{Host: "127.0.0.1", Port: 1, Method: "chacha20-ietf-poly1305", Password: "test-password"}
}

func TestValidateTarget(t *testing.T) {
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
		{"out of range port", "198.51.100.1:99999", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTarget(tc.target)
			if tc.ok && err != nil {
				t.Fatalf("expected %q to be accepted, got %v", tc.target, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("expected %q to be refused", tc.target)
			}
		})
	}
}

func TestStartRefusesUntrustedTarget(t *testing.T) {
	l, err := Start(testProxy(), "relay.example.com:9876")
	if err == nil {
		l.Close()
		t.Fatal("expected a hostname target to be refused")
	}
	if !strings.Contains(err.Error(), "IP literal") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestStartRefusesBadProxy(t *testing.T) {
	cases := []Proxy{
		{},
		{Host: "127.0.0.1", Method: "chacha20-ietf-poly1305", Password: "x"},
		{Host: "127.0.0.1", Port: 1, Password: "x"},
		{Host: "127.0.0.1", Port: 1, Method: "not-a-cipher", Password: "x"},
	}
	for i, p := range cases {
		if l, err := Start(p, testTarget); err == nil {
			l.Close()
			t.Fatalf("case %d: expected the proxy to be refused", i)
		}
	}
}

func TestStartBindsLoopbackOnly(t *testing.T) {
	l, err := Start(testProxy(), testTarget)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer l.Close()

	host, port, err := net.SplitHostPort(l.Addr())
	if err != nil {
		t.Fatalf("split %q: %v", l.Addr(), err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("forwarder must bind loopback, got %q", host)
	}
	if port == "0" || port == "" {
		t.Fatalf("forwarder must bind a real port, got %q", l.Addr())
	}
}

func TestCloseClosesListener(t *testing.T) {
	l, err := Start(testProxy(), testTarget)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	addr := l.Addr()
	l.Close()
	l.Close() // idempotent

	conn, err := net.Dial("tcp", addr)
	if err == nil {
		conn.Close()
		t.Fatal("expected the listener to be closed")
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
		{"fc00::1", true},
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

type stubDialer struct{ remote net.Conn }

func (d stubDialer) Dial(ctx context.Context, addr string) (transport.StreamConn, error) {
	return stubStreamConn{d.remote}, nil
}

func TestRelaysBytesAndTearsDown(t *testing.T) {
	localSide, remoteSide := net.Pipe()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Link{
		ln:     ln,
		dialer: stubDialer{remote: remoteSide},
		target: testTarget,
		cancel: cancel,
		conns:  make(map[net.Conn]struct{}),
		done:   make(chan struct{}),
	}
	go l.serve(ctx)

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
		if _, err := localSide.Read(make([]byte, 1)); err != nil {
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
		l.mu.Lock()
		open := len(l.conns)
		l.mu.Unlock()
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
	<-l.done
}

func TestResolveAddressAcceptsLiterals(t *testing.T) {
	d := &net.Dialer{}
	got, err := resolveAddress(d, "198.51.100.1", 9876)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != "198.51.100.1:"+strconv.Itoa(9876) {
		t.Fatalf("got %q", got)
	}
}
