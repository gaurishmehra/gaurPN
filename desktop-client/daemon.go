package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Reconnect delays: a failed dial waits longer than a dropped established
// link, which may just be the relay restarting.
const (
	reconnectDelayDialFailed = 5 * time.Second
	reconnectDelayAfterLink  = 2 * time.Second
)

// wsClient serializes writes. Gorilla WebSocket permits one concurrent writer;
// the daemon writes from the ping loop, transfer handler, and clipboard poller.
type wsClient struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *wsClient) WriteJSON(v interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(v)
}

// WriteJSONWithDeadline keeps the deadline and write under the same lock as
// every other writer, so a keepalive cannot shorten another writer's deadline.
func (c *wsClient) WriteJSONWithDeadline(v interface{}, timeout time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
	defer c.conn.SetWriteDeadline(time.Time{})
	return c.conn.WriteJSON(v)
}

func (c *wsClient) WriteMessage(messageType int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteMessage(messageType, data)
}

// drainAndClose ends a short-lived sender's socket without losing the frames
// it just wrote.
//
// gorilla's Close on a connection with unread inbound data can put a RST on
// the wire, and a RST discards whatever the peer has not consumed yet. A
// sealed offer written microseconds before the close then disappears with no
// error on either side: the sender printed success, the relay never logged
// it, and the target never saw it. Closing properly and reading until the
// peer's close frame arrives guarantees the relay processed the writes.
func drainAndClose(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	_ = conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(500*time.Millisecond),
	)
	_ = conn.SetReadDeadline(time.Now().Add(750 * time.Millisecond))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	_ = conn.Close()
}

// armPingDeadline keeps a read deadline alive for as long as the relay keeps
// pinging.
//
// The relay's runPingLoop sends a Ping every wsPingInterval and the client
// answers with a Pong, so the client never receives a pong of its own: the
// frame that arrives here is a ping. A gorilla read deadline is absolute and
// the default handlers refresh nothing, so a read that expects liveness
// traffic to extend it fails on a healthy idle link once the deadline passes.
// Measured before the fix: interruptions spaced 93 seconds apart (the deadline
// was 90) on a link that was delivering nothing but its own keepalives.
//
// The default ping handler is replaced, not wrapped, so the pong reply it used
// to send is sent here too.
func armPingDeadline(conn *websocket.Conn, timeout time.Duration) {
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		return conn.WriteControl(
			websocket.PongMessage,
			[]byte(appData),
			time.Now().Add(5*time.Second),
		)
	})
	// A pong is not expected in this direction, but a client that pings should
	// not be penalised for it.
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(timeout))
	})
}
func (c *wsClient) ReadMessage() (int, []byte, error) {
	return c.conn.ReadMessage()
}

func (c *wsClient) Close() error {
	return c.conn.Close()
}

// relayDialer is a copy of websocket.DefaultDialer with Proxy disabled.
// DefaultDialer honors HTTP_PROXY/http_proxy, which would send the relay
// handshake — device id and name in the URL, the derived relay token in the
// X-Gaur-Token header — to a configured proxy in plaintext, off the tunnel and
// off the access-key link. Relay traffic must never leave through a third
// party, so the proxy hook is removed rather than inherited.
var relayDialer = func() *websocket.Dialer {
	d := *websocket.DefaultDialer
	d.Proxy = nil
	return &d
}()

func connectWS(cfg Config, token string) (*websocket.Conn, error) {
	// The relay address is resolved per attempt, not per process: the route
	// changes when the VPN comes or goes, and "always on" means the daemon
	// follows it without anyone touching a switch.
	addr, err := ensureRelayAddr(cfg)
	if err != nil {
		return nil, err
	}
	u := url.URL{
		Scheme: "ws",
		Host:   addr,
		Path:   "/ws",
	}
	q := u.Query()
	q.Set("device_id", cfg.DeviceID)
	q.Set("name", cfg.Name)
	u.RawQuery = q.Encode()

	// The relay token travels in a header, not the query string, so it never
	// lands in URL form (the relay accepts both; the header is the contract).
	header := http.Header{}
	header.Set("X-Gaur-Token", token)
	conn, _, err := relayDialer.Dial(u.String(), header)
	if err != nil {
		return nil, err
	}
	// Gorilla defaults to no read limit, so a malicious relay could send an
	// unbounded frame and OOM the client. 2 MiB is far above any protocol
	// message (sealed payloads cap at 512 KiB); an oversized frame closes the
	// connection instead.
	conn.SetReadLimit(wsReadLimit)
	return conn, nil
}

