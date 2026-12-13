package dev.gaurish.outlinelite.transfer

/**
 * Which path carries the cluster relay link.
 *
 * The peer plane never needed the VPN for its cryptography — payloads are
 * sealed end to end and the relay only forwards ciphertext. What the VPN gave
 * the link was transport: an encrypted hop to the server and a relay that is
 * unreachable from anywhere else. Both are still available without turning the
 * tunnel on, because the access key can carry a single Shadowsocks stream to
 * the same loopback-bound relay. This policy names which route is in use, so
 * the socket, the forwarder and the UI all agree on one answer.
 *
 * Pure Kotlin (no Android imports) so the decision is JVM unit-testable.
 */
object ClusterLinkPolicy {

    enum class Owner {
        /** No link: no cluster key, or nothing may carry it. */
        NONE,

        /** The relay is reached inside the VPN tunnel. */
        TUNNEL,

        /** The relay is reached through the access key's Shadowsocks stream. */
        DIRECT,
    }

    /**
     * @param tunnelConnected the VPN phase is CONNECTED.
     * @param linkEnabled the user wants the peer plane at all ("Disconnect" on
     *   the home screen clears this; it is independent of the route).
     * @param shareWithoutVpn the user allows the link to stay up off-tunnel.
     * @param hasToken a cluster key is configured; without it the relay
     *   rejects us and there is nothing to carry.
     * @param hasAccessKey an access key exists to carry a direct stream.
     * @param tunnelPathDead the tunnel is up but its path is not carrying
     *   traffic: connect attempts through the tun time out and pings go
     *   unanswered. A VPN in this state (carrier NAT rebind, upstream lost
     *   with no network callback) still looks CONNECTED to the system, so
     *   without this input the link would be pinned to a route that cannot
     *   deliver, and the phone would stay unreachable until something
     *   external revived the tunnel.
     */
    fun owner(
        tunnelConnected: Boolean,
        linkEnabled: Boolean,
        shareWithoutVpn: Boolean,
        hasToken: Boolean,
        hasAccessKey: Boolean,
        tunnelPathDead: Boolean = false,
    ): Owner = when {
        !hasToken -> Owner.NONE
        // The tunnel never runs without sharing: a session that carried no
        // peer plane would be a thing nobody asked for, and the home screen's
        // single Disconnect control depends on this coupling holding. A dead
        // tunnel path is the one exception: keep the coupling, drop the
        // preference, and let the direct route carry the link.
        tunnelConnected && !tunnelPathDead -> Owner.TUNNEL
        // The link switch can only cancel the off-tunnel route.
        !linkEnabled -> Owner.NONE
        shareWithoutVpn && hasAccessKey -> Owner.DIRECT
        else -> Owner.NONE
    }

    /** Whether a link should exist at all. */
    fun linkDesired(
        tunnelConnected: Boolean,
        linkEnabled: Boolean,
        shareWithoutVpn: Boolean,
        hasToken: Boolean,
        hasAccessKey: Boolean,
    ): Boolean = owner(tunnelConnected, linkEnabled, shareWithoutVpn, hasToken, hasAccessKey) != Owner.NONE

    /**
     * The state the home screen paints red: the peer plane is up while the
     * tunnel is down, so traffic is leaving through the access key instead of
     * the VPN. Worth naming here rather than inline in the UI, because it is a
     * security-relevant distinction, not a decoration.
     */
    fun offTunnelLive(vpnConnected: Boolean, linkLive: Boolean): Boolean = linkLive && !vpnConnected
}
