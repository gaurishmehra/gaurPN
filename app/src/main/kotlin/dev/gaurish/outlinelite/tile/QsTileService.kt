package dev.gaurish.outlinelite.tile

import android.app.PendingIntent
import android.content.Intent
import android.graphics.drawable.Icon
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import dev.gaurish.outlinelite.MainActivity
import dev.gaurish.outlinelite.R
import dev.gaurish.outlinelite.transfer.LinkSwitch
import dev.gaurish.outlinelite.transfer.RelayLinkPhase
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.tunnel.TunnelPhase
import dev.gaurish.outlinelite.tunnel.TunnelService
import dev.gaurish.outlinelite.tunnel.TunnelState

/**
 * The gaurPN tile: is the peer plane reachable, and does it need the VPN?
 *
 * This is deliberately not the VPN tile. Quick Settings gives one tile two
 * visual states, and there are three real states here — sharing only, sharing
 * through the VPN, and off — so the pair is split: this tile answers "can my
 * devices reach me", [VpnTileService] answers "is the tunnel up". The subtitle
 * carries the half the tint cannot.
 */
class QsTileService : TileService() {

    override fun onStartListening() = refresh()

    override fun onTileAdded() = refresh()

    override fun onClick() {
        val tile = qsTile ?: return
        val linkLive = RelayManager.link.value == RelayLinkPhase.ONLINE
        tile.icon = Icon.createWithResource(this, R.drawable.ic_share)
        // Tapping the sharing tile is the same decision as the home screen's
        // primary control: on means "reachable", off means the whole thing is
        // finished, tunnel included.
        if (linkLive) {
            LinkSwitch.set(this, false)
            TunnelService.stop(this)
        } else {
            LinkSwitch.set(this, true)
        }
        tile.state = if (linkLive) Tile.STATE_INACTIVE else Tile.STATE_ACTIVE
        setSubtitle(tile, if (linkLive) R.string.tile_state_off else R.string.tile_state_connecting)
        tile.updateTile()
        TileRefresh.request(this)
    }

    private fun refresh() {
        val tile = qsTile ?: return
        val link = RelayManager.link.value
        val tunnel = TunnelState.status.phase
        tile.icon = Icon.createWithResource(this, R.drawable.ic_share)
        // ACTIVE means "devices can reach this phone right now". A connecting
        // link is not reachable yet, so it stays inactive and says so.
        tile.state = when (link) {
            RelayLinkPhase.ONLINE -> Tile.STATE_ACTIVE
            else -> Tile.STATE_INACTIVE
        }
        setSubtitle(
            tile,
            when {
                link == RelayLinkPhase.ONLINE && tunnel == TunnelPhase.CONNECTED ->
                    R.string.tile_state_through_vpn
                link == RelayLinkPhase.ONLINE -> R.string.tile_state_sharing_only
                link == RelayLinkPhase.CONNECTING -> R.string.tile_state_connecting
                link == RelayLinkPhase.AUTH_FAILED -> R.string.tile_state_key_rejected
                link == RelayLinkPhase.UNREACHABLE -> R.string.tile_state_unreachable
                else -> R.string.tile_state_off
            },
        )
        tile.updateTile()
    }

    private fun setSubtitle(tile: Tile, text: Int) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            runCatching { tile.subtitle = getString(text) }
        }
    }
}

/**
 * The VPN tile: the tunnel on its own. Turning it off leaves the link armed,
 * which is the whole point of the split — the phone keeps its normal network
 * and devices stay reachable through the server key.
 */
class VpnTileService : TileService() {

    override fun onStartListening() = refresh()

    override fun onTileAdded() = refresh()

    override fun onClick() {
        val tile = qsTile ?: return
        val running = TunnelState.status.phase != TunnelPhase.DISCONNECTED
        tile.icon = Icon.createWithResource(this, R.drawable.ic_key)

        // Consent is granted through the app; a tile cannot show the system
        // VPN dialog itself.
        if (!running && android.net.VpnService.prepare(this) != null) {
            val intent = Intent(this, MainActivity::class.java).apply {
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
            }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
                val pendingIntent = PendingIntent.getActivity(
                    this, 0, intent, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
                )
                startActivityAndCollapse(pendingIntent)
            } else {
                @Suppress("DEPRECATION")
                startActivityAndCollapse(intent)
            }
            return
        }

        tile.state = Tile.STATE_INACTIVE
        setSubtitle(
            tile,
            if (running) R.string.status_stopping else R.string.status_connecting,
        )
        tile.updateTile()
        TunnelService.requestToggle(applicationContext)
    }

    private fun refresh() {
        val tile = qsTile ?: return
        val s = TunnelState.status
        val linkLive = RelayManager.link.value == RelayLinkPhase.ONLINE
        tile.icon = Icon.createWithResource(this, R.drawable.ic_key)
        // Only a live tunnel is active: a connecting or stopping tile must not
        // advertise protection that does not exist yet.
        tile.state = when (s.phase) {
            TunnelPhase.CONNECTED -> Tile.STATE_ACTIVE
            else -> Tile.STATE_INACTIVE
        }
        setSubtitle(
            tile,
            when (s.phase) {
                TunnelPhase.CONNECTED -> R.string.tile_state_through_vpn
                TunnelPhase.CONNECTING -> R.string.status_connecting
                TunnelPhase.RECONNECTING -> R.string.status_reconnecting
                TunnelPhase.STOPPING -> R.string.status_stopping
                // Off, but say so honestly when sharing is still running.
                else -> if (linkLive) R.string.tile_state_sharing_only else R.string.tile_state_off
            },
        )
        tile.updateTile()
    }

    private fun setSubtitle(tile: Tile, text: Int) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            runCatching { tile.subtitle = getString(text) }
        }
    }
}