// wsReadLimit is the largest WebSocket frame any client accepts.
const wsReadLimit = 2 << 20

type transferRun struct {
	cancel context.CancelFunc
}

// daemonReadTimeout bounds how long the read loop waits for any relay
// traffic — data, pong, or close — before treating the link as dead. Without
// it a half-open connection (the relay host vanished without a close frame)
// blocks ReadMessage forever while the ping writes keep succeeding into the
// void. Package var so tests can shrink the window.
var daemonReadTimeout = 90 * time.Second

// daemonSession carries the daemon state that survives relay reconnects: the
// peer cache, transfer bookkeeping, and the MPRIS plumbing.
type daemonSession struct {
	cfg             Config
	relayToken      string
	peerCryptoKey   []byte
	sender          *CommandSender
	broadcaster     *MediaBroadcaster
	store           *peerStore
	activeTransfers *sync.Map
	mpris           *MprisManager
	localMedia      *LocalMediaWatcher
	status          *StatusPublisher
	statusWarned    map[string]bool
	statusWarnOrder []string
	screens         *screenCaptureRegistry
}

func runDaemon(cfg Config) {
	// One daemon answers the relay per machine. The relay keeps one peer per
	// device id, so a second daemon evicts the first and the two trade the
	// slot: the phone sees a link that drops every few seconds. A daemon that
	// finds the lock held waits instead of exiting, because the caller watches
	// this process to decide whether sharing is on (see acquireDaemonLock).
	release, waited, lockErr := acquireDaemonLock(daemonLockPath())
	if lockErr != nil {
		log.Printf("[DAEMON] Single-instance lock unavailable: %v", lockErr)
	}
	if waited {
		log.Printf("[DAEMON] Another daemon held the lock; took over after it stopped")
	}
	defer release()

	token, err := loadToken(cfg.TokenFile)
	if err != nil {
		log.Fatalf("[FATAL] %v", err)
	}
	relayToken, peerCryptoKey := DeriveSubKeys(token)

	// Fresh replay protection for this daemon lifetime.
	replayGuard = NewReplayGuard()
	resetBrowseState()
	fetchBusy.Store(false)

	sender := &CommandSender{cfg: cfg}
	mpris, mprisErr := NewMprisManager(sender.Send)
	if mprisErr != nil {
		log.Printf("[MPRIS] Disabled: %v", mprisErr)
	}
	broadcaster := &MediaBroadcaster{cfg: cfg}
	localMedia, localErr := NewLocalMediaWatcher(cfg, broadcaster)
	if localErr != nil {
		log.Printf("[MPRIS] Local watcher disabled: %v", localErr)
	}

	statusPublisher, statusErr := NewStatusPublisher(cfg, peerCryptoKey)
	if statusErr != nil {
		log.Printf("[STATUS] Disabled: %v", statusErr)
	}
	setDaemonStatus(statusPublisher)
	defer stopDaemonStatus()

	if err := ensureInboxDir(cfg.InboxDir); err != nil {
		log.Printf("[DAEMON] Inbox directory unavailable: %v", err)
	}
	log.Printf("[DAEMON] Starting gaur-share daemon as '%s' (ID: %s)", cfg.Name, cfg.DeviceID)
	log.Printf("[DAEMON] Incoming files will be saved to: %s", cfg.InboxDir)
	browseRoot := cfg.BrowseRoot
	if browseRoot == "" {
		browseRoot = defaultBrowseRoot()
	}
	log.Printf("[DAEMON] Browse root: %s", browseRoot)
	writePeersFile(cfg, nil)

	session := &daemonSession{
		cfg:             cfg,
		relayToken:      relayToken,
		peerCryptoKey:   peerCryptoKey,
		sender:          sender,
		broadcaster:     broadcaster,
		store:           &peerStore{},
		activeTransfers: &sync.Map{},
		mpris:           mpris,
		localMedia:      localMedia,
		status:          statusPublisher,
		statusWarned:    make(map[string]bool),
		screens:         newScreenCaptureRegistry(),
	}
	for {
		connected := session.runOnce()
		if !connected {
			time.Sleep(reconnectDelayDialFailed)
			continue
		}
		time.Sleep(reconnectDelayAfterLink)
	}
}

