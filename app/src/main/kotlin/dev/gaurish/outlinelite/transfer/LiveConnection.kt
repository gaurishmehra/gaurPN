package dev.gaurish.outlinelite.transfer

import okhttp3.OkHttpClient
import java.util.concurrent.TimeUnit

/**
 * The client that carries live video, on its own connection pool.
 *
 * Sharing one pool with the control socket and the chunk transport looked
 * harmless because they speak to the same host:port, but OkHttp reuses an idle
 * connection for any request to that host — so a camera pipe and a two-gigabyte
 * upload ended up multiplexed onto one TCP flow to the relay. A retransmit on
 * the upload then stalls every camera frame behind it, which reads as the
 * stream freezing for no reason.
 *
 * A separate client means a separate socket, and on both routes that means a
 * separate stream under it: a distinct loopback connection through the
 * forwarder when the link is direct, and a distinct tunnel flow when it is not.
 * Bulk traffic can no longer head-of-line block live video.
 */
internal const val LIVE_SOCKET_BUFFER_BYTES = 256 * 1024

internal object LiveConnection {

    val client: OkHttpClient = OkHttpClient.Builder()
        .socketFactory(NoDelaySocketFactory(LIVE_SOCKET_BUFFER_BYTES))
        .connectTimeout(15, TimeUnit.SECONDS)
        // The response streams for as long as the viewer watches, so its read
        // timeout stays off. The write backstop exceeds the 120 s accept window
        // so a slow manual accept is never cut off; RelayConnection.linkState
        // stops a dead session earlier than this last-resort bound.
        .readTimeout(0, TimeUnit.MILLISECONDS)
        .writeTimeout(130, TimeUnit.SECONDS)
        // No ping timer: the relay does the pinging, and an idle client should
        // cost nothing (see RelayConnection).
        .pingInterval(0, TimeUnit.MILLISECONDS)
        .build()
}
