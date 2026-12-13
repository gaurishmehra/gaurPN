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
internal object LiveConnection {

    val client: OkHttpClient = OkHttpClient.Builder()
        .socketFactory(NoDelaySocketFactory())
        .connectTimeout(15, TimeUnit.SECONDS)
        // A camera pipe is one request that streams for as long as the viewer
        // watches, so both bounds have to be off.
        .readTimeout(0, TimeUnit.MILLISECONDS)
        .writeTimeout(0, TimeUnit.MILLISECONDS)
        // No ping timer: the relay does the pinging, and an idle client should
        // cost nothing (see RelayConnection).
        .pingInterval(0, TimeUnit.MILLISECONDS)
        .build()
}
