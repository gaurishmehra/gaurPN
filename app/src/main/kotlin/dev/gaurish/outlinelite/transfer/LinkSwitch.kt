package dev.gaurish.outlinelite.transfer

import android.content.Context
import dev.gaurish.outlinelite.data.TransferSettingsRepository
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch

/**
 * Writes the link switch from places whose own scope is short-lived.
 *
 * A composable's `rememberCoroutineScope` is cancelled when the screen leaves,
 * and a [android.service.quicksettings.TileService] is unbound as soon as the
 * shade collapses, so either can drop a DataStore write mid-flight and leave
 * the link in the state the user was trying to leave. This scope is
 * process-scoped and fire-and-forget, which is all a one-slot preference
 * needs.
 */
object LinkSwitch {

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    fun set(context: Context, enabled: Boolean) {
        val app = context.applicationContext
        scope.launch { TransferSettingsRepository.setClusterLinkEnabled(app, enabled) }
    }
}
