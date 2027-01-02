package dev.gaurish.outlinelite.transfer

/**
 * Live screen-share profile. The frame layout and pacing are identical to
 * [CameraStream]; only the session, key, and AAD domains change. This keeps
 * camera and screen sessions cryptographically independent while allowing
 * both to share the encoder, relay pipe, and desktop player.
 */
data class ScreenShareRequest(
    val requestId: String,
    val sessionId: String,
    val targetId: String,
    val targetName: String,
    val expiresTs: Long,
)

object ScreenStream {

    const val SESSION_DOMAIN = "gaur-screen-session-v1"
    const val KEY_DOMAIN = "gaur-screen-v1"
    const val AAD_PREFIX = "screen:v1"
    const val MAX_FRAME_BYTES = CameraStream.MAX_FRAME_BYTES
    const val MIN_FRAME_BYTES = CameraStream.MIN_FRAME_BYTES

    private const val NONCE_BYTES = 12

    fun sessionId(peerCryptoKey: ByteArray, requestId: String): String =
        CameraStream.sessionId(peerCryptoKey, requestId, SESSION_DOMAIN)

    fun screenKey(peerCryptoKey: ByteArray, sessionId: String): ByteArray =
        CameraStream.frameKey(peerCryptoKey, sessionId, KEY_DOMAIN)

    fun isSessionId(value: String): Boolean = CameraStream.isSessionId(value)

    /** Receiver's low-latency relay pipe; the session id is validated hex. */
    fun receiverPipeUrl(host: String, sessionId: String): String {
        require(isSessionId(sessionId)) { "invalid screen session id" }
        return "http://$host/pipe?transfer_id=$sessionId&role=receiver&flush=1"
    }

    fun frameAad(sessionId: String, frameIndex: Long): ByteArray =
        CameraStream.frameAad(sessionId, frameIndex, AAD_PREFIX)

    fun sealFrame(
        key: ByteArray,
        sessionId: String,
        frameIndex: Long,
        plaintext: ByteArray,
        nonce: ByteArray = Crypto.randomBytes(NONCE_BYTES),
    ): ByteArray = CameraStream.sealFrame(key, sessionId, frameIndex, plaintext, nonce, AAD_PREFIX)

    fun openFrame(
        key: ByteArray,
        sessionId: String,
        frameIndex: Long,
        frame: ByteArray,
    ): ByteArray? = CameraStream.openFrame(key, sessionId, frameIndex, frame, AAD_PREFIX)
}
