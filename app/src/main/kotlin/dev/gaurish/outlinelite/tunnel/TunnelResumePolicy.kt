package dev.gaurish.outlinelite.tunnel

/**
 * Whether the tunnel should be resumed after the process came back to life.
 *
 * Android revokes a VPN when its process dies and rebinds the service without
 * re-delivering the start intent, so nothing in the app is told. The
 * notification-listener rebind is the one piece of app code Android reliably
 * restarts, so it is the resurrection point — and it needs a rule that can be
 * exercised without a phone.
 *
 * Pure Kotlin — no Android imports.
 */
internal object TunnelResumePolicy {

    /**
     * @param tunnelWanted the last deliberate action was Connect, persisted
     *   across the death. A deliberate Disconnect clears it, which is what
     *   keeps a recovery hook from restarting a VPN the user switched off.
     * @param autoReconnect the keep-alive setting still allows it.
     * @param phaseConnected the tunnel is already up, so there is nothing to do.
     * @param hasKey an access key is configured to dial with.
     */
    fun shouldResume(
        tunnelWanted: Boolean,
        autoReconnect: Boolean,
        phaseConnected: Boolean,
        hasKey: Boolean,
    ): Boolean = tunnelWanted && autoReconnect && !phaseConnected && hasKey
}
