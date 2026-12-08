package dev.gaurish.outlinelite.boot

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import dev.gaurish.outlinelite.data.KeyRepository
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.tunnel.TunnelService
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch

/**
 * Boots into the tunnel when "connect on boot" is enabled, and always arms the
 * cluster link so the phone is reachable without it.
 */
class BootReceiver : BroadcastReceiver() {

    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED) return
        val pending = goAsync()
        CoroutineScope(Dispatchers.IO).launch {
            try {
                // Sharing has its own route now, so the link is armed at boot
                // even when the VPN is not set to autostart: without this, a
                // reboot leaves the phone unreachable until the app is opened.
                // BOOT_COMPLETED is one of the broadcasts allowed to start a
                // foreground service, so the cluster service can come up here.
                RelayManager.start(context.applicationContext)

                if (!KeyRepository.autostart(context)) return@launch
                val key = KeyRepository.activeKey(context) ?: return@launch
                TunnelService.start(context.applicationContext, key)
            } finally {
                pending.finish()
            }
        }
    }
}
