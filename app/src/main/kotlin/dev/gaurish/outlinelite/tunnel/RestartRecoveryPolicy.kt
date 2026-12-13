package dev.gaurish.outlinelite.tunnel

/**
 * What a reviving `TunnelService` should do when Android restarts it with no
 * intent after a process death.
 *
 * This is the one decision in the recovery path that can be wrong in a way
 * nobody sees: recover when the user stopped the tunnel and it fights them
 * back, or stay down when they wanted it and the VPN is silently off. Both
 * outcomes look identical from the notification shade, so the rule lives here
 * where it can be exercised instead of inside a service callback that only a
 * dead process ever reaches.
 *
 * Pure Kotlin — no Android imports.
 */
internal object RestartRecoveryPolicy {

    enum class Action {
        /** Rebuild the tunnel from the persisted access key. */
        RECONNECT,

        /** Stop the service; the user is not waiting for a tunnel. */
        STAY_DOWN,
    }

    /**
     * @param userStopped the user stopped the tunnel in this process lifetime.
     *   A sticky restart always starts with this false, so it only suppresses
     *   a recovery racing a stop that just happened.
     * @param keepAlive the "keep connection alive" setting. Off means the user
     *   expects the tunnel to stay down when it drops.
     * @param hasKey an access key is configured. Without one there is nothing
     *   to reconnect to, whatever the settings say.
     */
    fun action(userStopped: Boolean, keepAlive: Boolean, hasKey: Boolean): Action = when {
        userStopped -> Action.STAY_DOWN
        !keepAlive -> Action.STAY_DOWN
        !hasKey -> Action.STAY_DOWN
        else -> Action.RECONNECT
    }
}
