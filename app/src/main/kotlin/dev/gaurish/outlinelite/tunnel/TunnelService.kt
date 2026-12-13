package dev.gaurish.outlinelite.tunnel

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import android.os.IBinder
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import dev.gaurish.outlinelite.MainActivity
import dev.gaurish.outlinelite.R
import dev.gaurish.outlinelite.data.AccessKey
import dev.gaurish.outlinelite.data.DnsMode
import dev.gaurish.outlinelite.data.KeyRepository
import dev.gaurish.outlinelite.data.SplitTunnelRepository
import dev.gaurish.outlinelite.outlinev.Outlinev
import dev.gaurish.outlinelite.outlinev.Protector
import dev.gaurish.outlinelite.transfer.NotificationChannels
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/**
 * The VPN service: owns the TUN device and wires it to the outlinev (Go) tunnel.
 *
 * Every socket the Go layer dials goes through [Protector.Protect], which is
 * VpnService.protect() — otherwise the tunnel's own traffic loops back into
 * the VPN and nothing ever loads.
 *
 * Outside the app, the notification (and the QS tile) mirror the phase. The
 * Go tunnel never self-disconnects (`isConnected()` stays true while the
 * process lives), so liveness is measured externally: a default-network
 * callback rebuilds the tunnel on network switches, and a periodic protected
 * reachability probe catches silent server-side drops.
 */
@OptIn(kotlinx.coroutines.ExperimentalCoroutinesApi::class)
class TunnelService : VpnService() {

    @Volatile
    private var goTunnel: dev.gaurish.outlinelite.tun2socks.Tunnel? = null
    private var tunPfd: ParcelFileDescriptor? = null

    @Volatile
    private var activeConfig: Pair<String, String>? = null

    /**
     * Cached for [fail], which is not a suspend function. Refreshed on every
     * connect, so a settings change applies on the next reconnect.
     */
    @Volatile
    private var blockOnReconnect = true
    private val tunnelDispatcher = Dispatchers.IO.limitedParallelism(1)
    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private var watchdog: Job? = null
    private var netCallback: ConnectivityManager.NetworkCallback? = null
    private var currentNetwork: Network? = null
    private var debounceJob: Job? = null

    @Volatile
    private var userStopped = false

    @Volatile
    private var failedAttempts = 0

    @Volatile
    private var probeFailures = 0

    /**
     * Identity of the current lifecycle. Every teardown (stop, fail, bounce,
     * fresh start) increments it, and every async completion (a connect that
     * finished, a scheduled retry or probe result) must still match it to be
     * applied. This is what keeps overlapping attempts — tile during connect,
     * a retry racing a fresh start — from re-writing settled state.
     */
    @Volatile
    private var generation = 0

    private val protector: Protector = object : Protector {
        override fun protect(socket: Int): Boolean = this@TunnelService.protect(socket)
        override fun getResolvers(): String = systemResolverCsv()
    }

