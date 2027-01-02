package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class CameraTimeSyncTest {
    private val peerKey = Crypto.deriveSubKeys("camera-time-sync-test").second
    private val requestId = "req-0011223344556677"
    private val sessionId = CameraStream.sessionId(peerKey, requestId)
    private val requesterId = "reqdev-1234"

    @Test
    fun pingRoundTripCarriesRequesterAndSendTime() {
        val parsed = CameraStream.parseControl(
            CameraStream.buildPing(requestId, sessionId, requesterId, 1_000L),
        )!!
        assertEquals(CameraAction.PING, parsed.action)
        assertEquals(requestId, parsed.requestId)
        assertEquals(sessionId, parsed.sessionId)
        assertEquals(requesterId, parsed.requesterId)
        assertEquals(1_000L, parsed.ts)
        assertNull(parsed.echoTs)
        assertNull(parsed.receivedTs)
    }

    @Test
    fun pongRoundTripCarriesAllFourTimestamps() {
        val parsed = CameraStream.parseControl(
            CameraStream.buildPong(requestId, sessionId, requesterId, 1_000L, 1_100L, 1_200L),
        )!!
        assertEquals(CameraAction.PONG, parsed.action)
        assertEquals(1_200L, parsed.ts)
        assertEquals(1_000L, parsed.echoTs)
        assertEquals(1_100L, parsed.receivedTs)
        assertEquals(requesterId, parsed.requesterId)
    }

    @Test
    fun malformedTimeSyncControlsAreRejected() {
        val pingWithoutRequester = CameraStream.buildPing(requestId, sessionId, requesterId, 1_000L)
        pingWithoutRequester.remove("requester_id")
        assertNull(CameraStream.parseControl(pingWithoutRequester))

        val pongWithoutReceived = CameraStream.buildPong(requestId, sessionId, requesterId, 1_000L, 1_100L, 1_200L)
        pongWithoutReceived.remove("received_ts")
        assertNull(CameraStream.parseControl(pongWithoutReceived))

        val pingWithEcho = CameraStream.buildPing(requestId, sessionId, requesterId, 1_000L)
        pingWithEcho.put("echo_ts", 1_000L)
        assertNull(CameraStream.parseControl(pingWithEcho))

        val badRequester = CameraStream.buildPing(requestId, sessionId, requesterId, 1_000L)
        badRequester.put("requester_id", "bad:id")
        assertNull(CameraStream.parseControl(badRequester))
    }
}
