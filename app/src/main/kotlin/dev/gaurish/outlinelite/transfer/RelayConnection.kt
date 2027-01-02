package dev.gaurish.outlinelite.transfer

import android.content.Context
import android.net.Uri
import android.os.SystemClock
import android.util.Log
import dev.gaurish.outlinelite.data.KeyRepository
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import java.net.InetAddress
import java.net.Socket
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import javax.net.SocketFactory

/**
 * The OkHttp WebSocket session to the in-tunnel relay: the shared client,
 * the live socket, the single-flight connect guard, and reconnect
 * scheduling. Protocol handling stays in [RelayManager], which installs a
 * [Listener] and drives the connection through [connect], [send], and
 * [close].
 */
internal object RelayConnection {

    private const val TAG = "RelayManager"

    /**
     * WebSocket ping cadence. OkHttp fails the socket when a pong does not
     * arrive within one interval, so a dead path is discovered in roughly
     * twice this figure and the reconnect path takes over from there.
     * Fifteen seconds is the shortest interval that does not turn an idle
     * link into a wakeup source worth measuring.
     */
    private const val PING_INTERVAL_MS = 15_000L

    /** Cadence of the convergence check; see [startSupervisor]. */
    private const val SUPERVISOR_INTERVAL_MS = 15_000L

    /**
     * How long a socket may sit between `newWebSocket` and its terminal
     * callback before the supervisor treats it as abandoned. The connect
     * timeout is 15 s, so anything past this is not a slow handshake.
     */
    private const val HANDSHAKE_GRACE_MS = 20_000L

    /** Per-read and per-write bound on a chunk request. */
    private const val CHUNK_IO_TIMEOUT_SECONDS = 30L

    /** Whole-call bound on a chunk request, so a slow drip still fails. */
    private const val CHUNK_CALL_TIMEOUT_SECONDS = 60L

    /**
     * Callbacks the facade installs. [context] is the one the connect was
     * started with; [relayToken] and [peerCryptoKey] are the subkeys
     * derived for this session.
     */
    internal interface Listener {
        fun onConnecting(context: Context)
        fun onOpen(context: Context, socket: WebSocket, relayToken: String, peerCryptoKey: ByteArray)
        fun onMessage(context: Context, relayToken: String, peerCryptoKey: ByteArray, text: String)
        fun onClosed(context: Context, code: Int)
        fun onFailure(context: Context, httpCode: Int?)
    }

    /**
     * Chunk traffic: one 1 MiB record uploaded or downloaded per call.
     *
     * These are short calls, so unlike the control socket and the camera pipe
     * they get bounded timeouts. `client` above has readTimeout 0, which is
     * infinite: a relay that accepted the connection and then went quiet would
     * hang the transfer with no error at all, and the retry loop around the
     * call would never run because the call never returns. That is the same
     * shape as the desktop's read deadline that nothing refreshed — a timeout
     * that was assumed to exist.
     */
    val chunkClient = OkHttpClient.Builder()
        .socketFactory(NoDelaySocketFactory())
        .connectTimeout(15, TimeUnit.SECONDS)
        .readTimeout(CHUNK_IO_TIMEOUT_SECONDS, TimeUnit.SECONDS)
        .writeTimeout(CHUNK_IO_TIMEOUT_SECONDS, TimeUnit.SECONDS)
        // The whole call, not each read: a relay that drips one byte per read
        // forever must still fail.
        .callTimeout(CHUNK_CALL_TIMEOUT_SECONDS, TimeUnit.SECONDS)
        .pingInterval(0, TimeUnit.MILLISECONDS)
        .build()

    /**
     * The control socket's own client, and the only place a liveness ping is
     * enabled.
     *
     * The relay pings its peers, which proves the phone can still reach the
     * relay. It does not prove the reverse. When a flow dies silently (cell
     * to Wi-Fi handover, carrier NAT rebind, the tunnel torn down under a
     * live socket) the server's FIN is written into a path that no longer
     * exists, so neither end's close notification arrives. The socket object
     * stays valid, [send] keeps buffering, and the peer plane paints itself
     * online while nothing moves. A client-side ping is the only probe whose
     * failure this end can observe, so a missed pong turns the zombie into an
     * `onFailure`, which the reconnect path already handles.
     *
     * A private client keeps that ping off the chunk transport and every
     * other long-lived request.
     */
    val socketClient = OkHttpClient.Builder()
        .socketFactory(NoDelaySocketFactory())
        .connectTimeout(15, TimeUnit.SECONDS)
        .readTimeout(0, TimeUnit.MILLISECONDS)
        .writeTimeout(0, TimeUnit.MILLISECONDS)
        .pingInterval(PING_INTERVAL_MS, TimeUnit.MILLISECONDS)
        .build()

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    @Volatile
    private var ws: WebSocket? = null

