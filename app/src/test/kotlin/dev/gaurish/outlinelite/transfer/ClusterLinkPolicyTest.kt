package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The link policy is the only place that decides whether the cluster relay
 * socket exists, what carries it, and whether the home screen should warn.
 * Every case below used to be "VPN connected or nothing"; the point of these
 * tests is that the off-tunnel route and the link switch are deliberate
 * branches, not accidental fallthroughs.
 */
class ClusterLinkPolicyTest {

    private fun owner(
        tunnel: Boolean = false,
        enabled: Boolean = true,
        share: Boolean = true,
        token: Boolean = true,
        key: Boolean = true,
        pathDead: Boolean = false,
    ) = ClusterLinkPolicy.owner(
        tunnelConnected = tunnel,
        linkEnabled = enabled,
        shareWithoutVpn = share,
        hasToken = token,
        hasAccessKey = key,
        tunnelPathDead = pathDead,
    )

    @Test
    fun `no cluster key means no link on any route`() {
        for (tunnel in listOf(true, false)) {
            for (share in listOf(true, false)) {
                for (enabled in listOf(true, false)) {
                    assertEquals(
                        "tunnel=$tunnel share=$share enabled=$enabled",
                        ClusterLinkPolicy.Owner.NONE,
                        owner(tunnel = tunnel, share = share, enabled = enabled, token = false),
                    )
                }
            }
        }
    }

    @Test
    fun `a connected tunnel always carries the relay`() {
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, share = false))
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, share = true))
        // A tunnel with no access key still carries the relay: the tunnel is
        // the route, and the access key is only needed off-tunnel.
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, key = false))
    }

    @Test
    fun `the tunnel always carries sharing`() {
        // VPN-without-sharing is a state nobody wants, and the home screen's
        // single Disconnect control relies on that coupling: a session that
        // comes up from the tile or boot must carry the peer plane even if
        // the link was switched off earlier.
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, enabled = false))
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, enabled = true))
    }

    @Test
    fun `the link switch only cancels the off tunnel route`() {
        assertEquals(ClusterLinkPolicy.Owner.NONE, owner(tunnel = false, enabled = false))
        assertEquals(ClusterLinkPolicy.Owner.DIRECT, owner(tunnel = false, enabled = true))
    }

    @Test
    fun `off tunnel needs both the setting and an access key`() {
        assertEquals(ClusterLinkPolicy.Owner.DIRECT, owner(tunnel = false, share = true))
        assertEquals(ClusterLinkPolicy.Owner.NONE, owner(tunnel = false, share = false))
        assertEquals(ClusterLinkPolicy.Owner.NONE, owner(tunnel = false, share = true, key = false))
    }

    @Test
    fun `a reconnecting tunnel does not drop an off tunnel link`() {
        // The phase is only CONNECTED when the tunnel is up; anything else,
        // including CONNECTING and RECONNECTING, is off-tunnel for this
        // decision.
        assertEquals(ClusterLinkPolicy.Owner.DIRECT, owner(tunnel = false))
    }

    @Test
    fun `linkDesired mirrors the owner`() {
        assertTrue(ClusterLinkPolicy.linkDesired(true, true, true, true, true))
        assertTrue(ClusterLinkPolicy.linkDesired(false, true, true, true, true))
        assertFalse(ClusterLinkPolicy.linkDesired(false, true, false, true, true))
        assertTrue(ClusterLinkPolicy.linkDesired(true, false, true, true, true))
        assertFalse(ClusterLinkPolicy.linkDesired(true, true, true, false, true))
    }

    @Test
    fun `a dead tunnel path yields the direct route`() {
        // The VPN is up but its path is blackholed: the link must not be
        // pinned to a route that cannot carry it.
        assertEquals(
            ClusterLinkPolicy.Owner.DIRECT,
            owner(tunnel = true, pathDead = true, share = true, key = true),
        )
    }

    @Test
    fun `a dead tunnel path without the share setting drops the link`() {
        // The user forbade the off-tunnel route; a broken tunnel cannot
        // override that.
        assertEquals(
            ClusterLinkPolicy.Owner.NONE,
            owner(tunnel = true, pathDead = true, share = false),
        )
    }

    @Test
    fun `a dead tunnel path without an access key drops the link`() {
        // Nothing can carry the direct stream without the key.
        assertEquals(
            ClusterLinkPolicy.Owner.NONE,
            owner(tunnel = true, pathDead = true, key = false),
        )
    }

    @Test
    fun `a dead tunnel path respects the link switch`() {
        // The old coupling — the tunnel forces the link up even when the
        // user switched it off — does not extend to the failover: the link
        // switch cancels the off-tunnel route.
        assertEquals(
            ClusterLinkPolicy.Owner.NONE,
            owner(tunnel = true, pathDead = true, enabled = false, share = true),
        )
    }

    @Test
    fun `a healthy tunnel path keeps preferring the tunnel`() {
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true, pathDead = false))
        assertEquals(ClusterLinkPolicy.Owner.TUNNEL, owner(tunnel = true))
    }

    @Test
    fun `sharing only is live link without the tunnel`() {
        assertTrue(ClusterLinkPolicy.offTunnelLive(vpnConnected = false, linkLive = true))
        // Tunnel up: the warning is not for this state, even though the link
        // is live through it.
        assertFalse(ClusterLinkPolicy.offTunnelLive(vpnConnected = true, linkLive = true))
        // Link down: nothing to warn about.
        assertFalse(ClusterLinkPolicy.offTunnelLive(vpnConnected = false, linkLive = false))
        assertFalse(ClusterLinkPolicy.offTunnelLive(vpnConnected = true, linkLive = false))
    }
}