    /**
     * Recovery hook for the crash case.
     *
     * When a VpnService's process dies, Android revokes the tunnel and rebinds
     * the service with `SERVICE_INTERFACE`, but it does not re-deliver the start
     * intent: `onStartCommand` never runs, so the recovery there cannot fire.
     * Measured live: crashing with the tunnel up left the VPN DISCONNECTED with
     * the service record present and no app log at all — the recovery had no
     * hook to run on.
     *
     * Only fires when nothing is set up, so a normal connect (where the intent
     * arrives moments later) is never raced.
     */
    override fun onBind(intent: Intent?): IBinder? {
        if (intent?.action == SERVICE_INTERFACE && activeConfig == null && goTunnel == null) {
            if (recoverAfterRestart()) {
                Log.i(TAG, "Restart recovery: bound after a process death")
            }
        }
        return super.onBind(intent)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        Log.i(TAG, "onStartCommand: action=${intent?.action ?: "<null>"} gen=$generation")
        when (intent?.action) {
            ACTION_STOP -> {
                stopTunnel()
                return START_NOT_STICKY
            }
            ACTION_TOGGLE_LAN -> {
                val cfg = activeConfig
                if (cfg != null && TunnelState.status.phase == TunnelPhase.CONNECTED) {
                    val newLan = !TunnelState.status.allowLanAccess
                    TunnelState.update { it.copy(allowLanAccess = newLan) }
                    generation += 1
                    val gen = generation
                    cleanupTunnel()
                    serviceScope.launch(tunnelDispatcher) {
                        runCatching { connectTunnel(cfg.first, gen) }
                            .onFailure { t -> fail(t.logMessage()) }
                    }
                }
                // Sticky, not redelivered: after a kill the service must
                // come back, but replaying the toggle would flip the setting
                // a second time. A sticky restart carries no intent, which
                // lands in the recovery branch below.
                return START_STICKY
            }
            ACTION_HEAL -> {
                // Only meaningful while the tunnel claims to be up: the point
                // is to replace an engine whose upstream silently died while
                // the system still reports the VPN connected.
                if (TunnelState.status.phase == TunnelPhase.CONNECTED) {
                    Log.i(TAG, "heal requested: rebuilding a connected tunnel whose path is suspect")
                    scheduleDebouncedBounce()
                }
                return START_STICKY
            }
            ACTION_START -> {
                val config = intent.getStringExtra(EXTRA_CONFIG_JSON)
                val name = intent.getStringExtra(EXTRA_NAME) ?: "Server"
                if (config == null) {
                    stopTunnel()
                    return START_NOT_STICKY
                }
                if (goTunnel != null &&
                    TunnelState.status.phase == TunnelPhase.CONNECTED &&
                    activeConfig?.first == config
                ) {
                    return START_REDELIVER_INTENT // already up with the same server
                }
                userStopped = false
                generation += 1 // invalidates any in-flight connect, retry or probe
                failedAttempts = 0
                probeFailures = 0
                activeConfig = config to name
                TunnelState.update {
                    it.copy(
                        phase = TunnelPhase.CONNECTING,
                        lastError = null,
                        activeName = name,
                        connectedAt = 0L,
                        allowLanAccess = false
                    )
                }
                startForeground(NOTIFICATION_ID, buildNotification())
                notifyExternal(this)
                val configFinal = config
                val gen = generation
                serviceScope.launch(tunnelDispatcher) {
                    runCatching { connectTunnel(configFinal, gen) }
                        .onFailure { t -> fail(t.logMessage()) }
                }
                // Redelivering a connect after process death is intentional:
                // the service comes back up with the same AccessKey.
                return START_REDELIVER_INTENT
            }
        }
        // Everything else (unknown or null action) must not be redelivered —
        // a redelivered toggle or stop after process death would be a bug.
        //
        // A null action is what Android sends when it restarts a sticky
        // service after killing the process. Returning here leaves the VPN
        // down until the user notices, which is the one outcome a VPN must
        // never produce, so rebuild from persisted state instead.
        return if (recoverAfterRestart()) START_STICKY else START_NOT_STICKY
    }

    /**
     * Rebuilds the tunnel after Android killed the process.
     *
     * Nothing can be redelivered here, so the decision is re-derived: the user
     * still wants keep-alive, and an access key is still configured. Returns
     * true when a recovery attempt was started, so the caller can ask Android
     * to restart the service again if this one dies too.
     *
     * This runs only on an actual service start, so it costs nothing while the
     * process is alive and needs no timer.
     */
    private fun recoverAfterRestart(): Boolean {
        if (userStopped) return false
        // Discharge any foreground obligation before the async work, so a
        // slow DataStore read cannot miss the five-second window.
        runCatching { startForeground(NOTIFICATION_ID, buildNotification()) }
        serviceScope.launch(tunnelDispatcher) {
            val keepAlive = runCatching {
                KeyRepository.autoReconnect(this@TunnelService)
            }.getOrDefault(true)
            val key = runCatching {
                KeyRepository.activeKey(this@TunnelService)
            }.getOrNull()
            val decision = RestartRecoveryPolicy.action(
                userStopped = userStopped,
                keepAlive = keepAlive,
                hasKey = key != null,
            )
            if (decision == RestartRecoveryPolicy.Action.STAY_DOWN) {
                Log.i(
                    TAG,
                    "Restart recovery: staying down (keepAlive=$keepAlive key=${key != null})",
                )
                stopSelfSafely()
                return@launch
            }
            val activeKey = key ?: return@launch
            Log.i(TAG, "Restart recovery: reconnecting ${activeKey.name}")
            TunnelState.update {
                it.copy(phase = TunnelPhase.RECONNECTING, connectedAt = 0L, attempt = 0)
            }
            pushNotification()
            start(this@TunnelService, activeKey)
        }
        return true
    }