    /** Single-flight guard so two rapid connects cannot open two sockets. */
    private val connecting = AtomicBoolean(false)

    /**
     * The socket of the dial that currently owns [connecting]. A dial's
     * terminal callbacks release the slot only for their own socket, so a
     * stale callback can never free a slot a newer dial still holds.
     */
    @Volatile
    private var dialing: WebSocket? = null

    /**
     * True only between `onOpen` and the next close or failure. [connect]
     * reads it so a socket that never opened, or one that died without
     * delivering its close callback, cannot hold the slot hostage.
     */
    @Volatile
    private var healthy = false

    /**
     * Uptime millis until which an in-flight handshake is still expected to
     * resolve, or 0 when none is running. [connecting] releases the
     * single-flight guard as soon as the socket object exists, which is long
     * before the HTTP upgrade completes, so this is the flag that stops the
     * supervisor from starting a second socket underneath the first.
     */
    @Volatile
    private var handshakeDeadline = 0L

    /**
     * Runs only while a link is wanted and guarantees the link is either open
     * or about to be attempted.
     *
     * Every failure path schedules its own reconnect, but a path that never
     * runs leaves the peer plane down until the user notices: a close
     * callback lost with the dead flow it belonged to, a policy change landing
     * between two attempts, a process that was frozen through the retry. This
     * is the backstop that makes "it comes back on its own" a property of the
     * design instead of a hope.
     */
    private var supervisorJob: Job? = null

    /**
     * Set by [RelayManager]'s link policy: whether a link should exist at all.
     * Reconnects consult this instead of the VPN phase, so a dropped socket is
     * retried on whichever route currently carries the relay.
     */
    @Volatile
    var linkDesired: Boolean = false

    /** True while a socket is open and healthy; the supervisor parks on it. */
    private val linkAlive = MutableStateFlow(false)

    /** Control-link health for live services that must stop when the path dies. */
    val linkState: StateFlow<Boolean> = linkAlive.asStateFlow()

    private val backoff = ReconnectBackoff()
    private var reconnectAttempts = 0
    private var reconnectJob: Job? = null

    /** The most recently installed listener and device id, reused on reconnects. */
    private var listener: Listener? = null
    private var deviceId: String = ""

    val isConnected: Boolean
        get() = ws != null && healthy

    /** Current socket, for call sites that must capture it atomically. */
    fun socketOrNull(): WebSocket? = ws

    /** Sends [text] on the live socket; false when the relay is not connected. */
    fun send(text: String): Boolean = ws?.send(text) ?: false

    /**
     * Returns the next attempt to the base backoff. A new network is a new
     * opportunity, not another failure: without this, three drops during a
     * tunnel toggle leave the phone waiting the full ceiling on a path that
     * was just built.
     */
    fun resetBackoff() {
        reconnectAttempts = 0
        backoff.reset()
    }

