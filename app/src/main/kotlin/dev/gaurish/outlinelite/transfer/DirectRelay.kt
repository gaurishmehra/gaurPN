package dev.gaurish.outlinelite.transfer

import android.content.Context
import android.util.Log
import dev.gaurish.outlinelite.data.KeyRepository
import dev.gaurish.outlinelite.outlinev.Outlinev
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/**
 * Owns the VPN-less relay transport.
 *
 * Starts the Go forwarder, which listens on loopback and relays every accepted
 * connection to the relay address through the Shadowsocks server named by the
 * active access key — the same cipher, the same server, the same
 * loopback-bound relay the tunnel reaches, minus the TUN device. Because the
 * listener is loopback, [RelayHosts] accepts the resulting address unchanged
 * and the relay token never touches a network we do not already encrypt.
 *
 * One forwarder per process: it carries the cluster relay socket and nothing
 * else. Callers treat a null result as "no direct route" and fall back to the
 * configured address, which only works while the tunnel is up.
 */
object DirectRelay {

    private const val TAG = "DirectRelay"

    @Volatile
    private var address: String? = null

    /** The live loopback address, or null when no forwarder is running. */
    val current: String?
        get() = address

    /**
     * Starts the forwarder if it is not already up. Returns its loopback
     * address, or null when there is no usable access key or relay target.
     */
    suspend fun ensure(context: Context): String? = withContext(Dispatchers.IO) {
        address?.let { return@withContext it }
        val app = context.applicationContext
        val key = KeyRepository.activeKey(app)
        if (key == null) {
            Log.i(TAG, "No active access key; cannot carry a direct link")
            return@withContext null
        }
        val target = KeyRepository.getRelayAddress(app).ifBlank { RelayManager.RELAY_HOST }
        if (!RelayHosts.isInTunnelHost(target)) {
            // The forwarder enforces this too; refusing here keeps the reason
            // next to the setting the user edited.
            Log.w(TAG, "Refusing direct relay '$target': host is not tunnel-only")
            return@withContext null
        }
        val started = runCatching {
            Outlinev.startRelayForwarder(key.configJson(), target)
        }.onFailure {
            Log.w(TAG, "Forwarder start failed: ${it.message}")
        }.getOrNull()
        address = started
        if (started != null) Log.i(TAG, "Direct relay forwarder listening on $started")
        started
    }

    /** Closes the listener and every relayed connection. Safe when idle. */
    fun stop() {
        if (address == null) return
        address = null
        runCatching { Outlinev.stopRelayForwarder() }
            .onFailure { Log.w(TAG, "Forwarder stop failed: ${it.message}") }
    }
}
