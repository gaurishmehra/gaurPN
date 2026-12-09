// Package relaylink carries one loopback connection to the gaur relay through
// a Shadowsocks server, with no tunnel interface.
//
// The relay is reached *through* Shadowsocks rather than by it: the VPN client
// is what usually puts a device's packets on the VPS, but the relay socket
// only ever needed that one encrypted hop. Opening that hop directly lets a
// phone or a laptop keep its devices reachable while the VPN is off, with the
// same cipher, the same server and the same loopback-bound relay.
//
// Both clients in this repo use it: go/outlinev exports it to the Android app
// (via gomobile), and desktop-client uses it for the VPN-less route.
package relaylink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/Jigsaw-Code/outline-sdk/transport"
	shadowsocks "github.com/Jigsaw-Code/outline-sdk/transport/shadowsocks"
)

// dialTimeout bounds one local connection's wait for the Shadowsocks server to
// accept the relay destination. The relay is a loopback hop on the server, so
// a healthy path answers in tens of milliseconds; a stalled handshake must not
// pin a goroutine forever.
const dialTimeout = 15 * time.Second

// Proxy is one Shadowsocks server: the access key a device already holds.
type Proxy struct {
	Host     string
	Port     int
	Method   string
	Password string
}

func (p Proxy) validate() error {
	if p.Host == "" {
		return errors.New("access key has no server host")
	}
	if p.Port <= 0 || p.Port > 65535 {
		return errors.New("access key has no usable port")
	}
	if p.Method == "" || p.Password == "" {
		return errors.New("access key has no cipher or password")
	}
	return nil
}

// Link is one running forwarder: a loopback listener whose connections are
// dialled to Target through the proxy.
type Link struct {
	ln       net.Listener
	dialer   transport.StreamDialer
	target   string
	cancel   context.CancelFunc
	done     chan struct{}
	closeOne sync.Once

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	stopped bool
}

// Start opens a loopback listener that relays every accepted connection to
// target through proxy. The caller must Close it.
//
// target must be an IP literal in the relay's allowed range. Hostnames are
// refused because resolving one would leak a DNS lookup outside the encrypted
// stream.
func Start(proxy Proxy, target string) (*Link, error) {
	if err := ValidateTarget(target); err != nil {
		return nil, err
	}
	if err := proxy.validate(); err != nil {
		return nil, err
	}
	dialer, err := newDialer(proxy)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on loopback: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{
		ln:     ln,
		dialer: dialer,
		target: target,
		cancel: cancel,
		done:   make(chan struct{}),
		conns:  make(map[net.Conn]struct{}),
	}
	go l.serve(ctx)
	return l, nil
}

// Addr is the loopback address clients should connect to.
func (l *Link) Addr() string { return l.ln.Addr().String() }

// Close closes the listener and every relayed connection. Safe to call twice.
func (l *Link) Close() {
	l.closeOne.Do(func() {
		l.cancel()
		l.mu.Lock()
		l.stopped = true
		l.mu.Unlock()
		_ = l.ln.Close()
		l.mu.Lock()
		for c := range l.conns {
			_ = c.Close()
		}
		l.mu.Unlock()
		<-l.done
	})
}

// newDialer builds the Shadowsocks stream dialer over an ordinary TCP dialer.
// The tunnel path protects its sockets to keep its own traffic out of the TUN;
// without a TUN there is nothing to bypass, so the plain dialer is correct.
func newDialer(proxy Proxy) (transport.StreamDialer, error) {
	// KeepAlive is off on purpose. Go's default would put a keepalive probe on
	// this socket every 15 s, which on cellular is standing radio traffic for a
	// link that is otherwise idle; the relay's own pings already keep the
	// mapping alive and prove the peer is there.
	d := &net.Dialer{Timeout: dialTimeout, KeepAlive: -1}
	proxyAddr, err := resolveAddress(d, proxy.Host, proxy.Port)
	if err != nil {
		return nil, err
	}
	cryptoKey, err := shadowsocks.NewEncryptionKey(proxy.Method, proxy.Password)
	if err != nil {
		return nil, fmt.Errorf("create Shadowsocks cipher: %w", err)
	}
	return shadowsocks.NewStreamDialer(
		&transport.TCPEndpoint{Dialer: *d, Address: proxyAddr},
		cryptoKey,
	)
}

// resolveAddress resolves the proxy host once, preferring IPv4, and keeps the
// dialer's own resolver so the lookup goes out the normal network.
func resolveAddress(d *net.Dialer, host string, port int) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	ips, err := d.Resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return "", fmt.Errorf("resolve proxy host %q: %w", host, err)
	}
	var pick net.IP
	for _, a := range ips {
		if a.IP.To4() != nil {
			pick = a.IP
			break
		}
	}
	if pick == nil && len(ips) > 0 {
		pick = ips[0].IP
	}
	if pick == nil {
		return "", fmt.Errorf("no addresses for proxy host %q", host)
	}
	return net.JoinHostPort(pick.String(), strconv.Itoa(port)), nil
}

func (l *Link) serve(ctx context.Context) {
	defer close(l.done)
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			return // listener closed
		}
		if ctx.Err() == nil { // never admit a connection during teardown
			go l.handle(ctx, conn)
			continue
		}
		_ = conn.Close()
	}
}

func (l *Link) handle(ctx context.Context, local net.Conn) {
	if tcp, ok := local.(*net.TCPConn); ok {
		// This half is loopback: it cannot die quietly, so it gets no
		// keepalive timer. Only the encrypted socket faces a network.
		_ = tcp.SetNoDelay(true)
	}
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		_ = local.Close()
		return
	}
	l.conns[local] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.conns, local)
		l.mu.Unlock()
		_ = local.Close()
	}()

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	remote, err := l.dialer.Dial(dialCtx, l.target)
	cancel()
	if err != nil {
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
	// One direction finished: drop both halves rather than half-relay a socket
	// that can no longer carry a request/response pair.
	_ = local.Close()
	_ = remote.Close()
	<-done
}

// ValidateTarget refuses anything but an IP literal inside the ranges the
// relay is allowed to live in. This mirrors the client-side guards, so a
// tampered preference cannot turn the forwarder into a general-purpose proxy
// that would carry the cluster token to an arbitrary host.
func ValidateTarget(target string) error {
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

// isTunnelIP mirrors the Android RelayHosts guard.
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