    fun connect(context: Context, token: String, deviceId: String, listener: Listener) {
        this.listener = listener
        this.deviceId = deviceId
        startSupervisor(context)
        // A socket that is not open is not worth keeping: an attempt that
        // never reached onOpen, or one whose close callback died with the
        // path it belonged to, must not block its own replacement. A socket
        // whose handshake is still running is a different case — replacing it
        // opens a second socket to the relay, and the relay answers two
        // registrations for one device id by evicting the first. That is a
        // reconnect loop, not a recovery, so the handshake window is honoured.
        if (ws != null && (healthy || SystemClock.elapsedRealtime() < handshakeDeadline)) return
        // Single-flight: a second call while an attempt is still connecting
        // must not open a second socket that overwrites `ws`.
        if (!connecting.compareAndSet(false, true)) return
        scope.launch {
            try {
                listener.onConnecting(context)
                val (relayToken, peerCryptoKey) = Crypto.deriveSubKeys(token)
                val deviceName = KeyRepository.getDeviceName(context)
                val relayHost = RelayEndpoint.host(context)
                if (!RelayHosts.isInTunnelHost(relayHost)) {
                    Log.w(TAG, "Refusing relay '$relayHost': host is not tunnel-only")
                    return@launch
                }
                val url = "ws://$relayHost/ws?device_id=$deviceId&name=${Uri.encode(deviceName)}"
                val request = Request.Builder()
                    .url(url)
                    .header("X-Gaur-Token", relayToken)
                    .build()

                Log.i(TAG, "Connecting to in-tunnel relay at $relayHost")
                handshakeDeadline = SystemClock.elapsedRealtime() + HANDSHAKE_GRACE_MS
                ws = socketClient.newWebSocket(request, object : WebSocketListener() {
                    override fun onOpen(webSocket: WebSocket, response: Response) {
                        // OkHttp applies a close() that was marked while the
                        // handshake was still running only after this open
                        // callback, so a socket abandoned mid-dial still
                        // opens. Letting it set the link flags resurrects a
                        // link the manager already discarded: the close
                        // callback that follows is dropped by the identity
                        // guards below, and the phone paints itself online
                        // with no socket at the relay. Only the current
                        // socket's open may adopt the link.
                        if (ws !== webSocket) {
                            Log.i(TAG, "Relay WS opened after replacement; not adopting")
                            releaseDialSlot(webSocket)
                            reconcileAfterStaleCallback(context)
                            return
                        }
                        Log.i(TAG, "Connected to in-tunnel file relay")
                        reconnectAttempts = 0
                        backoff.reset()
                        releaseDialSlot(webSocket)
                        handshakeDeadline = 0L
                        healthy = true
                        linkAlive.value = true
                        listener.onOpen(context, webSocket, relayToken, peerCryptoKey)
                    }

                    override fun onMessage(webSocket: WebSocket, text: String) {
                        listener.onMessage(context, relayToken, peerCryptoKey, text)
                    }

                    override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                        // A callback from a socket that was already replaced
                        // must not clear the newer one's state — but it must
                        // still converge the link: the socket was closed by
                        // the manager (owner switch, network rebuild) with the
                        // supervisor cancelled and possibly nothing dialing,
                        // so dropping the callback silently leaves the link
                        // down with nobody coming for it.
                        if (ws !== webSocket) {
                            releaseDialSlot(webSocket)
                            reconcileAfterStaleCallback(context)
                            return
                        }
                        Log.i(TAG, "Relay WS closed: $code $reason")
                        ws = null
                        healthy = false
                        linkAlive.value = false
                        handshakeDeadline = 0L
                        releaseDialSlot(webSocket)
                        listener.onClosed(context, code)
                        scheduleReconnect(context)
                    }

                    override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                        // Same reconciliation as onClosed for a replaced
                        // socket: a dial cancelled mid-handshake lands here.
                        if (ws !== webSocket) {
                            releaseDialSlot(webSocket)
                            reconcileAfterStaleCallback(context)
                            return
                        }
                        Log.w(TAG, "Relay WS failure: ${t.message}")
                        ws = null
                        healthy = false
                        linkAlive.value = false
                        handshakeDeadline = 0L
                        releaseDialSlot(webSocket)
                        listener.onFailure(context, response?.code)
                        // A rejected cluster key will be rejected again.
                        // Leave the link in AUTH_FAILED until the key changes
                        // or the user asks for a refresh.
                        if (response?.code != 401 && response?.code != 403) {
                            scheduleReconnect(context)
                        }
                    }
                })
                dialing = ws
            } catch (t: Throwable) {
                Log.w(TAG, "Could not start relay socket: ${t.message}")
                handshakeDeadline = 0L
                dialing = null
                connecting.set(false)
                scheduleReconnect(context)
            } finally {
                connecting.set(false)
            }
        }
    }

    /**
     * Starts the convergence backstop. Idempotent. The job watches
     * [linkDesired] and exits on its own once the link is not wanted, so an
     * idle phone runs no timer and wakes for nothing.
     */
    private fun startSupervisor(context: Context) {
        if (supervisorJob?.isActive == true) return
        val appCtx = context.applicationContext
        supervisorJob = scope.launch {
            while (linkDesired) {
                // Park while the socket is up. The backstop only has work to do
                // when the link is down; polling a healthy link every fifteen
                // seconds was a wakeup four times a minute, all night, to learn
                // nothing. The flow is driven by onOpen/onClosed/onFailure, so
                // being healthy costs no timer at all.
                linkAlive.first { !it }
                if (!linkDesired) break
                delay(SUPERVISOR_INTERVAL_MS)
                val attempt = LinkSupervisorPolicy.shouldAttempt(
                    linkDesired = linkDesired,
                    healthy = healthy,
                    connecting = connecting.get(),
                    retryPending = reconnectJob?.isActive == true,
                    handshakeInFlight = SystemClock.elapsedRealtime() < handshakeDeadline,
                )
                if (!linkDesired) break
                if (!attempt) continue
                Log.i(TAG, "Link supervisor: no socket and no retry pending, reconnecting")
                ws = null
                scheduleReconnect(appCtx)
            }
        }
    }

    /** Drops the socket only if it is still [socket]; a newer one survives. */
    fun clearIfCurrent(socket: WebSocket?) {
        if (ws === socket) {
            ws = null
            healthy = false
            linkAlive.value = false
            handshakeDeadline = 0L
        }
    }

    /**
     * Releases the single-flight dial slot, but only when [socket] is the
     * dial that still owns it — a stale callback from an older socket must
     * never free the slot a newer dial holds.
     */
    private fun releaseDialSlot(socket: WebSocket?) {
        if (dialing === socket) {
            dialing = null
            connecting.set(false)
        }
    }

    /**
     * A stale socket's terminal callback must still converge the link. The
     * socket was discarded by the manager — owner switch or network rebuild
     * — and in that window the supervisor and the retry may both have been
     * cancelled with nothing left dialing. The same rule the supervisor
     * applies on its slow cadence decides here, so a dropped retry is
     * repaid immediately instead of waiting for the next tick.
     */
    private fun reconcileAfterStaleCallback(context: Context) {
        val attempt = LinkSupervisorPolicy.shouldAttempt(
            linkDesired = linkDesired,
            healthy = healthy,
            connecting = connecting.get(),
            retryPending = reconnectJob?.isActive == true,
            handshakeInFlight = ws != null || SystemClock.elapsedRealtime() < handshakeDeadline,
        )
        if (attempt) {
            Log.i(TAG, "Relay WS was replaced while down; reconnecting")
            scheduleReconnect(context)
        }
    }

    /** Reconnects with the installed listener once the backoff delay elapses. */
    fun scheduleReconnect(context: Context) {
        if (!linkDesired) return
        startSupervisor(context)
        reconnectJob?.cancel()
        reconnectJob = scope.launch {
            // Re-read the key: the user may have just fixed a rejected
            // cluster key, and a reconnect must not reuse the old one.
            val token = runCatching {
                KeyRepository.getClusterToken(context)
            }.getOrDefault("")
            if (token.isBlank()) return@launch
            // Show "connecting" for the whole backoff, not only when the
            // socket attempt actually starts.
            listener?.onConnecting(context)
            delay(backoff.delayFor(reconnectAttempts++))
            if (linkDesired && !healthy) {
                val currentListener = listener ?: return@launch
                val currentToken = runCatching {
                    KeyRepository.getClusterToken(context)
                }.getOrDefault("")
                if (currentToken.isBlank()) return@launch
                connect(context, currentToken, deviceId, currentListener)
            }
        }
    }

    /** Closes the socket and stops reconnecting; the facade clears peer state. */
    fun close() {
        reconnectJob?.cancel()
        reconnectJob = null
        supervisorJob?.cancel()
        supervisorJob = null
        healthy = false
        linkAlive.value = false
        handshakeDeadline = 0L
        val socket = ws
        ws = null
        if (socket != null) {
            if (dialing === socket) {
                // A dial was still handshaking when the manager dropped it
                // (owner switch racing a network rebuild, both of which fire
                // on every tunnel toggle). close(1000) only marks the close:
                // OkHttp lets the handshake finish, the socket briefly joins
                // the relay, and its late open callback can resurrect the
                // link. Cancel instead: the dial dies now and its failure
                // callback reconciles onto a fresh socket.
                dialing = null
                connecting.set(false)
                socket.cancel()
            } else {
                socket.close(1000, "Disconnect")
            }
        }
    }
}

