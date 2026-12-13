package dev.gaurish.outlinelite.tunnel

import dev.gaurish.outlinelite.tunnel.RestartRecoveryPolicy.Action
import org.junit.Assert.assertEquals
import org.junit.Test

class RestartRecoveryPolicyTest {

    private fun action(
        userStopped: Boolean = false,
        keepAlive: Boolean = true,
        hasKey: Boolean = true,
    ) = RestartRecoveryPolicy.action(userStopped, keepAlive, hasKey)

    @Test
    fun `recovers when the user wants a tunnel and has a key`() {
        assertEquals(Action.RECONNECT, action())
    }

    @Test
    fun `stays down when the user stopped it`() {
        assertEquals(Action.STAY_DOWN, action(userStopped = true))
    }

    @Test
    fun `stays down when keep-alive is off`() {
        // Off means "do not fight the drop the user asked for".
        assertEquals(Action.STAY_DOWN, action(keepAlive = false))
    }

    @Test
    fun `stays down without an access key`() {
        // Nothing to dial: reconnecting would only post a failing
        // notification on every restart.
        assertEquals(Action.STAY_DOWN, action(hasKey = false))
    }

    @Test
    fun `each refusal alone is enough`() {
        val refusals = listOf(
            action(userStopped = true),
            action(keepAlive = false),
            action(hasKey = false),
        )
        refusals.forEach { assertEquals(Action.STAY_DOWN, it) }
    }

    @Test
    fun `the common restart recovers rather than idling`() {
        // A sticky restart initialises userStopped to false, so the default
        // shape of the decision must be RECONNECT. Getting this wrong leaves
        // a VPN silently off, which is the failure this whole path exists to
        // prevent.
        assertEquals(Action.RECONNECT, action(userStopped = false))
    }
}
