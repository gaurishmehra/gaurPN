# In-Tunnel End-to-End Encrypted File Sharing (gaur-share)

`gaur-share` is a zero-leak, zero-knowledge, peer-to-peer file transfer system operating 100% inside your Outline Shadowsocks VPN tunnel.

---

## 1. Security & Privacy Guarantees

* **Zero Wi-Fi Leakage:** No local network broadcasts, no mDNS/Bonjour, no ARP probes, and no raw internet UDP hole punching. With the VPN on, every byte flows strictly into the VPN's TUN interface; with it off, the relay socket is carried by the access key's Shadowsocks stream and nothing touches the local network either (see 1c).
* **Double-Layer Encryption:**
  1. *Outer Layer:* Shadowsocks AEAD (`chacha20-ietf-poly1305` or `aes-256-gcm`). Hides everything from local Wi-Fi, ISP, and cellular carriers.
  2. *Inner Layer:* End-to-End Ephemeral Key Exchange (**NIST P-256 / secp256r1 ECDH**) + Key Derivation (**HKDF-SHA256**) + Authenticated Streaming (**AES-256-GCM**).
* **Zero-Knowledge Dual-Key Architecture:**
  - The shared cluster token $T$ is never sent in raw form to the relay.
  - Clients derive $K_{relay} = \text{hex}(\text{HMAC-SHA256}(T, \text{"gaur-relay-auth-v1"}))$ for relay authentication and presence.
  - Clients derive $K_{peer} = \text{HMAC-SHA256}(T, \text{"gaur-peer-auth-v1"})$ kept strictly on end-devices.
  - Peer offers and accepts are signed with $K_{peer}$ via HMAC-SHA256 tags binding the transfer ID, recipient ID, and ephemeral public keys, preventing malicious or compromised relays from performing active Man-In-The-Middle (MITM) key swaps.
* **Nonce Integrity:** Legacy v1 streams use a strict sequential 96-bit counter. The v2 chunked transport uses the chunk index as the nonce and binds it in the AAD, so chunks may arrive out of order but cannot be reordered, dropped, duplicated, or moved between transfers.
* **Safety Numbers:** Ephemeral public keys and transfer IDs generate a deterministic 30-digit numeric fingerprint (6 blocks of 5 decimal digits) for out-of-band identity verification.
* **Path Traversal & Collision Protection:** Filenames are sanitized against directory traversal attacks, received streams are staged into hidden `.part` files until GCM tag verification succeeds, and duplicate names resolve automatically to numbered files (`file (1).ext`) without interrupting automatic file acceptance.
* **Zero-Knowledge VPS:** The relay daemon on the VPS binds exclusively to the loopback alias `198.51.100.1:9876` and cannot decrypt file contents. It stages opaque ciphertext chunks on disk so a dropped transfer can resume; chunks are evicted by TTL and a byte cap.

---

## 1a. Resumable Chunked Transport (v2)

Large transfers no longer ride a single sequential stream. Files are split
into 1 MiB chunks, each encrypted independently, and staged by the relay so a
dropped connection resumes instead of restarting.

### Identity and manifest

- `file_hash = SHA-256(plaintext file)`.
- `transfer_id = "tx-" + hex(HMAC-SHA256(K_peer, "gaur-transfer-id-v1" || file_hash))[:32]`.
  The same bytes always resume the same transfer, and the relay never sees the
  raw content hash.
- `session_id` is random per send attempt. The relay keys chunks by
  `(transfer_id, session_id, index)`, so a retry cannot collide with stale
  chunks from a previous attempt.
- The offer carries `chunk_size`, `chunk_count`, `file_hash`, and the
  per-chunk SHA-256 list. The offer auth tag binds all of them:
  `offer:v2:<transfer_id>:<receiver_id>:<sender_pub>:<file_hash>:<chunk_count>:<chunk_size>`.
- The legacy v1 tag also binds its offer metadata (since v3.1):
  `offer:v1:<transfer_id>:<receiver_id>:<sender_pub>:<base64(file_name)>:<file_size>`,
  computed over the raw pre-sanitization filename. Both current clients verify
  this format; peers older than v3.1 that sign the shorter `offer:` tag are
  rejected.

### Per-chunk encryption

- Nonce: 12 bytes, four zero bytes followed by the big-endian chunk index.
- AAD: `chunk:v2:<transfer_id>:<session_id>:<index>:<chunk_count>:<file_size>`.
- AES-256-GCM with the ephemeral ECDH session key.
- The receiver verifies GCM, the chunk length, and the per-chunk SHA-256 before
  writing at `index * chunk_size`.

Because the index is in the nonce and the AAD, chunks may arrive out of order,
but the relay cannot reorder them, move them between transfers, or replay a
chunk from another session.

### Relay endpoints

| Method | Path | Purpose |
|---|---|---|
| `PUT` | `/chunk?transfer_id=&session_id=&index=&device_id=&cap=` | Stage one ciphertext chunk |
| `GET` | `/chunk?transfer_id=&session_id=&index=&device_id=&cap=` | Fetch one ciphertext chunk |
| `GET` | `/chunk/status?transfer_id=&session_id=&count=` | List staged indices |
| `DELETE` | `/transfer?transfer_id=&session_id=&device_id=&cap=` | Drop a completed transfer |

All endpoints require `X-Gaur-Token` (the derived relay token). The token may
also arrive as a `token` query parameter from pre-v3.1 clients; current clients
always send the header so the token never appears in a URL. Chunks are
ciphertext; the relay cannot read them. The store is a cache, not durable
storage: it is cleared on relay restart, evicted after `-chunk-ttl` (default
24h), and bounded by `-chunk-max-bytes` (default 8 GiB) as a hard cap — once
the store is full, `PUT` for a transfer without staged chunks is refused with
507, while in-flight transfers may always finish. Set `-chunk-dir=""` to keep
chunks in memory only. The relay refuses to start when `-chunk-dir` names a
non-empty directory without its `.gaur-relay-chunks` marker, so a mistyped
path never wipes unrelated data.

### Transfer ownership (v3.1)

Chunk and transfer requests carry two extra params: `device_id` (the caller)
and `cap = hex(HMAC-SHA256(K_peer, "gaur-cap-v1:" + transfer_id + ":" + session_id))`.

- The first `PUT` for a transfer records its creator's `device_id` as the owner.
- Later requests are allowed for the owner, for any request with a valid `cap`
  (all cluster members can compute it), or — for legacy clients that send
  neither param — in "open mode" with a deprecation log. Once an owner exists,
  legacy open-mode access is refused with 403.
- This is relay-side policy, not a cryptographic boundary: every cluster member
  holds `K_peer` and can mint caps. Per-device identity keys (protocol v4) are
  the planned real fix.