/**
 * The platform's default socket factory with TCP_NODELAY and bounded socket
 * buffers on every socket it hands out. NODELAY keeps per-frame writes from
 * waiting on Nagle. Control and file sockets keep the 256 KiB default;
 * LiveConnection supplies a smaller live-video value so kernel queues cannot
 * hold seconds of encoded frames. Best-effort per socket: a stack that
 * refuses a buffer size keeps its default rather than failing the connection.
 */
internal class NoDelaySocketFactory(
    internal val bufferBytes: Int = DEFAULT_SOCKET_BUFFER_BYTES,
) : SocketFactory() {

    init {
        require(bufferBytes > 0) { "socket buffer must be positive" }
    }

    private val delegate: SocketFactory = SocketFactory.getDefault()

    private fun Socket.tuned(): Socket = apply {
        tcpNoDelay = true
        runCatching { sendBufferSize = bufferBytes }
        runCatching { receiveBufferSize = bufferBytes }
    }

    override fun createSocket(): Socket = delegate.createSocket().tuned()

    override fun createSocket(host: String, port: Int): Socket =
        delegate.createSocket(host, port).tuned()

    override fun createSocket(host: String, port: Int, localHost: InetAddress, localPort: Int): Socket =
        delegate.createSocket(host, port, localHost, localPort).tuned()

    override fun createSocket(host: InetAddress, port: Int): Socket =
        delegate.createSocket(host, port).tuned()

    override fun createSocket(address: InetAddress, port: Int, localAddress: InetAddress, localPort: Int): Socket =
        delegate.createSocket(address, port, localAddress, localPort).tuned()

    private companion object {
        const val DEFAULT_SOCKET_BUFFER_BYTES = 256 * 1024
    }
}
