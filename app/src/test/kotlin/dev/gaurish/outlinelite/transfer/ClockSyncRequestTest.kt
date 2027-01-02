package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ClockSyncRequestTest {
    private val peerKey = Crypto.deriveSubKeys("clock-sync-request-test").second

    private fun request(clockSync: Boolean?): org.json.JSONObject {
        val now = System.currentTimeMillis()
        val requestId = "req-0011223344556677"
        val requesterId = "reqdev-1234"
        val targetId = "android-test"
        val expiresTs = now + 120_000L
        return RequestCodec.buildRequest(
            requestId = requestId,
            requesterId = requesterId,
            originId = requesterId,
            requesterName = "Desktop",
            targetId = targetId,
            kind = RequestKind.CAMERA,
            expiresTs = expiresTs,
            grant = ClusterCrypto.computeRequestGrant(peerKey, requestId, requesterId, targetId, expiresTs),
            ts = now,
            clockSync = clockSync == true,
        ).apply {
            if (clockSync == null) remove("clock_sync") else put("clock_sync", clockSync)
        }
    }

    @Test
    fun clockSyncFlagIsOptionalAndStrict() {
        assertTrue(RequestCodec.parseRequest(request(true))!!.clockSync)
        assertFalse(RequestCodec.parseRequest(request(false))!!.clockSync)
        assertFalse(RequestCodec.parseRequest(request(null))!!.clockSync)
        assertNull(RequestCodec.parseRequest(request(true).apply { put("clock_sync", "yes") }))
    }
}
