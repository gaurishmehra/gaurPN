package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class LinkSupervisorPolicyTest {

    /** The state a dropped link lands in: wanted, down, nothing pending. */
    private fun attempt(
        linkDesired: Boolean = true,
        healthy: Boolean = false,
        connecting: Boolean = false,
        retryPending: Boolean = false,
        handshakeInFlight: Boolean = false,
    ) = LinkSupervisorPolicy.shouldAttempt(
        linkDesired = linkDesired,
        healthy = healthy,
        connecting = connecting,
        retryPending = retryPending,
        handshakeInFlight = handshakeInFlight,
    )

    @Test
    fun `attempts when a link is wanted and nothing owns the outcome`() {
        assertTrue(attempt())
    }

    @Test
    fun `never attempts without a wanted link`() {
        assertFalse(attempt(linkDesired = false))
    }

    @Test
    fun `leaves a healthy socket alone`() {
        assertFalse(attempt(healthy = true))
    }

    @Test
    fun `defers to an attempt holding the single-flight guard`() {
        assertFalse(attempt(connecting = true))
    }

    @Test
    fun `defers to a pending backoff retry`() {
        assertFalse(attempt(retryPending = true))
    }

    @Test
    fun `defers to a handshake that has not resolved`() {
        assertFalse(attempt(handshakeInFlight = true))
    }

    @Test
    fun `each blocker alone is enough`() {
        // Guards against the rule decaying into an OR or a partial check: a
        // single blocker must suppress the attempt on its own.
        val blockers = listOf(
            attempt(linkDesired = false),
            attempt(healthy = true),
            attempt(connecting = true),
            attempt(retryPending = true),
            attempt(handshakeInFlight = true),
        )
        assertTrue(blockers.none { it })
    }

    @Test
    fun `a zombie socket is still worth replacing`() {
        // Not healthy, no retry pending, no handshake in flight: this is the
        // silent-death case the supervisor exists for. It must attempt.
        assertTrue(attempt(healthy = false, retryPending = false, handshakeInFlight = false))
    }
}