The relay also enforces: one sender and one receiver per `/pipe` transfer (a
second connection claiming an occupied role gets 409), `device_id` matching
`^[A-Za-z0-9._-]{1,64}$` and names ≤128 bytes on `/ws` (400 otherwise), a
`-max-peers` cap (default 32; a reconnecting device still replaces itself),
a `-chunk-max-bytes` hard cap (new transfers get 507 once the store is full;
in-flight transfers may finish), a `-mailbox-max-target-bytes` per-device
mailbox cap (default 4 MiB; a target's own oldest entries are evicted first),
a per-IP auth-failure budget (10 failures/minute → 429 with `Retry-After`),
a startup bind guard that refuses to listen on any address not assigned
to a loopback interface, and WebSocket liveness deadlines: the relay pings
every client every 30 s (standard clients auto-pong), drops a connection
that neither sends traffic nor answers pings within 75 s, and bounds every
write to a client by a 15 s deadline so a stalled client cannot block its
correspondents. SIGTERM drains in-flight requests for up to 10 s, closes
WebSocket peers cleanly, and then exits.

### Resume flow

1. Sender hashes the file and sends the v2 offer.
2. Receiver loads `.part` and `.state` (a JSON chunk bitmap) from its inbox,
   or starts fresh, then accepts with `have: [indices already on disk]`.
3. Sender derives the session key and uploads only the missing chunks.
4. Receiver downloads missing chunks, verifies each one, writes at its offset,
   and persists the bitmap every 8 chunks or every second.
5. Receiver verifies the whole-file SHA-256, renames `.part` to the final name,
   and sends a signed `transfer_complete` receipt.
6. Sender reports success only after verifying the receipt. On failure it
   retries up to three times with a new `session_id`; the receiver cancels a
   superseded attempt so two downloaders never race the same `.part` file.

Limits: 1 MiB plaintext chunks, 4 MiB maximum ciphertext chunk, 65,536 chunks
per transfer (64 GiB at 1 MiB), and 4 concurrent chunk workers per side.

---

## 1c. Off-tunnel relay link (v3.2)

The relay is reached *through* Shadowsocks, not *by* it: the tunnel is what
puts the phone's packets on the VPS in the first place, and the relay's
loopback alias is what the SS server connects to once they arrive. Nothing
about that hop involves the TUN device, so the same access key can carry one
connection on its own.

`go/outlinev` exposes that as a loopback forwarder:

```go
addr, err := outlinev.StartRelayForwarder(accessKeyJSON, "198.51.100.1:9876")
// addr == "127.0.0.1:41234"; every accepted connection is dialled to the
// relay target through the Shadowsocks server named by accessKeyJSON.
```

- **No server change.** The relay keeps binding its loopback alias and keeps
  requiring `X-Gaur-Token`. There is no new listener, port, certificate, or
  bind-guard exception.
- **Same outer layer.** SS AEAD over the same server with the same cipher:
  server authentication, integrity, and metadata confidentiality are
  unchanged. The only difference is that the phone's other apps no longer
  ride it.
- **Same guard.** The target must still be a loopback, private, link-local, or
  TEST-NET IP literal — no hostnames, so no DNS lookup leaves the encrypted
  stream. The forwarder enforces this in Go as well as the client check in
  Kotlin, and the listener itself is `127.0.0.1`-only, so `RelayHosts` keeps
  accepting the resulting address.
- **Client side.** `ClusterLinkPolicy` names the owner of the link (`TUNNEL`,
  `DIRECT`, `NONE`); `RelayEndpoint` hands every call site the one address to
  use; `DirectRelay` owns the forwarder; `ClusterService` is a `specialUse`
  foreground service that exists only while the direct link does. The link is
  torn down, along with in-flight transfers, as soon as the policy says so.
- **Setting.** *Settings → Share without the VPN*, default on. Off restores
  the previous behaviour where the peer plane exists only while the tunnel is
  up.
- **Controls.** Two controls, named for what they carry:

  | State | Primary | Companion |
  | --- | --- | --- |
  | tunnel up | Disconnect gaurPN — clears the link switch and stops the tunnel | Disconnect VPN — stops the tunnel, link re-homes on the direct route |
  | link up, tunnel down | Disconnect gaurPN — ends both | Connect VPN — starts the tunnel, link hands over to it |
  | all down | Connect gaurPN — arms the link only, tunnel stays off | Connect VPN — starts the tunnel, and sharing rides it |
  | no cluster key | Add server | — |

  A connected tunnel always carries the link regardless of the link switch,
  so a session started from the QS tile or at boot never comes up without
  sharing. "Connect gaurPN" is hidden when *Share without the VPN* is off,
  because there is then no route for it to take.
- **Desktop.** `desktop-client` uses the same shared package
  (`go/relaylink`, via a local `replace`) so the two clients cannot drift on
  the target guard or the cipher wiring. The daemon resolves its route per
  connection attempt: `auto` prefers the tunnel and falls back to the access
  key, which is why a running daemon is the same thing as "sharing on" and the
  desktop needs no second switch. Quickshell starts it for the shell's
  lifetime and sets `Theme.clusterActive` from it; clipboard sync, the Share
  page and notification forwarding all read that flag, not the VPN state.
- **What it is not.** It is not a LAN mode: there is still no discovery, no
  broadcast, and no direct device-to-device path. Each device talks to the VPS
  and to nothing else.
- **Every HTTP dial goes through the resolved route — the camera pipe
  included.** The camera's receiver GET used to dial `cfg.RelayAddr` directly,
  which is only reachable inside the VPN tunnel. With the VPN off the desktop
  reaches the relay through the access key's forwarder on loopback, so the GET
  never arrived: the phone accepted, the camera started, and the desktop sat on
  "Waiting to accept" forever because the relay could never pair the two sides.
  `camPipeURL` now uses the same resolved authority as the chunk transport.
  Verified: through the running forwarder, an HTTP request to the relay's
  `/pipe` returns the relay's own 401 for a bad token — the path reaches the
  relay, which it never did before.
- **The link carries HTTP too, not only the socket.** Every chunk endpoint
  (`/chunk`, `/chunk/status`, `/transfer`) resolves its authority through the
  same route logic as the WebSocket. Off-tunnel that authority is the link's
  loopback address. This is not a detail: dialling the configured relay
  address directly works only while the VPN carries it, so a VPN-less desktop
  could open the link, register, accept a transfer, and then time out on the
  first chunk. A loopback relay address (a fixture, or the tunnel's own local
  proxy) is dialled as-is and skips route selection, because the link exists to
  reach an address that is not routable.
- **Relay clients ignore ambient HTTP proxies.** Desktop WebSocket and cloned
  HTTP transports set `Proxy=nil`; the camera's hand-built transport has no
  proxy hook. This covers chunk, metadata, camera, and legacy pipe requests.
  `HTTP_PROXY`/`HTTPS_PROXY` therefore cannot receive the relay token header or
  transfer metadata. The process-wide default transport remains unchanged for
  unrelated HTTP clients.
- **Legacy pipes bound idle time, not total duration.** The desktop v1 receiver
  uses the same resolved authority as chunk transfers and resets a five-minute
  idle timer on every read. Slow progress can finish; a black-holed stream and
  a superseded transfer are still canceled.

#### Keeping the link up

The relay keeps one connection per device id, so a client's worst enemy is a
second connection claiming to be it. Three rules follow, and breaking any of
them shows up as a link that "drops all the time".

- **One socket at a time.** A connect attempt that is still handshaking owns
  the slot. Replacing it opens a second registration, and the relay answers two
  registrations for one id by evicting the first: a reconnect loop, not a
  recovery. On Android the handshake window is 20 s (`HANDSHAKE_GRACE_MS`); past
  that the socket is treated as abandoned and replaced. Desktop one-shot file
  sends and notifications use per-invocation `<stable>-out-<pid>-<sequence>`
  connection ids, truncating only the socket prefix to 64 characters while
  sealed payloads keep the full stable `sender_id`. Concurrent invocations
  therefore evict neither each other nor the daemon.
- **A liveness probe the client can observe.** The Android control socket pings
  every 15 s and OkHttp fails the socket when the pong misses. The relay's own
  ping only proves the client can reach the relay; when a flow dies silently
  (cell to Wi-Fi handover, carrier NAT rebind, the tunnel torn down under a live
  socket) the server's FIN lands on a path that no longer exists and neither end
  gets a close callback. Without a client-side probe the socket object stays
  valid and `send` keeps buffering while nothing moves.
- **A convergence backstop that parks when the link is healthy.** The
  supervisor suspends on a liveness flow and only wakes once the socket is down,
  so being connected costs no timer. It used to poll every 15 s regardless,
  which is four wakeups a minute all night to learn nothing. It is a backstop,
  not the recovery path: a normal close already schedules its own retry, and a
  forced Wi-Fi drop recovered with zero supervisor attempts (measured).
- **A terminal callback from a replaced socket must reconcile, not vanish.**
  OkHttp applies a `close()` marked during the handshake only after the open
  callback, so a dial abandoned mid-race still opens, and its `onOpen` used to
  resurrect the link flags for a socket the manager had already discarded —
  while the identity guard then dropped its close callback silently. The phone
  painted itself "Online · 2 devices" with no socket at the relay, and nothing
  recovered it: the supervisor parks on the liveness flow, which a resurrected
  flag never releases. This is the zombie that made every tunnel toggle look
  like a random drop. Now a stale socket's open, close and failure callbacks
  all release the dial slot (only if they own it) and re-apply the supervisor's
  own rule, so a closed-while-dialing race converges onto a fresh socket instead
  of a corpse.
- **A dead tunnel path must not pin the link to the tunnel.** The system
  reports a VPN CONNECTED while its upstream is a black hole (a carrier NAT
  rebind under a sustained camera burst was the live case: seven healthy
  ping/pongs, then silence), so "tunnel connected" alone cannot pick the route.
  A network-level failure of a tunnel-mode socket (no HTTP answer at all — an
  HTTP code, even 401, proves the relay was reached) marks the tunnel path dead
  for five minutes: the link policy hands the socket to the direct route, the
  tunnel is asked to rebuild its engine (`ACTION_HEAL`, the same bounce a
  network change triggers), and one probe is scheduled at the cooldown's end —
  a single-shot chain that only exists after a real failure. The mark only
  means something while the tunnel is up: a phase leaving CONNECTED (a user
  stop, a bounce) clears it, because the next engine starts with a fresh
  upstream and a still-dead path re-marks within one failed dial.
  `ClusterLinkPolicy` stays the single decision point; the dead flag is an
  input, not a bypass.
  A genuine network change resets the backoff, because a new path is a new
  opportunity rather than another failure on the old one.
- **Media commands are fire-and-forget, and used to be discarded.**
  `gaur-share media <device> <play|pause|play_pause|next|previous|stop|seek <ms>|volume <0..1>>`
  sends the same sealed `media_command` the desktop's MPRIS bridge sends. The
  verb is the only one that writes and closes in the same tick, and a bare
  `Close` on a socket with unread inbound data puts a RST on the wire, so the
  relay never saw the frame: the CLI printed "Sent", the phone logged nothing,
  and the mailbox stayed empty. The call site now drains before closing.
  Verified: `volume 0.9` moved the phone's STREAM_MUSIC speaker level from 2 to
  13 of 15, then back to 3.
  A session's `close()` is deliberately *not* a drain: the camera streams while
  its WebSocket pump reads, and a second `ReadMessage` on a gorilla connection
  is a data race (it tripped `-race` in the camera tests before that was clear).
  Only callers that own the sole reader drain.
- **Volume is device-level, not transport-level.** It used to sit behind the
  lookup that returns when no media session exists, so a phone with nothing
  playing ignored a volume command. Handled before that lookup now.
- **Fire-and-forget writers must drain before closing.** Text shares join that
  list: `send-text` wrote one frame and closed in the same tick. Verified: five
  shares in a row all reached the phone. `media` and `notify`
  write one sealed frame and finish; a bare `Close` in the same tick can put a
  RST on the wire when inbound data is still unread, and the relay never
  consumes the frame. Notifications worked by luck, depending on whether the
  peer-list broadcast happened to be sitting unread. Both drain now. Verified:
  five notifications in a row all arrived, and `volume 0.5` landed at level 7
  of 15, exactly half.
- **A disabled receiver says so, once.** `handleCommand` returns immediately
  when media sync is off, and a media command has no reply channel, so the
  desktop cannot tell. It now logs one line per process, and one per command
  when there is no session to control.
- **A target that stops answering queues too.** Resolution runs against the
  relay's peer list, and that list can still show a device whose network has
  just died: the relay only drops a peer after its pings fail. The legacy send
  path then waits for an accept that never comes and fails, which loses the
  transfer in exactly the case queueing exists for. A failed attempt now falls
  back to the queued path, so the file is staged and delivered when the device
  returns. Verified end to end: cut the phone's network, `send` printed "Lilly
  stopped answering; queueing the rest", the mailbox grew, and restoring the
  network delivered a byte-identical file with no user action.
  The fallback must restore the sender's stable id first: the legacy path
  rewrites `DeviceID` to a throwaway `send-<pid>`, and offering under that id
  gets the offer rejected as an untrusted sender *after* the mailbox has
  drained, which loses the file silently.
- **An offline target queues automatically.** `send <device-id>` resolves the
  target against the relay's live peer list; when the id is not present, the
  target is offline, and the send falls back to the queued path instead of
  failing. The relay stages the ciphertext, holds the sealed offer in the
  mailbox, and the device collects it on its next join (`Mailbox.Drain` removes
  an entry only after the write succeeds, so delivery is at-least-once and the
  receiver dedupes by `msg_id`). A *name* cannot be queued, because the mailbox
  is keyed by id, so `send "Lilly"` still needs the device online.
- **The tunnel survives a process death, and respects a deliberate stop.**
  Android revokes a VPN when its process dies and rebinds the service with
  `SERVICE_INTERFACE` *without* re-delivering the start intent, so
  `onStartCommand` never runs and a recovery hooked there never fires. Measured
  before the fix: crash with the tunnel up left the VPN disconnected with the
  service record present and no app log at all.
  Two things changed. `onBind` now runs the recovery when the system rebinds
  with nothing set up, and the tunnel's intent is persisted as
  `tunnel_wanted` (set on connect, cleared by a deliberate stop), so the
  notification-listener rebind — the one service Android always restarts — can
  resume the tunnel when it was wanted and leave it alone when it was not.
  Verified both ways: crash with the tunnel up logged `Tunnel was wanted before
  the process died; reconnecting` and was connected again in about half a
  second; crash after pressing Disconnect produced no attempt at all.
- **The ongoing notification carries live link state.** It reads
  `Online · 2 devices` or `Online · 2 devices · 1 drop`, and
  `Reconnecting · 3 drops so far` while it is down. The counters move on a
  phase change only, never on a timer, and the notification is the one surface
  a user sees without opening the app. Before this it always said the same
  sentence, so a phone that had been dropping all evening looked exactly like a
  healthy one. Verified on device with `dumpsys notification --noredact`: the
  text followed a forced Wi-Fi drop and recovery without a relaunch.
  It deliberately carries no uptime. The notification repaints only on a phase
  change, so "up 14m" would be true for a moment and then sit there lying for
  hours; devices and drops only move on events, so they stay correct between
  repaints.
- **A short call must not inherit an infinite read.** The Android client keeps
  one OkHttp instance per traffic shape, on purpose: `socketClient` for the
  control WebSocket (unbounded read, 15 s liveness ping, which is where its
  liveness comes from), `LiveConnection` for the camera pipe (unbounded read,
  130 s write backstop beyond the accept window, one long request), and
  `RelayConnection.chunkClient` for chunk uploads and
  downloads, which are short calls bounded at 30 s per read and 60 s per call.
  Chunk traffic on either long-lived client would hang forever against a relay
  that accepted the connection and then went quiet, and the retry loop around
  the call would never run. `ChunkClientTimeoutTest` pins the shape. An earlier
  shared client had no remaining users once all three moved off it and was
  deleted rather than left behind.
- **Keepalives must re-arm the read deadline.** The relay pings every peer
  every 30 s. The desktop daemon bounds each read at 90 s so a half-open link is
  caught, and a gorilla read deadline is absolute, so the ping handler has to
  push it forward. It did not, and the daemon dropped a healthy idle link every
  90 seconds: measured as interruptions spaced 93 seconds apart, three of them
  in a five-minute idle window. With the handler in place the same window is
  silent. A client in this codebase that sets a read deadline on a long-lived
  socket must arm a ping or pong handler with it.
- **Two browse views, and they can disagree.** `Download/`, `DCIM/`,
  `Pictures/` and the other named roots are the MediaStore view: they list what
  the media scanner has indexed. `Storage/` is the filesystem view and is
  offered only with all-files access. A file written outside the scanner (an
  `adb push`, some app's private temp file) can be missing from the named root
  and present under `Storage/`; fetching it by the named path answers
  `not_found`. Measured: a pushed 2 MB file was invisible to `Download/` until a
  media scan, and fetchable through `Storage/Download/` immediately. A picker
  that sees `not_found` should retry the same relative path under `Storage/`.
- **Clipboard polling parks on the display, it does not sleep-poll.** Android
  10+ has no clipboard-changed callback for a background app, so the phone has
  to poll, and each poll needs the 1x1 focus overlay. The loop used to wake
  every 3 s regardless and ask whether the display was on: 20 reads a minute,
  all night, to be told no. It now watches `ACTION_SCREEN_ON`/`ACTION_SCREEN_OFF`
  and suspends on a flow while the display is off, so the wakeups stop
  entirely. Measured on the device: 20 reads in 60 s with the screen on, **0**
  with it dozing.
- **Abandoned staging is swept.** A failed receive keeps its hidden
  `.part`/`.state` in Downloads so the sender can resume. Nothing removed them
  once the sender gave up, so an abandoned transfer left its bytes there for
  good: a 2 GiB transfer meant 2 GiB of invisible files. Once per process start,
  and off the main thread, the app deletes staging files whose name matches the
  exact staging shape and whose `lastModified` is older than seven days. That
  pattern-only filter means a user's own dotfile is never touched, and the
  modification time means a transfer still in flight cannot be swept. Verified
  on the device: 8 staging files before, 6 after, two weeks old.
- **The offer must expire before the data it points at.** A queued offer
  refers to ciphertext staged for the receiver to fetch, so the mailbox window
  (1 h by default) has to be shorter than the chunk window (24 h). The reverse
  would hand a long-offline device an offer whose bytes were already evicted: a
  delivery that cannot succeed and that reads at the far end as a transfer
  failure. `TestMailboxTTLExpiresBeforeStagedChunks` asserts the ordering,
  because the two are independent flags.
- **The queue is observable.** `GET /mailbox?target=<device-id>` (authenticated
  with the relay token) answers what the relay is holding for one device:
  entry count, bytes, and when the oldest entry expires, plus the TTL window.
  It is routing metadata only. The relay cannot open an envelope, so there is
  nothing else it could reveal, and it never stored a sender id.
  `gaur-share pending <device-id>` prints that answer, which is what makes
  "queue it and check later" a workflow instead of a guess. The default mailbox
  TTL is one hour.
- **A short-lived sender must close gracefully.** A sender that writes a
  sealed offer and exits immediately can lose it: closing a WebSocket that has
  unread inbound data can put a RST on the wire, and a RST discards whatever
  the relay had not consumed yet. The offer then vanishes with no error on
  either side, while the sender prints success. `gaur-share send --to`,
  `--all` and `--offline` send a close frame and read until the peer's close
  arrives before dropping the connection.
- **One daemon per desktop.** The daemon holds an exclusive lock
  (`$XDG_RUNTIME_DIR/gaur-share/daemon.lock`, or
  `~/.cache/gaur-share/daemon.lock`) for its lifetime. Two daemons share one
  device id and trade the relay's slot forever. A second daemon parks on the
  lock instead of exiting, because Quickshell reads whether its spawned child
  is alive to decide `Theme.clusterActive`; exiting would report sharing off
  while a daemon is answering the relay. When the holder stops, the parked one
  takes over.

---

## 2. Server Setup (`oracle-1`)

The server runs `gaur-relay`, a single lightweight Go binary managed via `systemd`.

### Systemd Service Configuration
File path: `/etc/systemd/system/gaur-relay.service`

```ini
[Unit]
Description=GaurPN In-Tunnel File Sharing Relay
After=network.target

[Service]
Type=simple
# The relay only needs privileges to create the loopback alias. On a hardened
# host, create 198.51.100.1/32 with a separate oneshot unit and run this
# service as a dedicated user instead.
User=root
ExecStartPre=-/usr/sbin/ip addr replace 198.51.100.1/32 dev lo
ExecStart=/opt/gaur-relay/gaur-relay -bind 198.51.100.1:9876 -token-env GAURPN_CLUSTER_TOKEN -chunk-dir /var/lib/gaur-relay/chunks -chunk-max-bytes 8589934592 -mailbox-ttl 1h -mailbox-max-bytes 16777216 -mailbox-max-target-bytes 4194304
StateDirectory=gaur-relay
Environment="GAURPN_CLUSTER_TOKEN=YOUR_PRE_SHARED_SECRET_TOKEN"
Restart=always
RestartSec=3
LimitNOFILE=65535
MemoryMax=64M

[Install]
WantedBy=multi-user.target
```

### Server Management Commands
```bash
# Check service status
sudo systemctl status gaur-relay

# View live relay logs (shows connection handshakes without any payload inspection)
sudo journalctl -u gaur-relay -f
```

---

## 3. Laptop / Desktop Setup (Linux, macOS, Windows)

The companion client is a single binary: `gaur-share`.

### Step 1: Install the Binary
* **Linux (x86_64 / ARM64):**
  ```bash
  sudo cp gaur-share /usr/local/bin/gaur-share
  sudo chmod +x /usr/local/bin/gaur-share
  ```
* **macOS (Apple Silicon / Intel):**
  ```bash
  sudo cp gaur-share /usr/local/bin/gaur-share
  sudo chmod +x /usr/local/bin/gaur-share
  ```
* **Windows:**
  Place `gaur-share.exe` in `C:\Program Files\gaur-share\` and add it to your `PATH`.

### Step 2: Configure Environment or Config File
Create `~/.config/gaur-share/config.json` (mode `0600`; `cluster_token` may
instead live in `cluster.key` or `GAURPN_CLUSTER_TOKEN`):
```json
{
  "device_name": "Gaurish-Laptop",
  "relay_address": "198.51.100.1:9876",
  "cluster_token": "YOUR_PRE_SHARED_SECRET_TOKEN",
  "access_key": "ss://YOUR_ACCESS_KEY",
  "relay_link": "auto",
  "download_dir": "~/Downloads/gaur-inbox"
}
```

`access_key` is the same `ss://` key the VPN client uses. It is what lets the
desktop reach the relay while its own VPN is off (see 1c); the key is read from
this file or `GAURPN_ACCESS_KEY`, never from a flag, because a secret on a
command line lands in shell history. `relay_link` is `auto` (default),
`tunnel`, or `direct`:

| `relay_link` | Behaviour |
| --- | --- |
| `auto` | Probe the relay address; use the tunnel if it answers, otherwise open the access-key link. Survives the VPN going up or down without any switch. |
| `tunnel` | Always dial the relay address and rely on the OS route into the VPN. |
| `direct` | Always carry the link through the access key, even when the tunnel is up. |

### Step 3: Usage

#### 1. Start the Background Daemon (Receives Files)
```bash
gaur-share daemon
```
* Incoming files are automatically decrypted and saved to `~/Downloads/gaur-inbox/`.
* Sends desktop notifications via `notify-send` (Linux), AppleScript (macOS), or Toast (Windows).

#### 2. List Online Devices
```bash
gaur-share list
```
*Output:*
```text
ONLINE CLUSTER DEVICES
────────────────────────────────────────────────────────────
DEVICE ID                NAME                         STATUS
android-f3dd4a01         Lilly                        online
lilac-76eef038           Lilac                        online (this device)
```

One-shot commands resolve the route per attempt, so `list`, `send`, and the
daemon all work with the VPN off: `gaur-share -relay-link=direct list` forces
the access-key route and prints it (`[LINK] Relay via the access key: …`).

#### 3. Send a File to Phone
```bash
gaur-share send "Pixel 8" ~/Documents/report.pdf ~/Documents/notes.pdf
```
*Output:*
```text
Target located: Pixel 8 (phone-a81f3b)
Sent transfer offer for 'report.pdf' (14.20 MB). Waiting for acceptance...
Transfer accepted! Ephemeral E2EE session verified. Safety number: 63877 21084 56392 35848 28620 54908
Streaming: [██████████████████████████████] 100.0% (14.2/14.2 MB) - 48.2 MB/s
Transfer successfully completed in 0.3s!
```

#### 4. Send Text or a Link
```bash
gaur-share send-text "Pixel 8" "https://example.com/recipe"
echo "otp 482913" | gaur-share send-text "Pixel 8" -
```
The receiver gets a notification with **Copy** and, for URLs, **Open**.

#### 5. Send a Folder
```bash
gaur-share send "Pixel 8" ~/Pictures/holiday
```
Folder contents are sent as a flat batch; relative paths are not preserved yet.

#### 6. Pair from the Relay QR
```bash
gaur-share pair "gaur://pair?relay=198.51.100.1%3A9876&token=..."
```
The token is written to `~/.config/gaur-share/cluster.key` with mode `0600`.

#### 7. Local Browser UI
```bash
gaur-share ui
```
Binds `127.0.0.1`, prints the URL, and opens a page with peers, text sending,
and drag-and-drop file sending. Each action shells out to the same binary, so
the UI uses the same crypto and relay paths as the CLI.

---

## 4. Android Client (`gaurPN`)

1. Open `gaurPN`. Connect to your Outline VPN, or leave it off and keep
   **Share without the VPN** enabled — cluster devices are reachable either
   way.
2. In **Settings**, tap **File Sharing Settings** to set your device name and paste your `Cluster Token`.
3. On the **Home Screen**, a **"Cluster Devices"** card appears below the VPN status ring showing online peers.
4. Tap any device to pick a file and initiate instant transfer.
5. Incoming transfers display an Android notification with progress and an action to open the file directly from `Downloads/`.
6. Share a link or text from any app through the Sharesheet; the receiving device gets a notification with **Copy** and **Open**.
7. **Settings → Transfer history** reopens received files, retries failed sends, and resends text/links.
8. **Settings → Trusted devices** pins peers by stable ID and can reject offers from untrusted devices.

---

## 5. Clipboard Sync

Clipboard sync uses the same authenticated WebSocket as file sharing. Each device sends the newest local clipboard item to every other online peer; the relay forwards it without inspecting the payload.

### Wire Format

```json
{
  "type": "clipboard_update",
  "target_id": "peer-id",
  "msg_id": "clip-<uuid>",
  "ts": 1730000000000,
  "kind": "text" | "image",
  "mime": "text/plain" | "image/png" | "image/jpeg",
  "nonce": "<base64 12-byte GCM nonce>",
  "data": "<base64 AES-256-GCM ciphertext>"
}
```

The relay adds `from_id`, `from_name`, and `relay_ts` before forwarding. Receivers order updates by `relay_ts` (falling back to the sender's `ts` if the relay is older), so the most recent copy wins even when device clocks disagree.

### Encryption

- `K_peer = HMAC-SHA256(cluster_token, "gaur-peer-auth-v1")`
- `K_clipboard = HMAC-SHA256(K_peer, "gaur-clipboard-v1")`
- AES-256-GCM with a fresh 96-bit nonce per message.
- AAD: `clipboard:<from_id>:<msg_id>:<ts>:<kind>:<mime>`.

The AAD binds the routing metadata to the ciphertext. A modified `from_id`, timestamp, kind, or MIME type fails authentication. The relay cannot decrypt the payload.

### Android Background Read

Android 10+ only allows the focused app or the default IME to read the clipboard. gaurPN is neither, so `ClipboardSyncManager`:

1. Tries a direct read (works when gaurPN is foreground).
2. Otherwise adds a 1x1 focusable `TYPE_APPLICATION_OVERLAY` window, waits for the UID to become the focused window, reads `getPrimaryClip()`, and removes the window.
3. Skips polling while the screen is locked or off.
4. Suppresses the just-applied remote hash so it is not echoed back.

This is not silent: Android may show its "pasted from clipboard" privacy toast once per new clip. A default-IME, Shizuku, or root integration would avoid the toast and the focus flicker, but requires additional setup.

### Desktop Event Source

The daemon supports three sources via `-clipboard-source`:

- `socket`: Quickshell watches `~/.cache/cliphist/db` with `FileView` (inotify) and, on change, runs `cliphist list`/`cliphist decode` for the newest entry. It sends one JSON line to `$XDG_CACHE_HOME/gaur-share/clipboard.sock`; the daemon encrypts and forwards it. No polling.
- `poll`: the daemon reads the clipboard once per second. Kept for standalone/legacy use.
- `off`: disabled.

The included `~/.config/quickshell/services/ClipboardSync.qml` implements the socket source. It never reads the 65 MB BoltDB; `blockAllReads: true` keeps `FileView` to a pure inotify watcher. The only timers are one-shot debounce/retry timers, not periodic polls.

### Images

- Android decodes the clipboard image, downsamples it to at most 2048 px, and re-encodes as PNG (alpha) or JPEG. Maximum payload is 8 MiB.
- Received images are written to `filesDir/clipboard/` and exposed through a `FileProvider` URI so the pasting app can read them.
- Desktop image support uses `wl-paste`/`wl-copy`, `xclip`, `pngpaste`, or PowerShell depending on the OS.

### Echo and Replay Protection

- Every payload is hashed (SHA-256 over kind + MIME + bytes). A device ignores a local clip whose hash matches the last sent or last applied clip.
- A remote update is ignored when its `relay_ts` is not newer than the last applied update.
- Sensitive clips (`ClipDescription.EXTRA_IS_SENSITIVE`) are skipped on Android unless the user explicitly enables them. Desktop clients cannot detect this platform flag, so run the daemon with `-clipboard-source=off` on machines that handle secrets.

### Per-Device Exclusions

Clipboard broadcasts skip peers listed in the local exclusion set. Android exposes
this as a switch per online device under **Settings → Clipboard Sync**. The
exclusion is local; the relay is not told about it.

---

## 6. Text and Link Sharing

New clients send text and links as a sealed v3 `text` envelope (section 11), so
the relay does not see the sender. The older `text_message` format below remains
for compatibility.

Text and links use a one-shot message on the same authenticated WebSocket as
file transfers and clipboard sync. The relay forwards it and adds `from_id`,
`from_name`, and `relay_ts`; it never stores the payload.

```json
{
  "type": "text_message",
  "v": 1,
  "target_id": "peer-id",
  "sender_id": "stable-device-id",
  "msg_id": "text-<uuid>",
  "ts": 1730000000000,
  "kind": "text" | "url",
  "nonce": "<base64 12-byte GCM nonce>",
  "data": "<base64 AES-256-GCM ciphertext>"
}
```

- `K_text = HMAC-SHA256(K_peer, "gaur-text-v1")`, domain-separated from file
  transfers and clipboard sync.
- AAD: `text:<from_id>:<msg_id>:<ts>:<kind>`.
- Maximum plaintext: 64 KiB.
- `kind` is `url` when the text starts with `http://` or `https://`, otherwise
  `text`.
- Android shows a notification with **Copy** and, for URLs, **Open**. It does
  not silently replace the clipboard.
- The desktop daemon copies the text to the clipboard and raises a notification.
- Android's Sharesheet accepts `text/plain`; the desktop uses
  `gaur-share send-text <device> <text|->`.

---

## 7. Pairing and Onboarding

`gaur-relay -init` generates a 32-byte cluster token, writes it with mode `0600`,
and prints a QR containing:

```text
gaur://pair?relay=<host:port>&token=<cluster-token>&dns=<dns-server>&name=<optional>
```

- Scanning the QR with the system camera opens gaurPN through the `gaur` scheme.
  The app stores the relay address, token, and DNS server. No camera permission
  or in-app scanner is required.
- `gaur-share pair '<uri>'` writes the token to `~/.config/gaur-share/cluster.key`
  (mode `0600`) and updates `config.json` without putting the token in it.
- Restart the relay after `-init` so it loads the new token.
- To pair another device to the existing cluster without rotating the token,
  run `gaur-relay -qr -token-file <path> -pair-relay <addr> -pair-dns <addr>`.
- The URI contains the cluster secret. Treat it like a password and do not paste
  it into logs, chat, or issue reports.

---

## 8. Trusted Devices

Each install persists a stable device ID. The trust list is local to each peer:

- **Trust** adds a device ID and name to the local list.
- **Revoke** removes it. The device can still reach the relay with the cluster
  token, but this device will reject its offers when **Only accept from trusted
  devices** is enabled.
- Untrusted offers are rejected with `"reason": "untrusted"` and a local
  "Transfer blocked" notification.
- To remove a device's relay access entirely, rotate the cluster token and
  re-pair the remaining devices. Trust is peer-side; the token remains the
  cryptographic boundary.
- **Android**: Settings → Trusted devices.
- **Desktop**: `gaur-share trust <device>`, `gaur-share untrust <device>`,
  `gaur-share trusted`, and `gaur-share trust-mode on|off`. The daemon reads
  `~/.config/gaur-share/trusted.json` and `only_trusted` from `config.json`
  (or the `-only-trusted` flag). Both sides enforce the list for file offers
  and text messages.

---

## 9. DNS Through the Tunnel

The Android client sends DNS to AdGuard Home on the VPS instead of a public
resolver:

- AdGuard Home listens on the VPS private address `10.0.0.182:53` (in addition
  to `127.0.0.1:53`). The address is not publicly routable. With Docker Compose:

  ```yaml
  ports:
    - "127.0.0.1:53:53/tcp"
    - "127.0.0.1:53:53/udp"
    - "10.0.0.182:53:53/tcp"
    - "10.0.0.182:53:53/udp"
  ```
- The app adds `10.0.0.182` as a VPN DNS server and a `/32` host route. The host
  route is more specific than the LAN-bypass excludes, so the resolver stays
  reachable through the tunnel even when LAN access is enabled.
- Modes: **AdGuard** (default), **System** (the underlying network's resolvers,
  still through the tunnel), and **Custom** (comma-separated IPv4/IPv6).
- The relay and AdGuard are separate services. The relay never sees DNS
  queries; they are ordinary tunneled UDP to the VPS.

### Kill switch

While the tunnel is reconnecting, the TUN interface stays established with its
routes intact but no reader. Packets are dropped instead of falling back to the
physical network. The interface is released on a final disconnect, when the
user stops the VPN, or when the kill switch is disabled.

---

## 10. Desktop Web UI

`gaur-share ui` starts an HTTP server on `127.0.0.1` (random port by default),
prints the URL, and opens it in the browser. It provides:

- the online peer list,
- a text/link form,
- a file picker with drag-and-drop.

Each action shells out to the same `gaur-share` binary with the same config, so
the UI cannot bypass the CLI's encryption or relay behavior. Uploaded files are
staged in a temporary directory, sent, and deleted. The server binds loopback
only and never renders the cluster token.

---

## 11. Sealed v3 Envelopes, Offline Delivery, and One Upload

v3 messages use a sealed envelope:

```json
{
  "type": "sealed",
  "v": 3,
  "target_id": "device-id",
  "msg_id": "seal-<uuid>",
  "ts": 1730000000000,
  "kind": "offer" | "complete" | "text" | "notification" | "notification_action" | "media_state" | "media_command" | "browse" | "browse_listing" | "fetch" | "request" | "request_declined" | "ask" | "ask_response" | "open" | "open_result" | "cam_control",
  "nonce": "<base64>",
  "data": "<base64>"
}
```

- Key: `K_seal = HMAC-SHA256(K_peer, "gaur-seal-v3:" + kind)`.
- AAD: `seal:v3:<target_id>:<msg_id>:<ts>:<kind>`.
- The inner JSON includes `sender_id`, `sender_name`, and the payload.
- The relay does **not** add `from_id`/`from_name` for `sealed` messages, and
  strips them if a client includes them. It adds only `relay_ts` and forwards
  to `target_id`.
- Receivers drop any sealed envelope whose `target_id` does not match their own
  device id (defense against a malicious relay redirecting mail). Desktop
  receivers authenticate before deduplicating `msg_id`, so an invalid frame
  cannot consume a replay-guard entry. On both clients, `media_command`
  envelopes expire 30 s after the authenticated outer `ts`, never `relay_ts`
  (§13).
- If the target is offline, the relay stores the envelope in an in-memory
  mailbox with a TTL (default 1h), a global byte cap (default 16 MiB), and a
  per-target byte cap (`-mailbox-max-target-bytes`, default 4 MiB) so one
  device cannot monopolize the queue. On reconnect,
  the mailbox is drained to the device with ack-based delivery: an entry is
  removed only after the relay's write succeeds, so a rejoin that dies
  mid-drain loses nothing, and a sealed envelope whose direct write to a
  present-but-unwritable peer fails is re-queued instead of dropped. The
  re-queued envelope keeps its original `relay_ts`. On desktop, authenticated
  `msg_id` dedupe makes the resulting at-least-once delivery safe; invalid
  frames cannot poison that dedupe state.
- The mailbox is cleared on relay restart. Chunks staged for a transfer are also
  cleared on restart.

### v3 file transfer

- `file_key = HMAC-SHA256(K_peer, "gaur-shared-file-v1:" + transfer_id)`.
- Chunks are encrypted with `file_key` using the same v2 chunk AAD and nonce
  scheme.
- `session_id` is deterministic, unlike v2: the first 16 hex chars of
  `HMAC-SHA256(K_peer, "gaur-session-v3:" + transfer_id)`. Because the same
  file always maps to the same transfer id, a retried send addresses the
  chunks it staged on the previous attempt instead of re-uploading from
  zero. Android and desktop derive it identically.
- Before uploading, the sender asks `GET /chunk/status` which chunk indices
  are already staged and uploads only the rest; on any error it fails open
  to a full upload. The receiver mirrors the v2 resume logic: `.part` and
  `.state` are reused when they match the offer's `file_hash`, and kept for
  resume when a download dies mid-flight (an integrity failure still clears
  them, since that state is poisoned).
- The sender uploads the chunks that are not already staged, then sends a
  sealed `offer` to each target.
- The offer inner JSON contains `sender_id`, `sender_name`, `transfer_id`,
  `session_id`, `file_name`, `file_size`, `chunk_size`, `chunk_count`,
  `file_hash`, `chunk_hashes`, and batch metadata.
- Each recipient downloads the shared ciphertext, verifies the whole-file hash,
  saves the file, and sends a sealed `complete` receipt.
- The sender does not need to be online while the recipient downloads.
- Because the same ciphertext is shared, the relay stores one copy for all
  recipients. Do not call `DELETE /transfer` after the first recipient; let the
  TTL/byte cap evict it.

### CLI

```bash
gaur-share send --all <file|dir>...             # one upload, every online device
gaur-share send --offline <device-id> <file>... # queue for an offline device
gaur-share send --to <id,id> <file>...          # specific device IDs
```

---

## 12. Notification Mirroring

Android's `NotificationListenerService` captures local notifications and sends
sealed `notification` envelopes to every cluster peer. The app's own package is
ignored, which is the loop guard: mirrored notifications are posted by gaurPN,
so they are never re-broadcast.

### Payload

```json
{
  "sender_id": "android-...",
  "sender_name": "Lavander",
  "event": "posted" | "removed",
  "key": "notification-key",
  "package": "com.example",
  "app": "Example",
  "title": "...",
  "text": "...",
  "big_text": "...",
  "subtext": "...",
  "category": "msg",
  "ongoing": false,
  "clearable": true,
  "ts": 1730000000000,
  "icon": "<base64 PNG, max 64 KiB>",
  "actions": [{"i": 0, "t": "Reply", "r": true}]
}
```

- Android receivers render the app icon, title, text, and action buttons. Reply
  actions use a `RemoteInput`; the reply is sealed back to the source device as a
  `notification_action`.
- The source device executes the original `PendingIntent` (with `RemoteInput`
  results for replies).
- The desktop daemon renders the notification with `notify-send`, including the
  icon and action buttons. A chosen action is sealed back to the source; reply
  actions prompt with `zenity` or `kdialog`. Updates to the same Android
  notification reuse a stable `notify-send -r` id, so a chat that rewrites its
  entry replaces the desktop bubble instead of stacking another one.
- `gaur-share notify [-app name] [-package pkg] <device> <title> [body]` sends a
  sealed notification from the desktop to a device. `--all` fans it out. `-app`
  labels the source; `-package` lets the receiver suppress the mirror when that
  app is installed there and already posted its own copy.
- Android requires **Notification access** (Settings → Notifications → Share
  notifications). The desktop daemon uses `notify-send`.
- Group summaries are skipped to avoid duplicate notifications.
- A receiver drops a mirrored notification when the source app already lives
  on it: Android checks whether the package is installed and enabled, and the
  desktop checks whether a matching process is running. Either way the local
  app posts the notification itself, so the mirrored copy would be a duplicate.
  Desktop-originated payloads without a package are always shown; the
  Quickshell forwarder maps ZapFast/WhatsApp/Karere to `com.whatsapp`, Telegram
  to `org.telegram.messenger`, and Signal to `org.thoughtcrime.securesms`, so
  the phone drops the copy when it has the same app. A suppressed Android
  notification answers with `notification_ack` status `suppressed`; that is
  expected, not a delivery failure.
- Desktop clients that ship under another name are matched by an explicit
  alias table because the process name shares nothing with the Android label.
  WhatsApp (`com.whatsapp`, including `com.whatsapp.w4b`) maps to the Linux
  clients ZapFast (`zapfast`) and Karere (`karere`).
- Mail uses the same table. Gmail (`com.google.android.gm`), Outlook
  (`com.microsoft.office.outlook`), Samsung Email
  (`com.samsung.android.email.provider`), AOSP Email (`com.android.email`),
  K-9 Mail (`com.fsck.k9`), Thunderbird (`net.thunderbird.android`), FairEmail
  (`eu.faircode.email`), and Proton Mail (`ch.protonmail.android`) all map to
  the mail windows: geary, thunderbird, betterbird, evolution, kmail, kontact,
  claws-mail, and mailspring. The mailbox can live in any of them, so the match
  is per client, not per account. A phone mail app missing from the table still
  mirrors; add its package to `desktopClientAliases` in
  `desktop-client/notification_filter.go` to extend the list.
- Evolution matches only its own window name. Its source registry, calendar,
  and address book helpers are autostarted by the GNOME calendar, and the
  kernel truncates their `comm` to 15 characters, so a substring match on
  `evolution` would read those daemons as an open mailbox and drop every mail
  mirror on a stock GNOME session.
- Presence is app-level. A notification from a second account that exists only
  on the source device is also skipped on a receiver that has the app
  installed or running.
- The relay sees only that a sealed `notification` envelope exists; the payload
  is encrypted.

### Desktop notifications

Quickshell's `NotificationServer.onNotification` forwards every notification
whose app name does not start with `gaurPN` to:

```bash
gaur-share notify --all <title> <body>
```

The CLI sends a sealed notification to every online device. gaurPN tags its own
and mirrored notifications with app name `gaurPN`, and Quickshell skips that
prefix to prevent a loop. The forwarder is event-driven and serialized through a
single `Process`; it does not poll.

---

## 13. Media Control (MPRIS)

Android's active media session is mirrored to the desktop as a local MPRIS
player. Quickshell's media widget discovers it like any other player.

- Android uses `MediaSessionManager` through the notification listener
  permission. Enable **Settings → Media → Share media controls** and grant
  notification access.
- Sealed `media_state` messages carry session id, app, title, artist, album,
  duration, position, rate, playing state, capabilities, and optional artwork.
- Sealed `media_command` messages carry play, pause, play_pause, next, previous,
  stop, seek, and volume. Commands whose authenticated outer `ts` is more than
  30 seconds old are ignored, so a mailbox replay cannot pause or skip a track
  unexpectedly. The unauthenticated `relay_ts` is not an expiry input.
- The desktop daemon exports one MPRIS player per source device at
  `org.mpris.MediaPlayer2.gaurpn.<device>`.
- Position is sent on state changes only. The MPRIS `Position` property
  interpolates from the last position, rate, and timestamp; there is no polling
  across the tunnel.
- Artwork is sent once per hash, cached under `~/.cache/gaur-share/`, and exposed
  as `mpris:artUrl`.
- Test with `playerctl -l` and `playerctl -p <player> play-pause`.

---

## 14. Requests (Pull Transfers)

Everything else in this document is push. Pull transfers let a device browse
another cluster device's files in its own UI and fetch what it picks.

### Protocol (v3.2.1)

- Sealed kind `browse` (requester → target), inner JSON:
  `{"request_id","requester_id","origin_id"?,"requester_name","target_id","path","ts"}`.
  `path` is `""` for the root listing, otherwise relative segments joined by
  `/` (no leading slash, no `..`, no control characters, ≤1024 UTF-16 units,
  each segment ≤255).
- Sealed kind `browse_listing` (target → requester), inner:
  `{"request_id","path","entries":[{"name","size","modified","dir"}...],"truncated"?,​"error"?,"ts"}`.
  Entries are dirs-first, case-insensitive, capped at 1000 (`truncated` set
  when cut). `error` (mutually exclusive with entries) is one of
  `denied|not_found|rate_limited|unsupported`.
- Sealed kind `fetch` (requester → target), inner:
  `{"request_id","requester_id","origin_id"?,"requester_name","target_id","paths":[...],"expires_ts","grant","ts"}`.
  `paths` is 1–32 relative paths from a prior listing; the grant is the
  existing `"gaur-request-grant-v1"` HMAC. Declines use the sealed
  `request_declined` kind with reasons
  `declined|busy|expired|unsupported|not_allowed|not_found|too_large`.
- The target streams each fetched file as a normal sealed v3 offer carrying
  the echoed `request_id` + `grant`; the requester auto-accepts (CLI pending
  state) or trust-accepts (Android) exactly like the old request flow.

### What the target serves

- **Desktop**: a browse root (flag `-browse-root`, default `$HOME`).
  Dotfiles and symlinks are hidden; paths are resolved (`EvalSymlinks`) and
  containment-checked before listing or fetch; the listing stops reading at
  the entry cap. A legacy `request` kind always declines `unsupported`.
- **Android**: media collections as virtual roots — `Pictures`, `DCIM`,
  `Download`, `Documents`, `Movies`, `Music` — listed via MediaStore
  (`RELATIVE_PATH` prefix grouping, SQL LIMIT, LIKE-escaped). A file's fetch
  path is its `RELATIVE_PATH + DISPLAY_NAME`. When the user grants **All
  files access** (Settings → Transfers → All files access,
  `MANAGE_EXTERNAL_STORAGE`), a seventh root `Storage` appears that serves
  the entire shared-storage volume via the File API — including other apps'
  non-media files — with the same dotfile/symlink/containment rules as the
  desktop. Without it, Android 13+ media-visibility rules limit the media
  collections to what the provider exposes (other apps' non-media files
  stay invisible).

### Authorization — read this

Browse and fetch are **trusted-only capabilities**: the claimed origin
(`origin_id`, falling back to `requester_id`) must be in the target's
trusted list (`gaur-share trust` on the desktop, Settings → Trusted devices
on Android), regardless of the only-trusted toggle. Trust a device once,
then it can browse. Every accepted fetch posts a notification on the target
(peer and file count only — never names). Under the shared-token model the
identity claim is still forgeable by any cluster member (the seal proves
membership, the trust list decides which claims to believe); per-device
identity keys (protocol v4) are the planned hard boundary.

### Availability limits

- Browse: per-origin 2/sec, global 10/sec, at most 2 concurrent listing
  workers per target; excess browses answer `rate_limited` without doing
  filesystem work.
- Fetch: one active fetch per target (busy), one accepted fetch per origin
  per 30 s, ≤32 paths, ≤4 GiB total (both ends enforce), 30-minute send
  bound, and a receive-side cap on the requester.
- Requester UIs: Android gets a full-screen browser (breadcrumb, multi-select,
  download bar); the desktop gets a native GTK/libadwaita window
  (`gaur-browse [target]`, installed from `desktop-client/gaur-browse.py`)
  that follows the system theme, plus the `browse`/`fetch`/`screenshot` CLI
  commands. The old `gaur-share request` command is gone; `screenshot <target>`
  remains the quick action for the newest phone screenshot.

---

## 15. Peer Status Telemetry (battery/charging)

Cluster presence carries encrypted battery and charging state so you can see
whether the phone will survive a transfer before sending one.

- `K_status = HMAC-SHA256(K_peer, "gaur-status-v1")`.
- Payload (manually serialized, byte-identical on all platforms):
  `{"battery":<0-100>,"charging":<true|false>,"ts":<epoch-ms>}`.
- AES-256-GCM with a fresh 12-byte nonce, AAD `"status:v1:" + device_id`
  (binds the blob to its device — blobs cannot be swapped between peers).
- The relay-native frame `{"type":"status","v":1,"status":"<base64(nonce||ct||tag)>"}
  is NOT sealed: the relay stores the opaque blob per peer (rate-limited to
  one frame per device per 2 seconds) and includes it in the peers broadcast
  as an optional `"status"` field. The relay never learns the battery level;
  it validates only length (≤160 chars) and base64 shape.
- Receivers drop blobs whose authenticated `ts` is older than 10 minutes.
- Publishers are event-driven; nothing is polled or timer-driven: Android
  listens to `ACTION_BATTERY_CHANGED` while the relay connection is up; the
  desktop daemon watches UPower's `PropertiesChanged` on the system bus
  (battery-less desktops publish nothing). One wrinkle exists on both
  platforms: a battery that has not changed in 5 minutes (a laptop parked
  at full, plugged in) no longer produces events, while consumers decode
  blobs against the 10-minute window. The fix rides existing events rather
  than adding a timer: whenever a publisher receives a peers broadcast —
  proof the cluster is listening — it re-advertises its unchanged battery
  if the last advertisement is 5 minutes old or older. A quiet cluster
  publishes nothing; a device that joins later sends its own status, whose
  fan-out triggers everyone else's repaint, so its view heals within a
  round trip.
- The desktop daemon decrypts blobs and republishes them in
  `~/.cache/gaur-share/peers.json` as optional `"battery"` and `"charging"`
  fields per peer (schema addition; the file is 0600). Android shows them on
  the cluster device cards.

---

## 16. URL Handling on Text Shares

Shared text that validates as a URL gets an open action:

- Validation (identical on both platforms): trim, ≤2048 UTF-16 units, reject
  control chars/space/`" < > \ ^ \` { | }`, scheme must be `http` or `https`,
  host non-empty. The canonical parsed form is what gets opened — never the
  raw text. No other scheme (`steam:`, `file:`, `javascript:`, custom
  protocol handlers) is ever passed to a launcher, so a malicious peer cannot
  trigger app launches.
- Desktop: the text notification gains an "Open in browser" action running
  `xdg-open <canonical-url>` as a single argv (no shell, at most two
  concurrent action notifications, plain fallback beyond).
- Android: the existing Open action on text-share notifications opens the
  validated canonical URL via `ACTION_VIEW` and is hidden when validation
  fails (Copy still works).

---

## 17. Approval Requests

`gaur-share ask <device> <reason...>` sends a sealed `ask` to one explicitly
trusted device. The phone shows a high-importance notification with **Approve**
and **Deny** actions. The requester keeps its ephemeral `reqdev-…` connection
open and waits for the sealed `ask_response`.

```json
{
  "request_id": "req-<16 hex>",
  "requester_id": "reqdev-<pid>-<hex>",
  "origin_id": "<stable desktop id>",
  "requester_name": "Laptop",
  "target_id": "<phone id>",
  "reason": "Deploy to prod?",
  "expires_ts": 1730000000000,
  "grant": "<v3.2 request grant>",
  "ts": 1730000000000
}
```

```json
{
  "request_id": "req-<16 hex>",
  "responder_id": "<phone id>",
  "decision": "approved" | "denied",
  "reason": "user_denied" | "expired" | "busy" | "not_allowed" | "notifications_blocked",
  "grant": "<echo>",
  "ts": 1730000000000
}
```

- The response is addressed to `requester_id`, not the stable origin. The
  grant is verified against the request id, requester, target, and expiry.
- `origin_id` is the trust-list key. The phone requires that device to be
  explicitly trusted; an untrusted requester gets a `not_allowed` response
  rather than silence.
- The reason is trimmed, limited to 200 characters, and rejected if it
  contains control characters. It is never logged.
- Default lifetime is 120 s (`--timeout`, clamp 5 s–5 min). The notification
  uses `setTimeoutAfter` for its remaining lifetime; the registry also drops
  expired entries lazily. The relay mailbox's 1 h TTL is not a security
  boundary.
- Android keeps one live approval per origin, a 30 s per-origin cooldown, and
  a bounded pending map. A concurrent request is answered `busy`.
- The prompt is `VISIBILITY_PRIVATE` with a generic public version, so the
  reason is hidden until unlock. Approve/Deny are immutable broadcast
  `PendingIntent`s; the receiver never starts an activity.
- The approval is advisory. It authorizes the caller's next action; it is not
  a cryptographic capability bound to a specific command.

Exit codes: `0` approved, `1` denied, `2` usage, `3` timeout, `4`
transport/unsupported/busy, `130` interrupted.

---

## 18. Handoff (Remote Open)

`gaur-share open <device> <url|file|package>` hands one actionable target to
an explicitly trusted device. URLs and package names use a sealed `open`;
files use the existing v3 chunk upload and sealed `offer` with an open
request.

### URL / package

```json
{
  "request_id": "req-<16 hex>",
  "requester_id": "reqdev-<pid>-<hex>",
  "origin_id": "<stable desktop id>",
  "requester_name": "Laptop",
  "target_id": "<phone id>",
  "open_kind": "url" | "package",
  "value": "https://example.com/x" | "com.example.app",
  "expires_ts": 1730000000000,
  "grant": "<grant>",
  "ts": 1730000000000
}
```

```json
{
  "request_id": "req-<16 hex>",
  "responder_id": "<phone id>",
  "status": "opened" | "notification" | "denied" | "unsupported" | "busy" | "failed",
  "reason": "not_allowed" | "expired" | "no_handler" | "invalid",
  "grant": "<echo>",
  "ts": 1730000000000
}
```

- URL values must pass the shared `http`/`https` validator (§16). No other
  scheme reaches an intent.
- Package values must match the Android package grammar and resolve to a
  launch intent; otherwise the result is `unsupported`.
- `ALLOW_REMOTE_OPEN` is on by default for explicitly trusted devices and can
  be disabled in Settings → Transfers.
- Requests are deduped by `request_id` and rate-limited to one per origin per
  2 s. Lifetime is 60 s.

### Files

The file is uploaded once through the v3 chunk path, then a sealed `offer`
adds:

- `open: true`
- `open_request_id: "req-…"`
- `reply_to: "reqdev-…"`
- `mime_type` (extension-derived, parameters stripped)

`sender_id` remains the stable origin so the existing offer trust gate is
unchanged; `reply_to` is a routing hint for the one-shot requester and is
validated as a device id. The target saves the file to `Downloads` exactly as
it does for any other transfer, sends `complete` to `reply_to`, then reports
`open_result` to the same id.

- Files are opened with a `FileProvider` `content://` URI,
  `ACTION_VIEW`, `setDataAndType`, `FLAG_GRANT_READ_URI_PERMISSION`, and
  `ClipData`. `file://` is never used.
- Android 10+ silently blocks background activity starts, and a foreground
  `VpnService` is not an exemption. When the app is not visible the handoff is
  delivered as a high-importance notification whose content intent and
  **Open** action are a system-sent `PendingIntent.getActivity`; that is the
  supported background path. The result status is `notification` and the CLI
  exits `0`.
- Android 15 no longer treats non-visible overlay windows as a launch
  exemption, so the handoff path does not rely on the clipboard overlay or
  `SYSTEM_ALERT_WINDOW`.
- If no viewer is installed, the notification still offers Open/Share; the
  open result is `notification` rather than a silent no-op.
- APKs are ordinary files. The system installer always requires user
  confirmation; gaurPN never auto-installs.
- Directories and multi-file batches are rejected by `open`; use `send`.
- This also fixes the v3 `send --to/--all -open` path: its `open` bit was
  previously ignored by Android, and MIME types are now carried in the offer.
  The legacy v2 `send -open` path uses the same background-safe display.

Exit codes: `0` opened or tap-to-open notification, `1` denied, `2` usage,
`3` timeout, `4` transport/unsupported/failure, `130` interrupted.

---

## 19. Camera Streaming

`gaur-share cam [--loopback /dev/videoN] [--player <cmd>] <device>` asks a trusted
Android phone for a live view of its camera and shows it on the desktop. The
phone answers from a notification; the stream is end-to-end encrypted HEVC and
the relay sees only the session id and ciphertext. Teardown is event-driven on
every side: the viewer closes, the receiver GET ends, the relay closes the
sender's pipe, and the phone stops the camera. Link-state loss and I/O deadlines bound dead paths
without polling the viewer. The desktop also sends a best-effort sealed stop
on every exit, including player exit and transport errors.

### Request and consent

- The request rides the existing sealed `request` envelope with `kind`
  `"camera"` and a 120 s accept window. The grant is the v3.2 request grant.
- The target serves only explicitly trusted devices (the same rule as browse,
  fetch, ask, and open, independent of the only-trusted toggle), the setting
  **Settings → Camera → Allow camera requests** must be on, and the CAMERA
  runtime permission granted. Otherwise the answer is `not_allowed`.
- The phone shows a high-importance Accept/Decline notification that expires
  with the request. Accept starts a foreground service of type `camera`
  (the notification action tap is the Android 14+ user-interaction exemption
  for camera FGS start). **Auto-accept from trusted devices** is a separate
  opt-in.
- A blank token or rejected foreground-service start releases the request slot
  before the decline returns, so one failed start cannot leave later camera,
  fetch, or screenshot requests `busy`.
- One live session per phone: the single request slot is held from accept
  until the stream service releases it. A second request answers `busy`.
  A per-origin 2 s cooldown applies.
- A target that does not know the `camera` kind answers `unsupported` instead
  of dropping the envelope, so new requesters never hang against old targets.
  This decline applies to every unknown request kind, not only camera.

### Session keys

Both sides derive the session deterministically from the request id:

- `session_id = hex(HMAC-SHA256(K_peer, "gaur-cam-session-v1:" + request_id))`
  (64 lowercase hex chars; also the `/pipe` transfer id).
- `K_cam = HMAC-SHA256(K_peer, "gaur-camera-v1:" + session_id)`.

### Transport

The stream rides the existing `/pipe` endpoint; nothing new is staged, stored,
or logged. The phone POSTs a chunked body as `role=sender` with `&flush=1`
(`/pipe?transfer_id=<session_id>&role=sender&flush=1`); the desktop GETs as
`role=receiver&flush=1`. Either dial order therefore creates the 64 KiB live
buffer instead of the 2 MiB file buffer, and the receiver also flushes after
every write instead of using the 100 ms throttle (file receivers are
unaffected). The receiver re-dials on the relay's 60 s rendezvous timeout until
the request expires. A stream that moves no bytes for 5 minutes is swept with
the other idle pipes.

### Frame format

```
[4-byte big-endian L][12-byte nonce][L-28 ciphertext][16-byte GCM tag]
```

- AES-256-GCM with `K_cam`, a fresh nonce per frame.
- AAD: `cam:v1:<session_id>:<frame_index>` — the index is the count of frames
  sent so far (equal to the count received), starting at 0.
- Frame 0 is the HEVC parameter sets (VPS/SPS/PPS, Annex-B); frames 1+ are
  encoder output buffers (Annex-B). `L` above 8 MiB aborts the stream.
- The phone keeps at most two predictive frames in flight. Congestion drops
  only while waiting for a sync frame, and that sync frame displaces stale
  queued frames instead of being dropped, so HEVC reference chains recover
  instead of smearing. Codec configuration travels separately before the next
  access unit.

### Live controls

The desktop sends sealed `cam_control` envelopes over its WebSocket:
`{"request_id","session_id","action","on"?,"tier"?,"ts"}` with `action`
`torch` (on/off), `lens` (front/back), `tier` (switch quality; the encoder
restarts, so a brief hitch is expected), or `stop`. The phone applies a
control only when both ids match the live session. Keys while streaming:
`t` torch, `f` flip lens, `1/2/3` tier, `q` stop.

Camera clock sync and latency feedback are enabled by default. The request
carries `"clock_sync": true`. Use `gaur-share -clock-sync=false cam <device>`
or `"clock_sync": false` in `~/.config/gaur-share/config.json` to opt out;
without it, Android emits the original frames with no timestamp SEI and the
desktop keeps the original control ordering. Screen requests never opt in.

- **Ping/pong.** `ping` carries `requester_id` and the desktop send time in
  `ts`. `pong` carries `requester_id`, `echo_ts` (the ping send time),
  `received_ts` (phone receive time), and `ts` (phone reply time). The phone
  answers only for the active camera lease, derived session, and exact
  ephemeral requester. The desktop checks all of those values plus the echoed
  ping timestamp before accepting a reply.
- **Clock calculation.** For desktop send `t0`, phone receive `t1`, phone
  reply `t2`, and desktop receive `t3`, offset is
  `((t1-t0)+(t2-t3))/2` and RTT is `(t3-t0)-(t2-t1)`. The desktop waits at
  most 750 ms after streaming headers arrive. If sync fails, video starts
  normally but absolute encode/capture metrics and latency reports stay off.
- **Timestamp SEI.** Version 2 adds monotonic encode time to the version 1
  capture/encode wall-clock fields. Capture validity is checked in camera
  uptime, then presentation and encode timestamps are normalized into elapsed
  realtime so sleep and NTP wall-clock adjustments do not distort deltas.
  Version 1 remains readable. The SEI is inside the existing encrypted frame;
  the relay still sees ciphertext only.
- **Latency report.** `latency` carries `delay_ms` and `rtt_ms`. With sync
  enabled, a current corrected encode delay of 400 ms or more is reported
  immediately, bounded to one report every 500 ms; the median of the last 30
  delays is still reported every 2 s for sustained congestion. Both use a
  bounded writer goroutine. At 400 ms the phone requests a fresh IDR, at most
  once per second and independently of bitrate steps. At 600 ms it steps
  bitrate down 20%, and at 1.5 s it halves bitrate, always respecting the
  adaptive floor. At 250 ms or below it can step up only after 6 s of
  sustained low delay. Fresh reports own recovery. If reports stop for 6 s,
  the original clean-write recovery resumes so a control failure cannot leave
  bitrate stuck low.
- **Backlog catch-up.** A synchronized frame at or above 400 ms is not sent to
  the player. The desktop drops predictive frames only while waiting for a
  fresh IDR; a stale IDR or CRA does not resume playback, and the latest CSD is
  replayed before the resuming IDR when required. This avoids both arbitrary
  reference-frame corruption and displaying an entire queued second of old
  video. Without clock sync, the original every-frame delivery is unchanged.

### Phone-side view and controls

The phone is not blind while it streams. An eye indicator on the cluster
devices card names the viewer while the camera is live (or names a pending
request) and opens the **camera preview** screen: a live `PreviewView` of
what is being sent, plus accept/decline for a pending request and local
controls — tier (1080p/720p/360p), frame rate (30/60 fps), aspect
(Fill/Fit), lens, torch, rotation (0/90/180/270), and Stop. Both camera notifications deep-link to
this screen. An incoming request can therefore be answered from the app
instead of the notification shade. Controls the phone applies locally (fps,
rotation) never touch the wire; the desktop's tier/torch/lens/stop arrive
as `cam_control` and land in the same code path.

### Rotation and latency

- **Rotation is baked on the phone.** A GL stage (EGL, external texture)
  sits between CameraX and the encoder: the default orientation is
  computed from the bound sensor and the display for an upright image,
  the user can cycle quarter turns from the preview screen, and the
  encoder runs at swapped dimensions at 90/270 (portrait streams are
  1080x1920). The wire format is unchanged.
- **Aspect is never stretched.** The camera's buffer shape (a 4:3 sensor
  does not care what the tier asked for) is mapped into the encoder
  frame by FILL (center-crop, the default) or FIT (letterbox bars) —
  both switchable from the preview screen, both proportion-true.
- **Frame rate:** 30 fps by default; 60 fps doubles the encoder bitrate
  and pins the capture AE range. Fps is phone-local (no wire change).
- **Adaptive bitrate.** A fixed rate pushed into a link that cannot carry
  it does not degrade the picture, it queues — every buffer along the
  path fills and the viewer watches seconds-old scenes. One congestion
  episode steps the encoder down 20%, or by half at 1.5 s and above, with an
  absolute 250 kbps floor. The tier target is the recovery ceiling, not a
  congestion floor that could exceed the measured link forever. Without latency
  feedback, thirty clean writes step it back up 25%. With feedback, upward
  steps require 6 s of sustained low delay, preventing immediate down/up
  oscillation; the original recovery resumes after 6 s without reports. Tier,
  fps, and rotation restarts start at the lower of the previous constrained
  bitrate and the new target instead of bursting back to the tier maximum.
  Sync requests are spaced one second apart to avoid an IDR storm. The relay's
  low-latency pipes enforce a strict 64 KiB bound, so backpressure reaches the
  encoder before seconds of video accumulate. In the final Balanced→High device
  run, the restart preserved 3.5 Mbps rather than resetting to 8 Mbps, and the
  phone reported 92–99 ms delay while bitrate recovered to 8 Mbps.
- **Capture latency:** the encoder is configured for low latency
  (`KEY_LATENCY=1` on Android 11+, `KEY_PRIORITY=0` for realtime
  scheduling), no B-frames, CBR, 1 s keyframes; the capture AE range is
  pinned to the frame rate (with a log-once unpinned fallback); and the
  relay connections set `TCP_NODELAY`. A 1 s cadence rather than 2 s
  halves the smear after a loss, because a dropped frame corrupts the
  picture until the next IDR. The desktop player runs mpv `--untimed`
  with zero analyze/probe budgets, a 64 KiB demuxer window, and no read
  behind so frames render on arrival, and it keeps at most two frames
  between the socket and the player.
- **Dead-path detection and reconnect:** the desktop bounds each dial at 65 s
  with a retriable rendezvous error, then arms a 20 s rolling idle deadline only
  after streaming headers arrive. The phone watches control-link state and
  keeps a 130 s write backstop beyond the 120 s accept window, so a slow manual
  accept still works. Transport resets and mid-frame truncation trigger at most
  three fresh-request retries within five minutes of the first failure, with 1 s
  transport backoff and 2 s busy backoff. A transport-failed attempt receives
  its own Stop before the retry so the old phone capture cannot leak its lease.
  Every retry mints a new request id,
  expiry, grant, session id and frame key, restarts at CSD/frame zero with a
  fresh player and clock/latency state, and re-opens a dead WebSocket with one
  reader. Clean EOF, local or authenticated remote Stop, non-busy declines,
  expiry, and frame authentication/format errors are never retried. During
  active playback, a single-shot chain of session-bound control pings distinguishes
  a static encoder from a dead path: only a matching authenticated pong re-arms
  the 20 s deadline. The chain is cancelled and joined on teardown, and no
  encoded picture is reused as a keepalive. Desktop read-ahead is capped at
  32 KiB before decryption.
- **Latency metrics:** arrival gaps and player handoff are always available.
  Absolute encode-to-arrival and capture-to-arrival percentiles require both
  timestamp SEI and successful ping/pong sync; unsynchronized samples are not
  printed as absolute latency. The first corrected wall-clock sample is the
  baseline and later monotonic deltas reject wall-clock steps. Received-frame
  and emitted-frame encode percentiles are printed separately, so dropped
  backlog cannot be mistaken for video that reached the player. Emitted arrival
  gaps and stalls are also printed separately to expose freezes between frames
  that did reach the player. These values
  still include player and network effects, so use an on-screen clock for a
  final glass-to-glass audit. Local OCR clock validation measured Balanced at
  1104.5 ms from input end (1401.5 ms from timestamp start) and High at 1488.5
  ms (1770.5 ms), with visually confirmed frames and a roughly 1.44 s
  phone-ahead clock offset. Those measurements predate the final congestion
  fix; the synchronized 92–99 ms reports above are a separate phone-side
  metric, not a replacement for glass-to-glass measurement.
- **Stop boundary:** a local `q` marks intentional teardown. If the phone closes
  between records, the desktop discards only the incomplete final record and
  exits 0. The same truncation without a local stop remains a transport error
  (exit 4), so network loss is not hidden.
- **Live video has its own socket.** The camera POST runs on a separate
  OkHttp client from the chunk transport. Sharing one pool multiplexed a
  camera pipe and a multi-gigabyte upload onto a single TCP flow to the
  relay, so one retransmit on the upload stalled every camera frame
  behind it.

### Quality tiers

| Tier | Resolution | FPS | Bitrate | Bits/pixel |
| --- | --- | --- | --- | --- |
| `high` | 1920x1080 | 30 | 8 Mbps | 0.129 |
| `balanced` (default) | 1280x720 | 30 | 3.5 Mbps | 0.127 |
| `low` | 640x360 | 30 | 500 kbps | 0.072 |

The default tier and lens are phone settings (**Settings → Camera**); the
desktop can switch the tier live. Balanced is the default to bound encoder,
decoder, and uplink load; high remains optional for strong links. Latency
scales with the link and player, so measure it with an on-screen clock rather
than assuming a fixed glass-to-glass number. Audio and recording are future
work. Live screen sharing in both directions is specified below.

### Desktop viewer

- Default: `mpv --no-cache --profile=low-latency --untimed
  --demuxer-lavf-format=hevc --demuxer-lavf-analyzeduration=0
  --demuxer-lavf-probesize=4096 --demuxer-max-bytes=64KiB
  --demuxer-max-back-bytes=0 --hwdec=auto -` reading HEVC from stdin.
- `--player <cmd>` runs your own command with the stream on stdin; a bare
  command name gets `-` appended, an override that already names `-` is used
  verbatim.
- `--loopback /dev/videoN` writes through
  `ffmpeg -analyzeduration 0 -probesize 4096 -f hevc -i -` with
  `-flush_packets 1` before the `v4l2` output, for use as a system webcam
  (requires the `v4l2loopback` module). `AVFMT_FLAG_NOBUFFER` is deliberately
  not used: on raw HEVC it discards probe packets and parameter sets, starting
  the decoder mid-GOP. A clean x265 fixture produced 8 reference errors with
  the old flags and 0 without them. Actual `/dev/video2` loopback output was
  validated with a paced 1280x720 HEVC fixture: all 60 captured frames were
  byte-identical to direct decoding, SHA-256
  `9216f066d09033d741d934e4bcee6e843837008b0d834ce914d8fe8161a57625`.
  A separate accepted real-camera session wrote 30 visually checked 720x1280
  YU12 frames to `/dev/video2`, with 27 unique frame hashes.
- Exit codes mirror `ask`: `0` clean end, `1` declined, `2` usage, `3` expired
  without accept, `4` transport/player failure, `130` interrupted.

### Live screen sharing in both directions

Screen video uses the same sealed request, encrypted `/pipe`, and teardown
model as camera, but has independent crypto domains and consent. The relay is
unchanged: it still binds loopback only, sees a session id and ciphertext, and
stores no screen content.

#### Phone screen -> desktop

`gaur-share screen [--loopback /dev/videoN] [--player <cmd>] <device>` asks a
trusted phone for its screen. The phone requires **Settings → Camera → Allow
screen sharing**, explicit trust, a valid request grant, and the system
MediaProjection consent for that session. The request notification and in-app
card use **Review** to open that system dialog directly, with **Decline** still
available; there is no second app-level Accept. Capture starts only after
`createVirtualDisplay` succeeds, in a `mediaProjection` foreground service.
The image uses FIT rather than crop. The phone does not re-offer encoded
pictures on a timer: repeating an access unit would duplicate its HEVC POC and
corrupt the reference chain. Natural encoder output carries pictures, while
authenticated non-picture ping/pong controls keep a static session alive; only
a matching pong re-arms the desktop's rolling idle deadline.

The desktop uses the same player, quality controls, rendezvous retries, and
best-effort stop as `cam`. Torch and lens keys are disabled for screen.

#### Desktop screen -> phone

On Android, the desktop peer's **Desktop** page has **Watch live screen** beside
**Take a screenshot**. It sends a sealed `request` with inner `kind` `"screen"`,
a 120 s expiry, and the normal v3.2 grant. The desktop daemon requires the
phone's stable id in its explicit trust list and, by default, shows a one-shot
Zenity Allow/Decline question. Trust, expiry, and the grant are checked again
after consent. One registry serializes pending and active captures; a stop
received before its request is remembered briefly so goroutine ordering cannot
leave a prompt behind.

The explicit local setting `"allow_promptless_screen": true` (or
`-allow-promptless-screen`) skips only that Zenity question for trusted
requests. It defaults to `false`, is not inferred from cluster membership, and
still revalidates trust, expiry, and the grant before capture. Start and stop
notifications remain enabled. This is a per-machine security opt-in, not a
protocol change and not a way to bypass Android consent.

After Allow (or the explicit promptless opt-in), the desktop runs `grim -t ppm -` at 5 fps into ffmpeg/libx265
(`ultrafast`, `zerolatency`, 720p, one IDR per second). Scaling preserves the
source aspect ratio and pads to 1280x720. An Annex-B reader keeps fragmented
start codes intact and groups parameter sets and access units before sealing;
frame 0 is VPS/SPS/PPS CSD and later frames are decoder-ready access units.
The desktop POSTs as `role=sender&flush=1`.

The phone activity GETs `role=receiver&flush=1` on the dedicated live client,
re-dialing the relay's 60 s rendezvous response until the request expires. It
authenticates every sequential record before decoding, configures MediaCodec
with frame 0 as HEVC `csd-0`, and renders into a landscape TextureView with
aspect-preserving letterboxing and presentation-interval pacing. Rendered
frames are spaced by one frame interval; only display of output over one
second late is skipped, after decode, so references remain valid. The viewer
is marked `FLAG_SECURE`: it stays visible locally but is excluded from an
outgoing phone MediaProjection capture, preventing a mirrored capture loop and
keeping remote desktop content out of the reverse stream. A temporary surface
loss no longer finishes the activity: pre-stream loss retries the same pending
request, while mid-stream loss cancels the old call, decoder, and peer request
and issues a fresh request when the next surface arrives. The resume target is
preserved, busy retries are capped at three single-shot timers, and a new
encoded stream is never spliced into the old decoder. Fresh results and retry
timers carry a generation gate so superseded work cannot replace a newer
session. Policy reduction and actions share a dispatch lock, fresh results
recheck their generation after acquiring it, and declines carry a request id.
Codec calls and release are serialized, receiver and surface
generations reject stale work, and receiver-finally cleanup is owner-scoped so
an old coroutine cannot release a replacement decoder. `ScreenViewerActivityLifecycleTest`
removes and re-adds the real TextureView three times during live decoding and
verifies a fresh request id and decoder owner each time, then verifies final
release. The two on-device tests passed together in 8.506 s with zero abandoned
buffers and zero HEVC reference errors. MediaTek slot warnings also occur during
an ordinary Stop control, so they are not treated as proof of a surface race.
Explicit Stop/onDestroy is terminal. Closing the viewer cancels the GET and sends a
best-effort stop; a decline or link loss also terminates the activity instead
of leaving a decoder or pipe claimant behind.

#### Direct-start platform limits

Android 14+ requires fresh user consent for every MediaProjection capture
session, defined as one `createVirtualDisplay()` call. A normal third-party app
cannot direct-start a new session with a settings flag, cached token, or
AccessibilityService. Accessibility screenshots are rate-limited still images,
not a continuous video source, and accessibility policy does not permit using
that API to bypass privacy controls. The Review flow therefore removes only
the redundant app approval; the system dialog remains intentional.

Hyprland does not require the portal for this client's direct `grim` capture
path. Promptless mode is available only through the explicit desktop opt-in
above; the repository default remains per-session confirmation.

#### Screen session keys and controls

Both directions derive independent values from the request id:

- `session_id = hex(HMAC-SHA256(K_peer, "gaur-screen-session-v1:" + request_id))`.
- `K_screen = HMAC-SHA256(K_peer, "gaur-screen-v1:" + session_id)`.
- Frame AAD is `screen:v1:<session_id>:<frame_index>`, with the same
  `[4-byte BE L][12-byte nonce][ciphertext + 16-byte GCM tag]` record and 8 MiB
  cap as camera. Camera AAD cannot open a screen record.

Controls use sealed `screen_control` envelopes with
`{"request_id","session_id","action","on"?,"tier"?,"ts"}`. The phone accepts
them only for its screen-kind lease and derived session. The desktop-source
handler honors `stop` and session-bound `ping`/`pong`, matched against its
active request and session; it has no torch/lens and one fixed capture profile.

The two directions use independent request ids, session keys, pipes, and
playback/capture state, so simultaneous duplex sharing is supported. Android's
single inbound capture slot and the desktop's single capture registry still
prevent a second capture in the same direction. Independent device Stop checks
confirmed that stopping B left A running, and stopping A left a restarted B
running; A also completed 14,109 frames over 964.6 s before its own Stop.

### Screenshots in both directions

`gaur-share screenshot <device>` asks a phone for its latest capture. The
desktop now serves the mirror: a trusted device can ask it for a screenshot.

- **Wire.** The same sealed `request` envelope, `kind` `"screenshot"`, addressed
  by `requester_id` like browse and fetch. It is dispatched before the generic
  `sender_id` gate and gated on explicit trust inside the handler, the same
  boundary browse, fetch and command use. A screenshot is the whole screen, so
  a weaker gate would be wrong.
- **Capture.** The first tool present in `PATH` wins, in this order: `grim`
  (Wayland), `import` (X11, ImageMagick), `gnome-screenshot`, `spectacle`,
  `scrot`. The result must carry the PNG signature and fit under 32 MiB, or the
  request is declined `unsupported`. A capture tool that hangs on an
  interactive prompt is killed after 8 s.
- **Reply.** An ordinary sealed file offer named `screenshot-<timestamp>.png`,
  so the picture inherits the end-to-end encryption, the chunked resume and the
  offline mailbox from every other transfer. The relay never sees an image.
- **Limits.** One capture per device per 2 s (`busy` past that), one reply per
  request id, and the size, backend and requester go to the log while the image
  never does.
- **On the phone.** The per-desktop screen offers **Take a screenshot** above
  the command list. The picture arrives as a normal incoming file.


### Checking a machine (`gaur-share doctor`)

Every failure in the desktop client is quiet by design: a token file with loose
permissions still works, a missing capture tool only matters the first time
somebody asks for a screenshot, and an allowlist typo reads as "no commands
configured". `gaur-share doctor` walks the same code paths the features use and
prints one line per check:

- device id and name
- the cluster token's path, byte size and mode (never its value), failing when
  it is missing or empty and warning when it is group- or world-readable
- the relay route, and an authenticated `/mailbox` call that proves the route,
  the link and the token at once
- the screen-capture backend it would use, without taking a picture
- the command allowlist and the names it holds
- whether a daemon currently holds the lock (a non-blocking probe; it never
  waits, unlike the daemon's own takeover path)

Exit code is non-zero when any check fails. `doctor` runs in a few seconds and
sends nothing but the mailbox query.

### The local web UI

`gaur-share ui` serves one page on `127.0.0.1:9877` with `/api/peers`,
`/api/browse` and `/api/fetch` behind it, and it is what Quickshell's Request
button opens. Verified: `/` returns the app shell (12 KB), `/api/peers` returns
live JSON.

An unknown `/api/` path answers **404 with a JSON body**, not the HTML shell.
Serving the page with a 200 handed a script a screenful of HTML where it
expected JSON, so a typo surfaced as a parse error far from its cause.

---

## 20. Remote Commands (desktop)

A trusted phone can ask a desktop to run one of a fixed set of programs. The
phone never names a shell command: it asks for the desktop's allowlist, then
asks for one entry by name. Nothing is interpolated and no request can name a
program the config does not already name.

### The allowlist

`~/.config/gaur-share/commands.json`, mode `600`:

```json
{
  "commands": [
    {"name": "lock", "description": "Lock the screen", "argv": ["loginctl", "lock"]},
    {"name": "mute", "description": "Mute the output", "argv": ["pactl", "set-sink-mute", "@DEFAULT_SINK@", "1"]}
  ]
}
```

- `name` matches `^[a-z0-9][a-z0-9._-]{0,31}$`. Up to 64 entries.
- `argv` is exec'd directly, never through a shell, so quotes, `$(...)`, and
  pipes in an argument are literal text.
- `timeout_s` defaults to 10 and is capped at 120. On expiry the whole process
  group is killed, so a script's children do not outlive the request.
- `allow_args` is off by default. When set, the caller may append up to 8
  arguments of at most 512 bytes each, and they arrive as separate `argv`
  entries.
- `gaur-share commands` lists the file; `gaur-share commands --check` validates
  it and exits non-zero on any problem.

### Hyprlock unlock (opt-in)

Hyprland 0.57.2 with Hyprlock and `wtype` can unlock through the same trusted
command path. Configure the credential once from an interactive terminal:

```bash
gaur-share unlock-secret set       # prompts twice with echo disabled
gaur-share unlock-secret clear     # removes the credential and its key
```

Then add this entry to `commands.json`, replacing `/home/you` with the actual
home directory. The path is exec'd directly, so `~` is not expanded. Restart
the daemon after editing the allowlist or replacing the binary.

```json
{
  "name": "unlock",
  "description": "Unlock Hyprlock with the stored desktop password",
  "argv": ["/home/you/.local/bin/gaur-share", "unlock-local"],
  "timeout_s": 40
}
```

`unlock-secret set` keeps the plaintext password in memory only. It writes
`~/.config/gaur-share/unlock.env.enc`, containing a versioned AES-256-GCM
envelope with a fresh random nonce, and `~/.config/gaur-share/unlock.key`, a
separate random 32-byte key. Both files are mode `600`, the directory is
tightened to `700`, and password changes reuse the existing key with a fresh
nonce. Home resolution must produce an absolute path; there is no
current-directory fallback. Reads reject symlinks, oversized files, changed
file identities, and group/other permissions. An empty
`unlock.credential.lock` serializes setup, decryption, and clearing so
concurrent operations cannot pair mismatched files.

Passwords must be 1–1024 bytes of printable UTF-8; control characters are
rejected so `wtype` cannot interpret them as Return, Tab, Escape, or another
key. The daemon needs a UTF-8 locale for non-ASCII passwords. Production uses
only `/usr/bin/hyprctl`, `/usr/bin/wtype`, and `/usr/bin/hyprlock`; every file
and parent directory must be root-owned and not group/world writable. Inherited
`PATH` cannot substitute another executable.

The allowlisted helper performs no decryption at daemon startup. On each
request it:

1. Requires absolute-path `hyprctl -j locked` to report an explicit `true` and
   finds exactly one Hyprlock process with the same UID, `/usr/bin/hyprlock`
   executable, and `HYPRLAND_INSTANCE_SIGNATURE`. An unlocked desktop,
   ambiguous process, or another locker fails closed before the key or
   ciphertext is read.
2. Reads and decrypts the credential under the credential lock, then checks
   the lock state and process identity again.
3. Runs one absolute-path `wtype -d 12 - -k Return` process. The password is
   stdin only; it never appears in argv, the environment, logs, or relay
   payloads. Return shares that virtual-keyboard session. Hyprlock's
   unauthenticated `SIGUSR1` unlock is deliberately unused.
4. Checks lock state every 20 ms during input, allows 25 ms to reap a clean
   exit, and kills the input process group on a transition or monitoring error.
   Linux `Pdeathsig` also kills input if the helper itself is terminated. An
   independent unlock can still race the next keystroke, so partial input is
   possible; the returned error says so explicitly. Do not unlock locally while
   a remote attempt is running.
5. Holds an inter-process attempt lock, records a persistent 30-second cooldown
   before sending input, and bounds the attempt to 30 seconds. It reports
   success only after Hyprland reports the session unlocked. A wrong password
   or missing virtual-keyboard support returns a failed command.

This is encrypted-at-rest storage, not protection from a compromised user
account. Anyone who reads both local files, or runs code as the same user while
the session is unlocked, can recover or use the credential. The existing
trusted-device, replay, rate-limit, and sealed-reply checks are therefore the
remote authorization boundary. Repeated wrong passwords still count toward
`pam_faillock`; the cooldown prevents rapid retry storms but does not make a
wrong credential safe to retry. No wire-format change is introduced.

### Protocol

One sealed kind, `command`, with an `op` field. It is addressed by
`requester_id` like browse and fetch, so it is dispatched before the generic
`sender_id` gate and carries its own trust check.

| Field | Meaning |
| --- | --- |
| `request_id` | `req-` plus 16 lowercase hex, the reply key |
| `requester_id` | the replying device, also the trust id unless `origin_id` is set |
| `origin_id` | the device the user was actually driving, when this phone relays |
| `requester_name` | display only |
| `target_id` | must be the desktop's own id |
| `op` | `list` or `run` |
| `name` | required for `run` |
| `args` | optional, only honoured when the entry sets `allow_args` |
| `ts` | request time |

The reply is sealed kind `command_result` with `request_id`, `op`, `status`,
`ts`, and then either `commands` (for `list`) or `name`, `exit_code`, `output`,
`error` (for `run`). `status` is one of `ok`, `denied`, `unknown`,
`unsupported`, `rate_limited`, `timeout`, `failed`.

Real stdout/stderr is preserved. When a successful, failed, or timed-out
command is silent, the desktop returns an explicit verdict such as `lock
completed successfully (exit 0).` instead of an empty output field. The phone
has the same fallback for older desktops. Catalog requests time out after 15
seconds; run requests allow 125 seconds, covering the desktop's 120-second
maximum plus reply time. A missing run reply produces a dismissible warning
that the desktop may still have executed the command, rather than clearing the
result silently.

### Limits and what is refused

- Only a trusted device may ask, regardless of the only-trusted toggle, the
  same rule as browse, fetch, ask, and open.
- A duplicate `request_id` is dropped; the first delivery is already being
  served.
- One run per device per 2 s, and at most 2 concurrent runs cluster-wide, so a
  flood cannot fork-bomb the host.
- Output is capped at 8 KiB and keeps the tail, because the end of a script's
  output is where the verdict is. Output is **never** written to the desktop
  log: a script that prints a token must not put it in a journal. The log line
  carries the name, the requester, the status, and the exit code only.
- A listing reply carries names and descriptions, never `argv`: arguments can
  contain paths the caller has no business knowing.
- Exit codes: the work is done by the desktop, so the CLI reports the script's
  own code in `exit_code`, not a client error.
