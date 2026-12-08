package outlinev

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/Jigsaw-Code/outline-sdk/transport"
	shadowsocks "github.com/Jigsaw-Code/outline-sdk/transport/shadowsocks"
)

// relayForwardDialTimeout bounds how long one local connection may wait for
// the Shadowsocks server to accept the relay destination. The relay itself is
// a loopback hop on the server, so a healthy path answers in tens of
// milliseconds; a stalled handshake must not pin a goroutine forever.
const relayForwardDialTimeout = 15 * time.Second

// relayForward is the one running listener. There is deliberately a single
// forwarder per process: it carries the cluster relay socket and nothing else,
// so a second instance would only mean two sockets racing the same link.
type relayForward struct {
	ln     net.Listener
	dialer transport.StreamDialer
	target string
	cancel context.CancelFunc

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	stopped bool
	done    chan struct{}
}

var (
	relayForwardMu      sync.Mutex
	relayForwardCurrent *relayForward
)

// StartRelayForwarder opens a loopback listener that relays every accepted
// connection to target through the Shadowsocks server named by configJSON,
// WITHOUT bringing up a TUN device.
//
// This is the VPN-less sharing path: the phone uses the access key it already
// stores to speak Shadowsocks directly to the server, exactly as the tunnel
// does on that one hop, and asks it for the relay's loopback address. The
// outer layer, the server authentication and the relay's loopback-only bind
// are all unchanged; only the tun (and therefore the routing of every other
// app) is absent.
//
// target must be an IP literal in the in-tunnel range. Hostnames are refused
// because resolving one would leak a DNS lookup outside the encrypted stream.
//
// Returns the loopback address ("127.0.0.1:port") clients should connect to.
// Calling it again with the same config and target returns the live address;
// a different config or target replaces the running forwarder.
func StartRelayForwarder(configJSON string, target string) (string, error) {
	if err := validateForwardTarget(target); err != nil {
		return "", err
	}
	c, err := parseConfig(configJSON)
	if err != nil {
		return "", err
	}
	dialer, err := directRelayDialer(c)
	if err != nil {
		return "", err
	}

	relayForwardMu.Lock()
	defer relayForwardMu.Unlock()

	if cur := relayForwardCurrent; cur != nil && cur.target == target {
		return cur.ln.Addr().String(), nil
	}
	stopRelayForwardLocked()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen on loopback: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &relayForward{
		ln:     ln,
		dialer: dialer,
		target: target,
		cancel: cancel,
		conns:  make(map[net.Conn]struct{}),
		done:   make(chan struct{}),
	}
	relayForwardCurrent = f
	go f.serve(ctx)
	return ln.Addr().String(), nil
}

// StopRelayForwarder closes the listener and every relayed connection. Safe to
// call when nothing is running.
func StopRelayForwarder() {
	relayForwardMu.Lock()
	defer relayForwardMu.Unlock()
	stopRelayForwardLocked()
}

func stopRelayForwardLocked() {
	f := relayForwardCurrent
	if f == nil {
		return
	}
	relayForwardCurrent = nil
	f.cancel()
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	_ = f.ln.Close()
	f.mu.Lock()
	for c := range f.conns {
		_ = c.Close()
	}
	f.mu.Unlock()
	<-f.done
}

// directRelayDialer builds the Shadowsocks stream dialer over an ordinary TCP
// dialer. makeClient uses the protected dialer only to keep tunnel traffic out
// of its own TUN; without a TUN there is nothing to bypass, so the plain
// dialer is correct and no socket protection is needed.
func directRelayDialer(c ssConfig) (transport.StreamDialer, error) {
	d := &net.Dialer{Timeout: relayForwardDialTimeout}
	proxyAddress, err := resolveProxyAddress(d, c.Host, c.Port)
	if err != nil {
		return nil, err
	}
	cryptoKey, err := shadowsocks.NewEncryptionKey(c.Method, c.Password)
	if err != nil {
		return nil, fmt.Errorf("failed to create Shadowsocks cipher: %w", err)
	}
	return shadowsocks.NewStreamDialer(
		&transport.TCPEndpoint{Dialer: *d, Address: proxyAddress},
		cryptoKey,
	)
}

func (f *relayForward) serve(ctx context.Context) {
	defer close(f.done)
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return // listener closed
		}
		if ctx.Err() == nil { // sticky stop: never admit a connection during teardown
			go f.handle(ctx, conn)
			continue
		}
		_ = conn.Close()
	}
}

func (f *relayForward) handle(ctx context.Context, local net.Conn) {
	if tcp, ok := local.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		// The relay WebSocket can sit idle between pings; keepalive is what
		// tells a dead carrier from a quiet one.
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(30 * time.Second)
	}
	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		_ = local.Close()
		return
	}
	f.conns[local] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, local)
		f.mu.Unlock()
		_ = local.Close()
	}()

	dialCtx, cancel := context.WithTimeout(ctx, relayForwardDialTimeout)
	remote, err := f.dialer.Dial(dialCtx, f.target)
	cancel()
	if err != nil {
		// A cancelled dial is ordinary teardown (the tunnel took the link
		// back). Anything else is the reason the phone only sees a closed
		// socket and its own retry loop, which otherwise looks identical to a
		// rejected cluster key.
		if !errors.Is(err, context.Canceled) {
			log.Printf("relay forward: dial %s through the proxy failed: %v", f.target, err)
		}
		return
	}
	defer remote.Close()

	pipe := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
	}
	done := make(chan struct{}, 2)
	go func() { pipe(remote, local); _ = remote.CloseWrite(); done <- struct{}{} }()
	go func() { pipe(local, remote); done <- struct{}{} }()
	<-done
	// One direction finished: drop both halves rather than half-relay a
	// socket that can no longer carry a request/response pair.
	_ = local.Close()
	_ = remote.Close()
	<-done
}

// validateForwardTarget refuses anything but an IP literal inside the ranges
// the relay is allowed to live in. This mirrors the client-side guard, so a
// tampered preference cannot turn the forwarder into a general-purpose proxy
// that would carry the cluster token to an arbitrary host.
func validateForwardTarget(target string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("parse relay target %q: %w", target, err)
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return fmt.Errorf("parse relay target port %q: %w", port, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("relay target must be an IP literal, not a hostname")
	}
	if !isTunnelIP(ip) {
		return fmt.Errorf("relay target %q is not a loopback, private, link-local or reserved address", host)
	}
	return nil
}

// isTunnelIP mirrors the Android RelayHosts guard. Kept here as well so the
// forwarder cannot be pointed at a public host through a code path that
// skipped the Kotlin check.
func isTunnelIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 2: // TEST-NET-1
			return true
		case v4[0] == 198 && v4[1] == 51 && v4[2] == 100: // TEST-NET-2
			return true
		case v4[0] == 203 && v4[1] == 0 && v4[2] == 113: // TEST-NET-3
			return true
		}
	}
	return false
}
