package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class CameraFramePacerTest {

    @Test
    fun initialStreamWaitsForSyncFrame() {
        val pacer = CameraFramePacer(capacity = 2)

        assertEquals(CameraFrameOffer.DROPPED, pacer.offer(byteArrayOf(1), syncFrame = false))
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(2), syncFrame = true))
        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(3), syncFrame = false))

        assertArrayEquals(byteArrayOf(2), pacer.tryReceive())
        assertArrayEquals(byteArrayOf(3), pacer.tryReceive())
        assertNull(pacer.tryReceive())
    }

    @Test
    fun syncFrameDisplacesStaleFramesAndIsNeverDropped() {
        val pacer = CameraFramePacer(capacity = 1)
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(0), syncFrame = true))
        assertArrayEquals(byteArrayOf(0), pacer.tryReceive())

        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(1), syncFrame = false))
        assertEquals(CameraFrameOffer.CONGESTED, pacer.offer(byteArrayOf(2), syncFrame = false))
        assertEquals(CameraFrameOffer.DROPPED, pacer.offer(byteArrayOf(3), syncFrame = false))
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(4), syncFrame = true))

        assertArrayEquals(byteArrayOf(4), pacer.tryReceive())
        assertNull(pacer.tryReceive())
        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(5), syncFrame = false))
        assertArrayEquals(byteArrayOf(5), pacer.tryReceive())
    }

    @Test
    fun syncRequestsAreSpacedAndResetAfterRecovery() {
        val pacer = CameraFramePacer(capacity = 1, syncRequestGap = 3)
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(0), syncFrame = true))
        assertArrayEquals(byteArrayOf(0), pacer.tryReceive())
        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(1), syncFrame = false))

        assertEquals(CameraFrameOffer.CONGESTED, pacer.offer(byteArrayOf(2), syncFrame = false))
        assertEquals(CameraFrameOffer.DROPPED, pacer.offer(byteArrayOf(3), syncFrame = false))
        assertEquals(CameraFrameOffer.SYNC_REQUEST, pacer.offer(byteArrayOf(4), syncFrame = false))
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(5), syncFrame = true))
        assertArrayEquals(byteArrayOf(5), pacer.tryReceive())

        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(6), syncFrame = false))
        assertArrayEquals(byteArrayOf(6), pacer.tryReceive())
    }

    @Test
    fun resetRequiresAFreshSyncFrame() {
        val pacer = CameraFramePacer(capacity = 2)
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(0), syncFrame = true))
        assertArrayEquals(byteArrayOf(0), pacer.tryReceive())
        assertEquals(CameraFrameOffer.QUEUED, pacer.offer(byteArrayOf(1), syncFrame = false))
        assertArrayEquals(byteArrayOf(1), pacer.tryReceive())

        pacer.reset()

        assertEquals(CameraFrameOffer.DROPPED, pacer.offer(byteArrayOf(2), syncFrame = false))
        assertEquals(CameraFrameOffer.SYNC_QUEUED, pacer.offer(byteArrayOf(3), syncFrame = true))
        assertArrayEquals(byteArrayOf(3), pacer.tryReceive())
    }
}
