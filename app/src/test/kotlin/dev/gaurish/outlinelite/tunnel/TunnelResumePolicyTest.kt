package dev.gaurish.outlinelite.tunnel

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The crash case this rule exists for, and the one it must never cause.
 *
 * Measured on the device before the policy existed: a crash with the tunnel
 * up recovered in about half a second through the notification-listener rebind,
 * and a crash after a deliberate Disconnect made no attempt at all. These tests
 * pin that behaviour so a future edit cannot quietly turn the second case into
 * the first.
 */
class TunnelResumePolicyTest {

    private fun resume(
        tunnelWanted: Boolean = true,
        autoReconnect: Boolean = true,
        phaseConnected: Boolean = false,
        hasKey: Boolean = true,
    ) = TunnelResumePolicy.shouldResume(tunnelWanted, autoReconnect, phaseConnected, hasKey)

    @Test
    fun `resumes after a crash with the tunnel wanted`() {
        // The case that produced the fix: process died while connected.
        assertTrue(resume())
    }

    @Test
    fun `a deliberate disconnect is never overridden`() {
        // The user pressed Disconnect: tunnel_wanted is false, and no crash,
        // rebind, or future refactor may bring the VPN back on its own.
        assertFalse(resume(tunnelWanted = false))
    }

    @Test
    fun `keep-alive off means stay down`() {
        assertFalse(resume(autoReconnect = false))
    }

    @Test
    fun `an already-connected tunnel is left alone`() {
        // No second start() racing a live tunnel.
        assertFalse(resume(phaseConnected = true))
    }

    @Test
    fun `no key means nothing to dial`() {
        assertFalse(resume(hasKey = false))
    }

    @Test
    fun `each refusal alone is enough`() {
        listOf(
            resume(tunnelWanted = false),
            resume(autoReconnect = false),
            resume(phaseConnected = true),
            resume(hasKey = false),
        ).forEach { assertFalse(it) }
    }
}
