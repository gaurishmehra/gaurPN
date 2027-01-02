package dev.gaurish.outlinelite.transfer

/** One output buffer's playback decision. */
data class ScreenPlaybackDecision(
    val delayUs: Long,
    val render: Boolean,
)

/**
 * Event-driven playback pacing for the desktop's 5 fps screen stream.
 *
 * Rendered frames are always at least one frame interval apart, including
 * after a stall. Only output over one second late is skipped; moderate delay
 * is rendered rather than starving the viewer. Skipping display happens after
 * decode, so it cannot break HEVC references or burst into SurfaceView.
 */
class ScreenPlaybackClock {
    private var baseUs: Long? = null
    private var lastRenderUs: Long? = null
    var droppedFrames: Long = 0L
        private set

    fun reset() {
        baseUs = null
        lastRenderUs = null
        droppedFrames = 0L
    }

    fun decide(presentationUs: Long, nowUs: Long): ScreenPlaybackDecision {
        if (presentationUs <= 0L) return ScreenPlaybackDecision(0L, render = true)
        if (baseUs == null) baseUs = nowUs - presentationUs
        val presentationTargetUs = baseUs!! + presentationUs
        val lateUs = nowUs - presentationTargetUs
        if (lateUs > MAX_LATE_US) {
            baseUs = nowUs - presentationUs
            lastRenderUs = nowUs
            droppedFrames++
            return ScreenPlaybackDecision(0L, render = false)
        }

        var targetUs = presentationTargetUs
        val previousRenderUs = lastRenderUs
        if (previousRenderUs != null) {
            targetUs = maxOf(targetUs, previousRenderUs + MIN_RENDER_INTERVAL_US)
        }
        val delayUs = (targetUs - nowUs).coerceAtLeast(0L)
        lastRenderUs = nowUs + delayUs
        return ScreenPlaybackDecision(delayUs, render = true)
    }

    companion object {
        const val MIN_RENDER_INTERVAL_US = 200_000L
        const val MAX_LATE_US = 1_000_000L
    }
}
