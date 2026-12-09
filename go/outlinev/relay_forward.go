package outlinev

import (
	"sync"

	"relaylink"
)

// relayForwardMu guards the one forwarder this process can carry. It is
// deliberately singular: it carries the cluster relay socket and nothing else,
// so a second instance would only mean two sockets racing the same link.
var (
	relayForwardMu      sync.Mutex
	relayForwardCurrent *relaylink.Link
	relayForwardAddr    string
	relayForwardTarget  string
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
// Returns the loopback address ("127.0.0.1:port") clients should connect to.
// Calling it again with the same config and target returns the live address;
// a different config or target replaces the running forwarder.
func StartRelayForwarder(configJSON string, target string) (string, error) {
	c, err := parseConfig(configJSON)
	if err != nil {
		return "", err
	}

	relayForwardMu.Lock()
	defer relayForwardMu.Unlock()

	if relayForwardCurrent != nil && relayForwardTarget == target {
		return relayForwardAddr, nil
	}
	stopRelayForwardLocked()

	link, err := relaylink.Start(relaylink.Proxy{
		Host:     c.Host,
		Port:     c.Port,
		Method:   c.Method,
		Password: c.Password,
	}, target)
	if err != nil {
		return "", err
	}
	relayForwardCurrent = link
	relayForwardAddr = link.Addr()
	relayForwardTarget = target
	return relayForwardAddr, nil
}

// StopRelayForwarder closes the listener and every relayed connection. Safe to
// call when nothing is running.
func StopRelayForwarder() {
	relayForwardMu.Lock()
	defer relayForwardMu.Unlock()
	stopRelayForwardLocked()
}

func stopRelayForwardLocked() {
	if link := relayForwardCurrent; link != nil {
		link.Close()
	}
	relayForwardCurrent = nil
	relayForwardAddr = ""
	relayForwardTarget = ""
}
