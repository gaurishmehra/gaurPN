package dev.gaurish.outlinelite.transfer

import android.content.Context
import dev.gaurish.outlinelite.data.KeyRepository

/**
 * The single source of the relay's host:port for every call site.
 *
 * Call sites used to read the configured address directly, which was correct
 * while the tunnel was the only route. With a VPN-less link the forwarder's
 * loopback address is the one to use, and the fallback keeps the tunnelled
 * path byte-identical to before.
 */
object RelayEndpoint {

    suspend fun host(context: Context): String =
        DirectRelay.current
            ?: KeyRepository.getRelayAddress(context).ifBlank { RelayManager.RELAY_HOST }
}
