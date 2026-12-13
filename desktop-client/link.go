package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"relaylink"
)

// relayRoute is how this process reaches the relay.
type relayRoute int

const (
	// routeTunnel dials the relay address directly and lets the OS route it
	// into the VPN client's tunnel, which is the historical behaviour.
	routeTunnel relayRoute = iota
	// routeDirect carries the one relay socket through the access key's
	// Shadowsocks stream, with no tunnel involved.
	routeDirect
)

// probeTimeout bounds the reachability check that decides the route. It runs
// only when a connection attempt is about to happen, so a long value costs
// nothing while connected and a short one keeps reconnect snappy.
const probeTimeout = 800 * time.Millisecond

// chooseRoute is the whole policy, kept pure so it is testable without a
// network: the tunnel wins when it is reachable, because it is one hop
// instead of two; otherwise the access key carries the link.
func chooseRoute(mode string, tunnelReachable, hasKey bool) (relayRoute, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		if tunnelReachable {
			return routeTunnel, nil
		}
		if hasKey {
			return routeDirect, nil
		}
		// Nothing to fall back to: fail the way the direct dial always did,
		// which is what a missing tunnel looks like today.
		return routeTunnel, nil
	case "tunnel":
		return routeTunnel, nil
	case "direct":
		if !hasKey {
			return routeTunnel, errors.New("relay-link=direct needs an access key (ss://) in the config")
		}
		return routeDirect, nil
	default:
		return routeTunnel, fmt.Errorf("relay-link %q is not one of auto, tunnel, direct", mode)
	}
}

// One link per process: it carries the relay socket and nothing else, so a
// second one would only race this one. Commands are short-lived and the daemon
// keeps it for its lifetime, so there is nothing to reclaim.
var (
	relayLinkMu     sync.Mutex
	relayLinkAddr   string
	relayLinkIdent  string
	relayLinkCloser func()
	relayLinkRoute  relayRoute
	relayLinkLogged bool
)

// ensureRelayAddr returns the host:port this process should dial for the
// relay, opening the VPN-less link when that is the route available.
func ensureRelayAddr(cfg Config) (string, error) {
	// An absent key is an error, not a zero value: "has a key" drives the
	// route choice, and a zero key would look usable and fail later.
	keyErr := errors.New("no access key configured")
	var key ssKey
	if strings.TrimSpace(cfg.AccessKey) != "" {
		key, keyErr = parseSSKey(cfg.AccessKey)
	}

	reachable := false
	mode := strings.ToLower(strings.TrimSpace(cfg.RelayLink))
	if mode == "" || mode == "auto" {
		reachable = probeTunnel(cfg.RelayAddr)
	}
	route, err := chooseRoute(mode, reachable, keyErr == nil)
	if err != nil {
		return "", err
	}

	relayLinkMu.Lock()
	defer relayLinkMu.Unlock()

	if route == routeTunnel {
		closeRelayLinkLocked()
		logRoute(routeTunnel, cfg.RelayAddr, "")
		if keyErr != nil && mode != "tunnel" {
			// Say it once, quietly: without a key there is no second route.
			log.Printf("[LINK] No usable access key (%v); the relay is only reachable while the VPN is up", keyErr)
		}
		return cfg.RelayAddr, nil
	}
	if keyErr != nil {
		return "", keyErr
	}

	ident := fmt.Sprintf("%s@%s", key.Host, cfg.RelayAddr)
	if relayLinkCloser != nil && relayLinkIdent == ident {
		logRoute(routeDirect, cfg.RelayAddr, relayLinkAddr)
		return relayLinkAddr, nil
	}
	closeRelayLinkLocked()

	link, err := relaylink.Start(relaylink.Proxy{
		Host:     key.Host,
		Port:     key.Port,
		Method:   key.Method,
		Password: key.Password,
	}, cfg.RelayAddr)
	if err != nil {
		return "", fmt.Errorf("open the off-tunnel relay link: %w", err)
	}
	relayLinkAddr = link.Addr()
	relayLinkIdent = ident
	relayLinkCloser = link.Close
	logRoute(routeDirect, cfg.RelayAddr, relayLinkAddr)
	return relayLinkAddr, nil
}

func closeRelayLinkLocked() {
	if relayLinkCloser != nil {
		relayLinkCloser()
	}
	// The loopback port dies with the link, so a memoised chunk authority
	// would point at a closed socket.
	chunkBase.Store(nil)
	relayLinkAddr = ""
	relayLinkIdent = ""
	relayLinkCloser = nil
	relayLinkRoute = routeTunnel
}

// logRoute reports a route change once, not on every reconnect.
func logRoute(route relayRoute, target, loopback string) {
	if relayLinkLogged && relayLinkRoute == route && route == routeDirect && loopback != "" {
		return
	}
	relayLinkLogged = true
	relayLinkRoute = route
	switch route {
	case routeDirect:
		log.Printf("[LINK] Relay via the access key: %s through %s (no VPN needed)", target, loopback)
	default:
		log.Printf("[LINK] Relay via the tunnel: %s", target)
	}
}

// probeTunnel reports whether the relay address answers a TCP connect right
// now, which is true only while the VPN client is carrying it.
func probeTunnel(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, probeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
