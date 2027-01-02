package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Test

class LiveConnectionTest {
    @Test
    fun liveVideoBufferIsExplicitAndDefaultsMatch() {
        assertEquals(256 * 1024, LIVE_SOCKET_BUFFER_BYTES)
        assertEquals(LIVE_SOCKET_BUFFER_BYTES, NoDelaySocketFactory(LIVE_SOCKET_BUFFER_BYTES).bufferBytes)
        assertEquals(256 * 1024, NoDelaySocketFactory().bufferBytes)
    }

    @Test(expected = IllegalArgumentException::class)
    fun rejectsNonPositiveBufferSize() {
        NoDelaySocketFactory(0)
    }
}