// runOnce runs one relay connection to completion: dial, heartbeat, and the
// message loop. It returns false when the dial itself failed so the caller
// applies the longer reconnect delay. The message loop exits on any read
// error — including the read deadline firing on a half-open link — after
// which the caller reconnects.
func (s *daemonSession) runOnce() bool {
	cfg := s.cfg
	conn, err := connectWS(cfg, s.relayToken)
	if err != nil {
		writePeersFile(cfg, nil)
		log.Printf("[DAEMON] Connecting to in-tunnel relay (%s)... Error: %v. Retrying in 5s...", cfg.RelayAddr, err)
		return false
	}
	client := &wsClient{conn: conn}
	s.sender.Set(client, s.peerCryptoKey)
	s.broadcaster.Set(client, s.peerCryptoKey)
	// A new relay connection gets one status resend immediately.
	s.status.SetWriter(client)

	log.Printf("[DAEMON] Connected to in-tunnel relay at %s. Standing by for incoming transfers...", cfg.RelayAddr)

	// Clipboard sync lives for the duration of this relay connection.
	clipCtx, clipCancel := context.WithCancel(context.Background())
	if cfg.Clipboard {
		switch cfg.ClipboardSource {
		case "socket":
			go runClipboardSocketServer(clipCtx, cfg, client, s.peerCryptoKey, s.store)
		case "poll":
			go runClipboardSync(clipCtx, cfg, client, s.peerCryptoKey, s.store)
		case "off":
			// Explicitly disabled.
		default:
			log.Printf("[CLIP] Unknown clipboard source %q; clipboard sync disabled", cfg.ClipboardSource)
		}
	}

	// Message loop. The deadline bounds every ReadMessage so a link that stops
	// delivering anything — half-open, relay hung — is detected instead of
	// blocking the daemon forever.
	//
	// The relay pings every peer every wsPingInterval, and a pong has to
	// re-arm this deadline explicitly. Gorilla's default pong handler is a
	// no-op, and a read deadline is absolute, so without this an idle but
	// perfectly healthy link timed out 90 seconds after the last *message* —
	// which reads as the daemon dropping every minute and a half for no
	// reason. Measured: interruptions spaced 93 seconds apart on an idle
	// link.
	armPingDeadline(conn, daemonReadTimeout)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(daemonReadTimeout))
		_, msgBytes, err := client.ReadMessage()
		if err != nil {
			clipCancel()
			s.screens.cancelAll()
			s.sender.Set(nil, nil)
			s.broadcaster.Set(nil, nil)
			s.status.SetWriter(nil)
			s.store.set(nil)
			writePeersFile(cfg, nil)
			log.Printf("[DAEMON] Relay connection interrupted: %v. Reconnecting...", err)
			_ = client.Close()
			break
		}

		var envelope map[string]interface{}
		if err := json.Unmarshal(msgBytes, &envelope); err != nil {
			continue
		}

		switch envelopeString(envelope, "type") {
		case "peers":
			peersRaw, _ := envelope["peers"].([]interface{})
			entries := buildPeerEntries(cfg, s.peerCryptoKey, peersRaw, s.warnStatusOnce)
			if s.status != nil {
				reading, ok := s.status.Current()
				applyOwnStatus(entries, cfg.DeviceID, reading, ok)
			}
			s.store.set(entries)
			writePeersFile(cfg, entries)
			s.broadcaster.SetPeers(peerIDs(entries))
			if s.localMedia != nil {
				s.localMedia.ForceRefresh()
			}
			// Presence traffic proves the cluster is listening: this is the
			// event that repaints an unchanged battery before it ages past
			// the freshness window. No timer is involved.
			s.status.RepaintIfStale()
		case "transfer_offer":
			txID := envelopeString(envelope, "transfer_id")
			if txID == "" {
				continue
			}
			if old, ok := s.activeTransfers.Load(txID); ok {
				old.(*transferRun).cancel()
			}
			ctx, cancel := context.WithCancel(context.Background())
			run := &transferRun{cancel: cancel}
			s.activeTransfers.Store(txID, run)
			go func() {
				defer func() {
					if cur, ok := s.activeTransfers.Load(txID); ok && cur.(*transferRun) == run {
						s.activeTransfers.Delete(txID)
					}
					cancel()
				}()
				handleIncomingTransfer(ctx, cfg, s.relayToken, s.peerCryptoKey, client, envelope)
			}()
		case "clipboard_update":
			go handleIncomingClipboard(cfg, s.peerCryptoKey, envelope)
		case "text_message":
			go handleIncomingText(cfg, s.peerCryptoKey, envelope)
		case "notification_event":
			go handleIncomingNotification(cfg, s.peerCryptoKey, client, envelope)
		case "sealed":
			go handleIncomingSealed(cfg, s.relayToken, s.peerCryptoKey, client, s.mpris, s.localMedia, envelope, s.screens)
		}
	}

	return true
}