    /** Stops the service without claiming the user did it. */
    private fun stopSelfSafely() {
        runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                stopForeground(STOP_FOREGROUND_REMOVE)
            } else {
                @Suppress("DEPRECATION")
                stopForeground(true)
            }
        }
        stopSelf()
    }

    private suspend fun connectTunnel(configJson: String, gen: Int) {
        Log.i(TAG, "connect start (gen $gen, lan=${TunnelState.status.allowLanAccess})")
        blockOnReconnect = runCatching {
            KeyRepository.blockOnReconnect(this@TunnelService)
        }.getOrDefault(true)
        val dnsServers = resolveDnsServers()

        // Reuse the interface kept alive by the kill switch. Rebuilding it on
        // every retry would open a leak window between close and establish.
        val pfd = tunPfd ?: run {
            val builder = Builder()
                .setSession("gaurPN")
                .setMtu(MTU)
                .addAddress("26.26.26.1", 32)
                .addAddress("fd00::1", 128)

            for (dns in dnsServers) {
                runCatching { builder.addDnsServer(dns) }
            }

            LanBypassRoutes.applyRoutes(
                builder,
                TunnelState.status.allowLanAccess,
                dnsServers,
                connectedSubnets(),
            )

            // Per-app split tunneling
            val excluded = runCatching {
                SplitTunnelRepository.getExcludedPackages(this@TunnelService)
            }.getOrDefault(emptySet())
            for (pkg in excluded) {
                runCatching { builder.addDisallowedApplication(pkg) }
            }

            builder.establish()
        }
        if (pfd == null) {
            userStopped = true // consent not granted; retrying would be futile
            fail("VPN permission was denied")
            return
        }
        tunPfd = pfd
        // Go does not own the fd: the caller closes it (see the AAR docs).
        //
        // UDP is DISABLED on the tunnel: on several devices the engine's
        // lwIP→SS-UDP relay silently swallows packets (the direct dialer
        // probe succeeds while engine-relayed DNS never reaches the server),
        // which kills DNS and therefore all browsing. With UDP off, the
        // engine's dnsfallback handler answers UDP:53 queries with a
        // truncated (TC) response so resolvers retry over TCP — and TCP
        // through the SS relay is rock solid (the whole cluster rides it).
        // Non-DNS UDP (QUIC) falls back to TCP in clients, at a small latency
        // cost. Revisit if the engine's UDP relay is ever fixed upstream.
        val udpWorks = false
        val tunnel = Outlinev.connectTunnel(pfd.getFd().toLong(), configJson, protector, udpWorks)
        if (gen != generation || userStopped) {
            Log.i(TAG, "connect superseded (gen $gen) — releasing, current gen $generation")
            runCatching { tunnel.disconnect() }
            tunPfd = null
            runCatching { pfd.close() }
            return
        }
        goTunnel = tunnel
        failedAttempts = 0
        probeFailures = 0
        TunnelState.update {
            it.copy(
                phase = TunnelPhase.CONNECTED,
                connectedAt = SystemClock.elapsedRealtime(),
                attempt = 0,
                retryAt = 0L,
                lastError = null
            )
        }
        Log.i(TAG, "connected (gen $gen)")
        // The tunnel is up, so it is wanted: a later crash should bring it back
        // rather than leaving it down until the app is opened.
        runCatching { KeyRepository.setTunnelWanted(this@TunnelService, true) }
        pushNotification()
        startNetworkMonitoring()
        startWatchdog()
        dev.gaurish.outlinelite.transfer.RelayManager.start(this@TunnelService)
    }

    /** Detects a dropped tunnel and probes server reachability; routes both through [fail] to re-establish. */
    private fun startWatchdog() {
        watchdog?.cancel()
        val gen = generation
        watchdog = serviceScope.launch {
            var tick = 0
            while (true) {
                delay(WATCHDOG_INTERVAL_MS)
                if (userStopped || gen != generation) return@launch
                if (TunnelState.status.phase != TunnelPhase.CONNECTED) return@launch
                val t = goTunnel
                val alive = t != null && runCatching { t.isConnected() }.getOrDefault(false)
                if (!alive) {
                    fail("Tunnel dropped. Reconnecting.")
                    return@launch
                }
                tick += 1
                if (tick % PROBE_EVERY_TICKS == 0) {
                    val cfg = activeConfig ?: return@launch
                    probeServer(cfg, gen)
                }
            }
        }
    }

    /**
     * A failed/dropped tunnel. When "keep connection alive" is on and the stop was
     * not user-initiated, the tunnel is re-established with a short back-off burst;
     * if that exhausts, it degrades to a slow recovery cadence instead of quitting.
     */
    private fun fail(message: String) {
        Log.i(TAG, "fail: $message (gen $generation, attempt ${failedAttempts + 1})")
        watchdog?.cancel()
        watchdog = null
        debounceJob?.cancel()
        debounceJob = null
        stopNetworkMonitoring()
        generation += 1
        val gen = generation
        cleanupTunnel(keepInterface = blockOnReconnect)
        val cfg = activeConfig
        val wasConnected = TunnelState.status.connectedAt > 0L
        if (userStopped || cfg == null) {
            giveUp(message)
            return
        }
        val wait =
            if (failedAttempts >= BACKOFF_MS.size) RETRY_CEILING_MS
            else BACKOFF_MS[failedAttempts]
        failedAttempts += 1
        serviceScope.launch {
            val keepAlive = runCatching {
                KeyRepository.autoReconnect(this@TunnelService)
            }.getOrDefault(true)
            if (!keepAlive || userStopped || gen != generation) {
                if (!keepAlive && gen == generation) giveUp(message)
                return@launch
            }
            // A dropped session is reconnecting; a first connect that has
            // never succeeded is still just connecting.
            val phase = if (wasConnected || failedAttempts > 1) {
                TunnelPhase.RECONNECTING
            } else {
                TunnelPhase.CONNECTING
            }
            TunnelState.update {
                it.copy(
                    phase = phase,
                    connectedAt = 0L,
                    lastError = message,
                    attempt = failedAttempts,
                    retryAt = SystemClock.elapsedRealtime() + wait,
                )
            }
            pushNotification()
            notifyExternal(this@TunnelService)
            delay(wait)
            if (userStopped || gen != generation) return@launch
            Log.i(TAG, "retry: re-establishing (gen $gen)")
            reestablish(cfg, message, gen)
        }
    }

    /** Drops and re-establishes the same server with current network state. */
    private fun reestablish(cfg: Pair<String, String>, reason: String?, gen: Int) {
        if (userStopped || gen != generation) return
        TunnelState.update {
            it.copy(
                phase = TunnelPhase.RECONNECTING,
                activeName = cfg.second,
                connectedAt = 0L,
                lastError = reason,
                attempt = failedAttempts,
                retryAt = 0L,
            )
        }
        pushNotification()
        notifyExternal(this)
        serviceScope.launch(tunnelDispatcher) {
            runCatching { connectTunnel(cfg.first, gen) }
                .onFailure { t -> fail(t.logMessage()) }
        }
    }

    // ---------- network monitoring ----------

    private fun updateUnderlyingNetworks(network: Network?) {
        runCatching {
            if (network != null) {
                setUnderlyingNetworks(arrayOf(network))
            } else {
                setUnderlyingNetworks(null)
            }
        }
    }

    /**
     * Watches for real internet networks while the tunnel is up.
     * Uses active network tracking and a 1s debounce to rebuild quickly on genuine network transitions.
     * Same-transport agent churn (common on cellular + hotspot) does NOT
     * rebuild blindly: the tunnel is health-checked first, because a rebuild
     * costs a full reconnect — visible as a connect loop.
     */
    private fun startNetworkMonitoring() {
        runCatching {
            stopNetworkMonitoring()
            val cm = getSystemService(ConnectivityManager::class.java) ?: return
            currentNetwork = cm.activeNetwork
            updateUnderlyingNetworks(currentNetwork)
            val request = NetworkRequest.Builder()
                .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
                .build()
            val callback = object : ConnectivityManager.NetworkCallback() {
                override fun onAvailable(network: Network) {
                    if (network == currentNetwork) return
                    val previous = currentNetwork
                    currentNetwork = network
                    updateUnderlyingNetworks(network)
                    val sameTransport = previous != null &&
                        transportsOf(cm, previous) == transportsOf(cm, network)
                    if (!sameTransport) {
                        scheduleDebouncedBounce()
                        return
                    }
                    // Agent churn on the same uplink: verify the tunnel still
                    // reaches the server before tearing it down.
                    val cfg = activeConfig
                    if (cfg == null) {
                        scheduleDebouncedBounce()
                        return
                    }
                    val gen = generation
                    serviceScope.launch(tunnelDispatcher) {
                        val healthy = runCatching {
                            Outlinev.checkServerReachable(cfg.first, protector)
                        }.isSuccess
                        if (!healthy && gen == generation && network == currentNetwork) {
                            Log.i(TAG, "network churn broke the tunnel — rebuilding")
                            scheduleDebouncedBounce()
                        } else {
                            Log.i(TAG, "network agent churn — tunnel healthy, not bouncing")
                        }
                    }
                }
                override fun onLost(network: Network) {
                    if (network == currentNetwork) {
                        currentNetwork = null
                        updateUnderlyingNetworks(null)
                        scheduleDebouncedBounce()
                    }
                }
            }
            cm.registerNetworkCallback(request, callback)
            netCallback = callback
        }
    }

    private fun transportsOf(cm: ConnectivityManager, network: Network): Set<Int> {
        val caps = runCatching { cm.getNetworkCapabilities(network) }.getOrNull()
            ?: return emptySet()
        return buildSet {
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)) add(NetworkCapabilities.TRANSPORT_CELLULAR)
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)) add(NetworkCapabilities.TRANSPORT_WIFI)
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)) add(NetworkCapabilities.TRANSPORT_ETHERNET)
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) add(NetworkCapabilities.TRANSPORT_VPN)
        }
    }

    private fun stopNetworkMonitoring() {
        val callback = netCallback ?: return
        netCallback = null
        currentNetwork = null
        runCatching {
            getSystemService(ConnectivityManager::class.java)?.unregisterNetworkCallback(callback)
        }
    }

    private fun scheduleDebouncedBounce() {
        debounceJob?.cancel()
        debounceJob = serviceScope.launch {
            delay(1_000L) // 1s debounce to allow routing to settle
            if (userStopped || TunnelState.status.phase != TunnelPhase.CONNECTED) return@launch
            val cfg = activeConfig ?: return@launch
            watchdog?.cancel()
            watchdog = null
            failedAttempts = 0 // a network change is not a failure
            probeFailures = 0
            generation += 1
            val gen = generation
            Log.i(TAG, "bounce: network change — rebuilding tunnel (gen $gen)")
            cleanupTunnel()
            reestablish(cfg, null, gen)
        }
    }

    // ---------- server reachability probe ----------

    private fun probeServer(cfg: Pair<String, String>, gen: Int) {
        serviceScope.launch(Dispatchers.IO) {
            val ok = runCatching {
                Outlinev.checkServerReachable(cfg.first, protector)
            }.isSuccess
            if (userStopped || gen != generation ||
                TunnelState.status.phase != TunnelPhase.CONNECTED
            ) {
                return@launch
            }
            if (ok) {
                probeFailures = 0
                return@launch
            }
            probeFailures += 1
            if (probeFailures >= PROBE_FAILURES_LIMIT) {
                probeFailures = 0
                fail("Server unreachable. Reconnecting.")
            }
        }
    }

    // ---------- teardown ----------

    private fun stopTunnel() {
        userStopped = true
        // A deliberate stop is not a crash. Persist that so no recovery hook
        // restarts a tunnel the user switched off.
        serviceScope.launch {
            runCatching { KeyRepository.setTunnelWanted(this@TunnelService, false) }
        }
        generation += 1
        watchdog?.cancel()
        watchdog = null
        debounceJob?.cancel()
        debounceJob = null
        stopNetworkMonitoring()
        TunnelState.update { it.copy(phase = TunnelPhase.STOPPING) }
        cleanupTunnel()
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf()
        TunnelState.update {
            it.copy(
                phase = TunnelPhase.DISCONNECTED,
                connectedAt = 0L,
                allowLanAccess = false,
                attempt = 0,
                retryAt = 0L,
            )
        }
        notifyExternal(this)
    }

    /** Final disconnect: clears state and removes the service surface. */
    private fun giveUp(message: String) {
        // A recoverable failure may have left the interface up as a kill
        // switch; a final disconnect must release it so traffic flows again.
        cleanupTunnel(keepInterface = false)
        TunnelState.update {
            it.copy(
                phase = TunnelPhase.DISCONNECTED,
                lastError = message,
                connectedAt = 0L,
                allowLanAccess = false,
                attempt = 0,
                retryAt = 0L,
            )
        }
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf()
        notifyExternal(this)
    }

    /**
     * Closes the Go tunnel. When [keepInterface] is true the TUN fd stays
     * open with its routes intact, so packets are written into a tunnel that
     * has no reader and are dropped. That is the kill switch: no traffic
     * escapes directly while the reconnect backoff runs.
     */
    private fun cleanupTunnel(keepInterface: Boolean = false) {
        updateUnderlyingNetworks(null)
        runCatching { goTunnel?.disconnect() }
        goTunnel = null
        if (!keepInterface) {
            tunPfd?.let { fd -> runCatching { fd.close() } }
            tunPfd = null
        }
        // The relay monitor is process-lifetime and re-reads the link policy
        // on this phase change; killing it here would take sharing down with
        // the tunnel even when "share without VPN" is on.
        dev.gaurish.outlinelite.transfer.RelayManager.start(this)
    }

    private fun Throwable.logMessage(): String {
        var t: Throwable? = this
        while (t != null) {
            t.message?.let { m -> if (m.isNotBlank()) return m }
            t = t.cause
        }
        return "Unknown tunnel error"
    }

    override fun onRevoke() {
        stopTunnel()
    }

    override fun onDestroy() {
        watchdog?.cancel()
        debounceJob?.cancel()
        stopNetworkMonitoring()
        serviceScope.cancel()
        cleanupTunnel()
        super.onDestroy()
    }

    // ---------- protection helpers ----------

    /**
     * Resolves the DNS servers handed to VpnService. ADGUARD is the default:
     * every query is routed through the tunnel to AdGuard Home on the VPS,
     * so filtering and query logs stay on infrastructure the user controls.
     */
    private suspend fun resolveDnsServers(): List<String> {
        val mode = runCatching { KeyRepository.getDnsMode(this) }
            .getOrDefault(DnsMode.ADGUARD)
        val configured = runCatching { KeyRepository.getDnsServers(this) }
            .getOrDefault(KeyRepository.DEFAULT_DNS_SERVERS)
        return when (mode) {
            DnsMode.ADGUARD -> listOf(
                configured.ifBlank { KeyRepository.DEFAULT_DNS_SERVERS }
            )
            DnsMode.SYSTEM -> systemResolverCsv()
                .split(",")
                .map { it.trim() }
                .filter { it.isNotEmpty() }
            DnsMode.CUSTOM -> configured
                .split(",")
                .map { it.trim() }
                .filter { it.isNotEmpty() }
        }
    }

    /**
     * Directly-connected subnets of the underlying (non-VPN) networks. These
     * are ALWAYS kept out of the tunnel: a phone running a hotspot (or on any
     * 10.x/100.64.x network) black-holes its tethered clients and local
     * gateway the moment the TUN claims 0/0. Loopback and link-local are
     * skipped (they are never routed into the TUN anyway).
     */
    private fun connectedSubnets(): List<Pair<String, Int>> {
        val out = mutableListOf<Pair<String, Int>>()
        runCatching {
            val cm = getSystemService(ConnectivityManager::class.java) ?: return emptyList()
            cm.allNetworks.forEach { network ->
                val caps = cm.getNetworkCapabilities(network) ?: return@forEach
                if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return@forEach
                val lp = cm.getLinkProperties(network) ?: return@forEach
                lp.linkAddresses.forEach { la ->
                    val addr = la.address ?: return@forEach
                    if (addr.isLoopbackAddress || addr.isLinkLocalAddress) return@forEach
                    val host = addr.hostAddress?.substringBefore("%") ?: return@forEach
                    out += host to la.prefixLength
                }
            }
        }
        return out.distinct()
    }

    /** Comma-separated system DNS list for the Go resolver (excluding VPN virtual interface). */
    private fun systemResolverCsv(): String {
        val out = LinkedHashSet<String>()
        runCatching {
            val cm = getSystemService(ConnectivityManager::class.java)
            cm?.allNetworks?.forEach { network ->
                val caps = cm.getNetworkCapabilities(network)
                if (caps != null && !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) {
                    val lp: LinkProperties? = cm.getLinkProperties(network)
                    lp?.dnsServers?.forEach { addr -> addr.hostAddress?.let { out.add(it) } }
                }
            }
        }
        if (out.isEmpty()) out.add("8.8.8.8")
        return out.joinToString(",")
    }

    // ---------- notification ----------

    /**
     * Posts the foreground notification. The notification uses the native system chronometer
     * when connected, rendering ticking elapsed uptime in the notification shade with 0 CPU wakeups.
     */
    private fun pushNotification() {
        runCatching {
            getSystemService(NotificationManager::class.java)
                ?.notify(NOTIFICATION_ID, buildNotification())
        }
    }

    private fun ensureChannel() {
        NotificationChannels.ensureChannel(
            this,
            CHANNEL,
            getString(R.string.app_name),
            NotificationManager.IMPORTANCE_LOW,
        )
    }

    private fun buildNotification(): Notification {
        ensureChannel()
        val contentIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val stopIntent = PendingIntent.getService(
            this, 1, Intent(this, TunnelService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val isConnected = TunnelState.status.phase == TunnelPhase.CONNECTED
        val connectedAt = TunnelState.status.connectedAt

        val builder = NotificationCompat.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_key)
            .setContentTitle(getString(R.string.app_name))
            .setContentText(notificationBody())
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setGroup("gaur_state")
            .setContentIntent(contentIntent)
            .addAction(0, getString(R.string.action_disconnect), stopIntent)

        if (isConnected && connectedAt > 0L) {
            val uptimeBase = System.currentTimeMillis() - (SystemClock.elapsedRealtime() - connectedAt)
            builder.setUsesChronometer(true)
                .setWhen(uptimeBase)
                .setShowWhen(true)
        } else {
            builder.setShowWhen(false)
        }

        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            builder.setChannelId(CHANNEL).build()
        } else {
            @Suppress("DEPRECATION")
            builder.setPriority(NotificationCompat.PRIORITY_LOW).build()
        }
    }

    private fun notificationBody(): String {
        return when (TunnelState.status.phase) {
            TunnelPhase.CONNECTED -> getString(R.string.notif_connected, TunnelState.status.activeName ?: "")
            TunnelPhase.CONNECTING -> getString(R.string.notif_connecting)
            TunnelPhase.RECONNECTING -> getString(R.string.notif_reconnecting)
            else -> getString(R.string.app_name)
        }
    }

    companion object {
        private const val CHANNEL = "outline_lite_tunnel"
        private const val NOTIFICATION_ID = 4041
        private const val MTU = 1400
        private const val TAG = "gaurPN"

        /** How long a UDP-relay probe result stays valid for the same network. */
        private const val UDP_PROBE_CACHE_MS = 60_000L

        const val ACTION_START = "dev.gaurish.outlinelite.action.START"
        const val ACTION_STOP = "dev.gaurish.outlinelite.action.STOP"
        const val ACTION_TOGGLE_LAN = "dev.gaurish.outlinelite.action.TOGGLE_LAN"

        /**
         * Asks a running tunnel to rebuild its engine because the path is
         * suspected dead (link pings unanswered, connects through the tun
         * timing out). A plain start with the same config is a no-op when the
         * tunnel looks connected, so this is the only route to a bounce from
         * outside the service.
         */
        const val ACTION_HEAL = "dev.gaurish.outlinelite.action.HEAL"

        private const val EXTRA_CONFIG_JSON = "config_json"
        private const val EXTRA_NAME = "name"
        private val WATCHDOG_INTERVAL_MS = 10_000L
        private val PROBE_EVERY_TICKS = 30 // 10 s watchdog ticks → probe ~ every 5 min
        private const val PROBE_FAILURES_LIMIT = 2
        private val BACKOFF_MS = longArrayOf(2_000L, 5_000L, 10_000L, 20_000L, 30_000L)
        private const val RETRY_CEILING_MS = 600_000L // keep-alive recovery cadence

        private val appScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

        fun start(context: Context, key: AccessKey) {
            val intent = Intent(context, TunnelService::class.java)
                .setAction(ACTION_START)
                .putExtra(EXTRA_CONFIG_JSON, key.configJson())
                .putExtra(EXTRA_NAME, key.name)
            ContextCompat.startForegroundService(context, intent)
        }

        /**
         * Best-effort heal: delivers ACTION_HEAL to a running tunnel. Sent
         * with a plain startService because it targets an already-running
         * foreground service (the tunnel up) and creates no new foreground
         * obligation of its own.
         */
        fun requestPathHeal(context: Context) {
            val intent = Intent(context, TunnelService::class.java).setAction(ACTION_HEAL)
            runCatching { context.startService(intent) }
                .onFailure { Log.w(TAG, "Could not request tunnel heal: ${it.message}") }
        }

        /** Push the current state to the QS tile. */
        fun notifyExternal(context: Context) {
            // Both tiles reflect this: the sharing tile's subtitle depends on
            // the tunnel, and the VPN tile is the tunnel.
            dev.gaurish.outlinelite.tile.TileRefresh.request(context)
        }

        fun stop(context: Context) {
            context.startService(Intent(context, TunnelService::class.java).setAction(ACTION_STOP))
        }

        fun toggleLanAccess(context: Context) {
            context.startService(Intent(context, TunnelService::class.java).setAction(ACTION_TOGGLE_LAN))
        }

        /**
         * Phase-aware toggle for entry points that may not know the current
         * state (QS tile): running → stop; idle → connect with the active key.
         */
        fun requestToggle(context: Context) {
            appScope.launch {
                val phase = TunnelState.status.phase
                if (phase != TunnelPhase.DISCONNECTED) {
                    stop(context)
                    return@launch
                }
                val key = runCatching { KeyRepository.activeKey(context) }.getOrNull()
                if (key != null) start(context, key)
            }
        }
    }
}
