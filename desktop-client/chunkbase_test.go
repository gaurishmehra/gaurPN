package main

import (
	"strings"
	"testing"
)

// The chunk endpoints used to be built from cfg.RelayAddr directly. Off-tunnel
// that address is not routable, so a desktop could open the relay link,
// register, accept a transfer, upload nothing, and time out on the first
// chunk. Every chunk URL now resolves its authority through the same route
// logic the WebSocket uses.

func TestChunkBaseFallsBackToTheRelayAddressWithoutAKey(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	cfg := Config{RelayAddr: "198.51.100.1:9876", RelayLink: "auto"}
	got := chunkBaseAddr(cfg)
	if got != cfg.RelayAddr {
		t.Fatalf("chunkBaseAddr = %q, want the relay address %q when no link can open",
			got, cfg.RelayAddr)
	}
}

func TestChunkBaseIsMemoisedPerRelayAddress(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	first := chunkBaseAddr(Config{RelayAddr: "203.0.113.9:9876"})
	// The same address must resolve once and keep its answer.
	second := chunkBaseAddr(Config{RelayAddr: "203.0.113.9:9876"})
	if first != second {
		t.Fatalf("chunkBaseAddr changed from %q to %q for the same relay", first, second)
	}
	// A different relay address must not inherit the first one's answer.
	other := chunkBaseAddr(Config{RelayAddr: "198.18.0.7:9876"})
	if other == first {
		t.Fatalf("chunkBaseAddr reused %q for a different relay address", other)
	}
}

func TestChunkBaseSkipsRouteSelectionForLoopback(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	// A fixture's loopback relay is already dialable; asking the link to
	// carry it would add a hop and a tunnel probe per test.
	cfg := Config{RelayAddr: "127.0.0.1:46807"}
	if got := chunkBaseAddr(cfg); got != cfg.RelayAddr {
		t.Fatalf("chunkBaseAddr = %q, want the loopback address unchanged", got)
	}
}

func TestChunkEndpointUsesTheResolvedBase(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	cfg := Config{RelayAddr: "198.51.100.1:9876"}
	auth := ChunkAuth{RelayToken: "t", DeviceID: "dev", PeerKey: []byte("0123456789abcdef0123456789abcdef")}
	endpoint := chunkEndpoint(cfg, auth, "tx-1", "sess-1", 0)
	if !strings.HasPrefix(endpoint, "http://"+chunkBaseAddr(cfg)+"/chunk?") {
		t.Fatalf("endpoint = %q, want it to start with the resolved base", endpoint)
	}
	if !strings.Contains(endpoint, "transfer_id=tx-1") {
		t.Fatalf("endpoint = %q, want the transfer id", endpoint)
	}
}

func TestDrainAndCloseToleratesNil(t *testing.T) {
	// The daemon calls this on paths where no socket was opened.
	drainAndClose(nil)
}

// TestLegacyPipeURLUsesTheResolvedBase pins the v1 pipe routing fix: the pipe
// GET dials the same resolved authority as the chunk transport, not
// cfg.RelayAddr, and a loopback relay address is still dialled as-is.
func TestLegacyPipeURLUsesTheResolvedBase(t *testing.T) {
	chunkBase.Store(nil)
	t.Cleanup(func() { chunkBase.Store(nil) })

	// Off-tunnel: the memoised authority is the access-key link's loopback
	// address, and the pipe must dial it rather than the configured relay
	// address, which is unroutable without the tunnel.
	chunkBase.Store(&chunkBaseEntry{relayAddr: "198.51.100.1:9876", dialAddr: "127.0.0.1:41234"})
	cfg := Config{RelayAddr: "198.51.100.1:9876"}
	got := legacyPipeURL(cfg, "tx-abc")
	if want := "http://127.0.0.1:41234/pipe?transfer_id=tx-abc&role=receiver"; got != want {
		t.Fatalf("legacyPipeURL = %q, want %q", got, want)
	}

	// A loopback relay address (a fixture, or the tunnel's own proxy) is
	// dialled as-is and skips route selection.
	chunkBase.Store(nil)
	cfg = Config{RelayAddr: "127.0.0.1:9876"}
	got = legacyPipeURL(cfg, "tx-abc")
	if want := "http://127.0.0.1:9876/pipe?transfer_id=tx-abc&role=receiver"; got != want {
		t.Fatalf("legacyPipeURL = %q, want %q", got, want)
	}
}
