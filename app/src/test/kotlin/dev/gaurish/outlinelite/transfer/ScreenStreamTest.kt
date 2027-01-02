package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

class ScreenStreamTest {

    private val peerKey = Crypto.deriveSubKeys("screen-test-token").second
    private val requestId = "req-0011223344556677"

    private fun hmac(key: ByteArray, message: String): ByteArray {
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(key, "HmacSHA256"))
        return mac.doFinal(message.toByteArray(Charsets.UTF_8))
    }

    private fun hex(bytes: ByteArray): String = bytes.joinToString("") { String.format("%02x", it) }

    @Test
    fun sessionAndKeyUseTheScreenDomains() {
        val session = ScreenStream.sessionId(peerKey, requestId)
        assertEquals(hex(hmac(peerKey, "gaur-screen-session-v1:$requestId")), session)
        assertEquals(hex(hmac(peerKey, "gaur-screen-v1:$session")), hex(ScreenStream.screenKey(peerKey, session)))
        assertTrue(ScreenStream.isSessionId(session))

        val cameraSession = CameraStream.sessionId(peerKey, requestId)
        assertFalse(session == cameraSession)
        assertFalse(ScreenStream.screenKey(peerKey, session).contentEquals(CameraStream.cameraKey(peerKey, cameraSession)))
    }

    @Test
    fun frameRoundTripUsesScreenAadAndRejectsCameraAad() {
        val session = ScreenStream.sessionId(peerKey, requestId)
        val key = ScreenStream.screenKey(peerKey, session)
        val plaintext = byteArrayOf(0, 0, 0, 1, 0x40, 0x01, 0x0C, 0x01)
        val sealed = ScreenStream.sealFrame(key, session, 0, plaintext)

        assertArrayEquals(plaintext, ScreenStream.openFrame(key, session, 0, sealed))
        assertNull(CameraStream.openFrame(key, session, 0, sealed))
        assertEquals("screen:v1:$session:0", String(ScreenStream.frameAad(session, 0)))
        assertNotNull(sealed)
    }

    @Test
    fun senderUrlSharesTheLowLatencyPipeContract() {
        val session = ScreenStream.sessionId(peerKey, requestId)
        assertEquals(
            "http://127.0.0.1:9876/pipe?transfer_id=$session&role=sender&flush=1",
            CameraStream.senderPipeUrl("127.0.0.1:9876", session),
        )
    }
}
