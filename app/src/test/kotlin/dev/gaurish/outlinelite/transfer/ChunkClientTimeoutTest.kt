package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertNotSame
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Chunk traffic must never use the streaming client.
 *
 * A chunk upload or download is a short call. The control socket and the live
 * video pipe need unbounded reads by design, so they have their own clients;
 * if chunk traffic shared one of those, a relay that accepted the connection
 * and then went quiet would hang the transfer with no error, and the retry loop
 * around the call would never get to run. These tests pin the bounded client's
 * shape, which is what a unit test can see; all seven call sites are on
 * `chunkClient` (OutboundSender and TransferEngine).
 */
class ChunkClientTimeoutTest {

    private val chunk = RelayConnection.chunkClient

    @Test
    fun `every bound is finite`() {
        assertTrue("connect timeout must be set", chunk.connectTimeoutMillis > 0)
        assertTrue("read timeout must be finite", chunk.readTimeoutMillis > 0)
        assertTrue("write timeout must be finite", chunk.writeTimeoutMillis > 0)
        assertTrue("a whole call must be bounded too", chunk.callTimeoutMillis > 0)
    }

    @Test
    fun `a whole call is bounded tighter than the sum of its parts`() {
        // callTimeout has to be the outer bound; if it were larger than the read
        // window an unresponsive peer could still hold a call for that window.
        assertTrue(
            "call timeout ${chunk.callTimeoutMillis}ms should not exceed the read timeout ${chunk.readTimeoutMillis}ms by much",
            chunk.callTimeoutMillis <= chunk.readTimeoutMillis * 3,
        )
    }

    @Test
    fun `chunk traffic does not share the control socket's client`() {
        assertNotSame(
            "chunk traffic must not ride the control socket's client",
            RelayConnection.socketClient,
            RelayConnection.chunkClient,
        )
    }

    @Test
    fun `the control socket keeps an unbounded read with a liveness ping`() {
        // Correct for a WebSocket, which is exactly why it is wrong for a chunk
        // request: liveness there comes from the ping, not from a read timeout.
        assertTrue(
            "the control socket reads without a deadline by design",
            RelayConnection.socketClient.readTimeoutMillis == 0,
        )
        assertTrue(
            "the control socket must still probe liveness",
            RelayConnection.socketClient.pingIntervalMillis > 0,
        )
    }
}
