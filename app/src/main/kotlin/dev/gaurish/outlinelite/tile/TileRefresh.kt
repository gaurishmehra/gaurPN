package dev.gaurish.outlinelite.tile

import android.content.ComponentName
import android.content.Context
import android.service.quicksettings.TileService

/**
 * Pokes both Quick Settings tiles.
 *
 * There are two tiles because Quick Settings can only express two visual
 * states per tile (active or inactive, plus the subtitle). Three states —
 * sharing only, VPN up, all off — need two controls: one for the gaurPN link
 * and one for the VPN. Each refresh is best-effort: the system refuses the
 * call for a tile the user has not added.
 */
object TileRefresh {

    private val components = listOf(
        QsTileService::class.java,
        VpnTileService::class.java,
    )

    fun request(context: Context) {
        val app = context.applicationContext
        components.forEach { clazz ->
            runCatching {
                TileService.requestListeningState(app, ComponentName(app, clazz))
            }
        }
    }
}
