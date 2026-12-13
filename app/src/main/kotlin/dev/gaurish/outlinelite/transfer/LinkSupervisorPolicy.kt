package dev.gaurish.outlinelite.transfer

/**
 * The convergence rule for the relay control socket.
 *
 * The peer plane is meant to be up whenever the link policy says a link
 * should exist. Every failure path schedules its own retry, but a path that
 * never runs leaves the socket down with nobody coming for it: a close
 * callback lost with the dead flow it belonged to, a policy change landing
 * between two attempts, a process frozen through the retry itself. The
 * supervisor in [RelayConnection] re-reads this rule on a slow cadence, and
 * this object holds the rule so it can be exercised without Android.
 *
 * Pure Kotlin, no imports.
 */
internal object LinkSupervisorPolicy {

    /**
     * Whether the supervisor should start another attempt right now.
     *
     * @param linkDesired the link policy wants a socket at all.
     * @param healthy a socket is open and its last liveness probe passed.
     * @param connecting an attempt holds the single-flight guard.
     * @param retryPending a backoff timer already owns the next attempt.
     * @param handshakeInFlight a socket exists and has not reached its open or
     *   terminal callback yet, so its outcome is still unknown.
     */
    fun shouldAttempt(
        linkDesired: Boolean,
        healthy: Boolean,
        connecting: Boolean,
        retryPending: Boolean,
        handshakeInFlight: Boolean,
    ): Boolean = linkDesired && !healthy && !connecting && !retryPending && !handshakeInFlight
}