// buildPeerEntries converts the relay's peers broadcast into peers-file
// entries, decrypting each peer's status blob when the relay carries one.
// Malformed blobs are skipped and reported through warn once per device; the
// relay never sees plaintext telemetry.
func buildPeerEntries(cfg Config, peerCryptoKey []byte, peersRaw []interface{}, warn func(string, error)) []peerFileEntry {
	statusKey := DeriveStatusKey(peerCryptoKey)
	entries := make([]peerFileEntry, 0, len(peersRaw))
	for _, p := range peersRaw {
		pMap, _ := p.(map[string]interface{})
		id, _ := pMap["id"].(string)
		// Ephemeral reqdev- sessions are one-shot CLI requesters (cam,
		// ask, browse) riding beside a device's real connection. They
		// are not devices, and publishing them would show the same
		// machine twice in a shell peer list while a command runs.
		if strings.HasPrefix(id, "reqdev-") {
			continue
		}
		name, _ := pMap["name"].(string)
		entry := peerFileEntry{
			ID:     id,
			Name:   name,
			Status: "online",
			// Self is the stable device id only, never the display name: two
			// machines can share a name (the default is "Lilac"), and a name
			// match would mark the other machine as this one — hiding it from
			// the shell peer list and skipping it in clipboard and media
			// fan-out.
			IsSelf: id == cfg.DeviceID,
		}
		if blob, _ := pMap["status"].(string); blob != "" && id != cfg.DeviceID {
			battery, charging, ts, err := DecodeStatusBlob(statusKey, id, blob)
			switch {
			case err != nil:
				if warn != nil {
					warn(id, err)
				}
			case !statusBlobFresh(ts, time.Now().UnixMilli()):
				// The blob authenticated but is older than the freshness
				// window: the relay replayed a stored status.
				if warn != nil {
					warn(id, errStatusStale)
				}
			default:
				entry.Battery = intPtr(battery)
				entry.Charging = boolPtr(charging)
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// applyOwnStatus fills the daemon's own peers entry from its local UPower
// reading. The relay may echo our own status blob, but the local reading is
// authoritative and avoids a round trip through the relay. The match is by
// device id, never by display name: two machines can share a name (the
// default is "Lilac"), and a same-name peer must keep its own telemetry.
func applyOwnStatus(entries []peerFileEntry, deviceID string, reading batteryReading, ok bool) {
	if !ok || deviceID == "" {
		return
	}
	for i := range entries {
		if entries[i].ID == deviceID {
			entries[i].Battery = intPtr(reading.Battery)
			entries[i].Charging = boolPtr(reading.Charging)
		}
	}
}

// statusFreshnessMs is how old an authenticated status blob may be before it
// is ignored. The relay stores blobs opaquely and can replay an old one; the
// authenticated ts is the only freshness signal. Ten minutes tolerates clock
// skew between cluster devices.
const statusFreshnessMs = 10 * 60 * 1000

// errStatusStale marks an authenticated status blob older than the freshness
// window.
var errStatusStale = errors.New("status blob is stale")

// statusBlobFresh reports whether an authenticated status timestamp is inside
// the freshness window. A timestamp slightly in the future (clock skew) is
// accepted; only old blobs are dropped.
func statusBlobFresh(ts, nowMs int64) bool {
	return nowMs-ts <= statusFreshnessMs
}

// statusWarnCapacity bounds the one-line-per-device warning memory. The relay
// controls the device ids it advertises, so an unbounded map would grow with
// its peer churn.
const statusWarnCapacity = 256

// warnStatusOnce logs a malformed status blob once per device. The peers
// handler runs in the single read-loop goroutine, so the map needs no lock.
// When the table is full the oldest device is dropped, mirroring the replay
// guard's FIFO eviction.
func (s *daemonSession) warnStatusOnce(deviceID string, err error) {
	if s.statusWarned == nil {
		s.statusWarned = make(map[string]bool, statusWarnCapacity)
	}
	if s.statusWarned[deviceID] {
		return
	}
	if len(s.statusWarned) >= statusWarnCapacity {
		if len(s.statusWarnOrder) > 0 {
			delete(s.statusWarned, s.statusWarnOrder[0])
			s.statusWarnOrder = s.statusWarnOrder[1:]
		} else {
			s.statusWarned = make(map[string]bool, statusWarnCapacity)
		}
	}
	s.statusWarned[deviceID] = true
	s.statusWarnOrder = append(s.statusWarnOrder, deviceID)
	log.Printf("[STATUS] Ignoring malformed status from %s: %v", singleLineDisplayName(deviceID), err)
}
