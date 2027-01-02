package dev.gaurish.outlinelite.transfer

import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong
import kotlinx.coroutines.channels.Channel

/** Result of offering one encoded frame to [CameraFramePacer]. */
internal enum class CameraFrameOffer {
    QUEUED,
    SYNC_QUEUED,
    DROPPED,
    CONGESTED,
    SYNC_REQUEST,
}

/**
 * Bounded pacing for predictive video. Non-sync frames are dropped only while
 * waiting for a sync frame; a sync frame drains stale frames and is always
 * given the queue slot. This keeps HEVC reference chains decodable after
 * congestion instead of dropping arbitrary references and smearing for minutes.
 *
 * The first frame after [reset] must be a sync frame. Codec configuration is
 * deliberately not held here; the service sends it separately before frames.
 */
internal class CameraFramePacer(
    capacity: Int,
    private val syncRequestGap: Int = 15,
) {
    init {
        require(capacity > 0) { "capacity must be positive" }
        require(syncRequestGap > 0) { "syncRequestGap must be positive" }
    }

    private val queue = Channel<ByteArray>(capacity)
    private val dropUntilSync = AtomicBoolean(true)
    private val droppedFrames = AtomicLong(0)

    /** Starts a new encoder generation with no stale frames and sync required. */
    fun reset() {
        drain()
        droppedFrames.set(0)
        dropUntilSync.set(true)
    }

    /** Offers one encoded access unit and reports the action the service must take. */
    fun offer(frame: ByteArray, syncFrame: Boolean): CameraFrameOffer {
        if (syncFrame) {
            drain()
            if (queue.trySend(frame).isSuccess) {
                droppedFrames.set(0)
                dropUntilSync.set(false)
                return CameraFrameOffer.SYNC_QUEUED
            }
            dropUntilSync.set(true)
            return CameraFrameOffer.CONGESTED
        }

        if (!dropUntilSync.get() && queue.trySend(frame).isSuccess) {
            return CameraFrameOffer.QUEUED
        }

        val firstCongestion = dropUntilSync.compareAndSet(false, true)
        val dropped = droppedFrames.incrementAndGet()
        return when {
            firstCongestion -> CameraFrameOffer.CONGESTED
            dropped % syncRequestGap == 0L -> CameraFrameOffer.SYNC_REQUEST
            else -> CameraFrameOffer.DROPPED
        }
    }

    /** Receives the next frame, suspending while the queue is empty. */
    suspend fun receive(): ByteArray = queue.receive()

    /** Returns the next frame without suspending, or null when none is ready. */
    fun tryReceive(): ByteArray? = queue.tryReceive().getOrNull()

    /** Drops every queued frame without producing a receive result. */
    fun drain() {
        while (queue.tryReceive().isSuccess) {
            // Stale predictive frame; the next sync frame replaces it.
        }
    }

    /** Closes the queue during service teardown. */
    fun close() {
        queue.close()
    }
}
