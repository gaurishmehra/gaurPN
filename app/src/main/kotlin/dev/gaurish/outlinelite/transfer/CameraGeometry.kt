package dev.gaurish.outlinelite.transfer

/**
 * Pure geometry of the camera stream: the clockwise rotation that turns a
 * sensor-native frame upright for the current lens and display, how that
 * rotation swaps the encoder's dimensions, and how the frame rate scales the
 * encoder bitrate. None of this is on the wire — the desktop never sees a
 * rotation or a frame-rate change, only their effect on the encoded frames —
 * so it lives beside [CameraStream] as JVM-pure, table-testable logic.
 *
 * The rotation is applied once, in GL, between the camera and the encoder
 * ([CameraGLPipeline]); the sensor's own orientation never changes mid-stream
 * and the display is only read at session start, so the value is computed
 * once per session and then only ever changed by the user cycling it.
 */
object CameraGeometry {

    /** Standard capture rate; the tier's pinned default. */
    const val FPS_30 = 30

    /** High capture rate; doubles the tier bitrate and pins the AE range. */
    const val FPS_60 = 60

    /**
     * True for the two frame rates a live session can pin. Anything else is
     * rejected by the control path rather than clamped, so a stray value can
     * never half-configure the encoder and the AE lock.
     */
    fun isSupportedFps(fps: Int): Boolean = fps == FPS_30 || fps == FPS_60

    /**
     * The clockwise rotation, in degrees, that turns a frame from the sensor
     * into an upright image on the current display. Back lens: the sensor is
     * mounted clockwise from the device, so the display rotation comes off
     * the sensor orientation. Front lens: the sensor is mounted counter-
     * clockwise, so the display rotation adds. The result is rounded to the
     * nearest quarter turn — sensor orientation and display rotation are
     * multiples of 90 on every device this app runs on, so the rounding is
     * defense, not a correction.
     *
     * A portrait-held phone with the usual 90-degree back sensor rotates 90;
     * the front camera is not mirrored here (the local preview view mirrors
     * itself, the stream must not).
     */
    fun streamRotation(sensorOrientationDeg: Int, displayRotationDeg: Int, front: Boolean): Int {
        val raw = if (front) {
            (sensorOrientationDeg + displayRotationDeg) % 360
        } else {
            (sensorOrientationDeg - displayRotationDeg + 360) % 360
        }
        return roundToQuarterTurn(raw)
    }

    /** Nearest quarter turn, wrapped into [0, 270]. */
    fun roundToQuarterTurn(deg: Int): Int {
        val wrapped = ((deg % 360) + 360) % 360
        return ((wrapped + 45) / 90 * 90) % 360
    }

    /** Encoder surface dimensions for a tier at a rotation. */
    data class EncoderSize(val width: Int, val height: Int)

    /**
     * The encoder's dimensions: the tier's, swapped when the rotation stands
     * the frame up (90/270), so a rotated frame lands in a portrait surface
     * without cropping and an unrotated one keeps the tier's landscape dims.
     */
    fun encoderSize(tier: CameraTier, rotationDeg: Int): EncoderSize =
        if (rotationDeg % 180 == 90) EncoderSize(tier.height, tier.width)
        else EncoderSize(tier.width, tier.height)

    /**
     * The encoder bitrate. The tier's pinned value at 30 fps; doubled at 60
     * so the same per-frame quality survives twice the frames per second.
     */
    fun encoderBitrate(tier: CameraTier, fps: Int): Int =
        if (fps >= FPS_60) tier.bitrate * 2 else tier.bitrate

    /**
     * Bitrate for a new encoder generation. Initial sessions start at the tier
     * target; tier, fps, and rotation changes retain an already constrained
     * value instead of bursting back to the target and refilling the link.
     */
    fun startupBitrate(target: Int, previous: Int): Int {
        require(target > 0) { "target bitrate must be positive" }
        return if (previous > 0) minOf(previous, target) else target
    }

    /** Clean writes between upward steps: about one second at 30 fps. */
    const val ADAPTIVE_RECOVERY_FRAMES = 30

    /** Dropped frames between sync requests: about one second at 30 fps. */
    const val SYNC_REQUEST_FRAME_GAP = 30

    private const val MIN_ADAPTIVE_BITRATE = 250_000

    /**
     * One gentle downstep. Congestion uses the absolute 250 kbps floor rather
     * than a tier-relative floor: a target-sized floor can exceed the measured
     * link forever and prevent the queue from draining. The tier target remains
     * the ceiling for later recovery, not a lower bound during congestion.
     */
    fun adaptiveDownBitrate(current: Int, target: Int): Int {
        if (current <= 0) return 0
        val next = maxOf(MIN_ADAPTIVE_BITRATE, (current * 0.8f).toInt())
        return if (next >= current) current else next
    }

    /** One upward step, capped at the tier target. */
    fun adaptiveUpBitrate(current: Int, target: Int): Int {
        if (current <= 0 || target <= current) return current
        return minOf(target, (current * 1.25f).toInt())
    }

    const val LATENCY_SYNC_MS = 400L
    const val LATENCY_DOWN_MS = 600L
    const val LATENCY_SEVERE_DOWN_MS = 1_500L
    const val LATENCY_UP_MS = 250L
    const val LATENCY_RECOVERY_MS = 6_000L

    /** Requests a clean reference frame before the bitrate downstep threshold. */
    fun latencyNeedsSync(delayMs: Long): Boolean = delayMs >= LATENCY_SYNC_MS

    /** Hysteretic bitrate decision from synchronized encode-to-arrival delay. */
    fun latencyBitrateAction(delayMs: Long, current: Int, target: Int): Int {
        if (current <= 0 || target <= 0) return current
        return when {
            delayMs >= LATENCY_SEVERE_DOWN_MS -> {
                maxOf(MIN_ADAPTIVE_BITRATE, current / 2).coerceAtMost(current)
            }
            delayMs >= LATENCY_DOWN_MS -> adaptiveDownBitrate(current, target)
            delayMs <= LATENCY_UP_MS && current < target -> adaptiveUpBitrate(current, target)
            else -> current
        }
    }

    /**
     * Requires a sustained low-delay window before recovery. One drained queue
     * can produce a single low sample while the old bitrate is still unsafe;
     * stepping up on that sample recreates the congestion cycle.
     */
    class LatencyRecovery(private val sustainedMs: Long) {
        private var lowSinceMs: Long? = null

        fun reset() {
            lowSinceMs = null
        }

        fun stepUpAllowed(delayMs: Long, nowMs: Long, current: Int, target: Int): Boolean {
            if (current <= 0 || target <= current || delayMs > LATENCY_UP_MS) {
                reset()
                return false
            }
            val since = lowSinceMs
            if (since == null || nowMs < since) {
                lowSinceMs = nowMs
                return false
            }
            return nowMs - since >= sustainedMs
        }
    }

    /**
     * The AE target range pinned to exactly [fps] on both ends, as the
     * Camera2Interop option carries it: a closed range, never [fps, 60], so
     * the sensor cannot hand back 15 fps in the dark and silently add
     * hundreds of milliseconds of stream latency.
     */
    fun captureFpsRange(fps: Int): Pair<Int, Int> = Pair(fps, fps)

    // ------------------------------------------------------------- aspect

    /**
     * How a rotated source frame maps into the encoder surface when the two
     * aspect ratios disagree — and they do: sensors hand back 4:3 buffers
     * even when the tier asks for 16:9. Stretching is never an option.
     */
    enum class CameraAspect(val wire: String) {
        /** Center-crop: the image fills the frame; the overflow beyond the destination aspect is cropped away. */
        FILL("fill"),

        /** Letterbox: the whole image stays visible; the remainder of the frame is black bars. */
        FIT("fit");

        companion object {
            fun fromWire(value: String): CameraAspect? = entries.firstOrNull { it.wire == value }
        }
    }

    /**
     * The two numbers the GL draw needs for one aspect decision: the quad's
     * position scale (below 1 shrinks the quad into letterbox bars) and the
     * UV scale (below 1 crops the source center into the frame). Exactly one
     * of the pairs is a no-op (1.0) per mode: FILL crops and never bars, FIT
     * bars and never crops. The source is the camera's buffer size — the
     * rotation is applied first, so the effective source is swapped at
     * quarter turns, exactly as the encoder dims are.
     */
    data class AspectTransform(
        val posScaleX: Float,
        val posScaleY: Float,
        val uvScaleX: Float,
        val uvScaleY: Float,
    )

    private val ASPECT_IDENTITY = AspectTransform(1f, 1f, 1f, 1f)

    /**
     * Aspect mapping between the rotated source and the encoder surface.
     * Degenerate dimensions fall back to the identity rather than dividing
     * by zero — a zero-size window or buffer must not kill the draw loop.
     */
    fun aspectTransform(
        sourceW: Int,
        sourceH: Int,
        destW: Int,
        destH: Int,
        rotationDeg: Int,
        aspect: CameraAspect,
    ): AspectTransform {
        if (sourceW <= 0 || sourceH <= 0 || destW <= 0 || destH <= 0) return ASPECT_IDENTITY
        val swap = rotationDeg % 180 == 90
        val srcW = if (swap) sourceH else sourceW
        val srcH = if (swap) sourceW else sourceH
        val srcAspect = srcW.toFloat() / srcH
        val dstAspect = destW.toFloat() / destH
        return when {
            aspect == CameraAspect.FILL && srcAspect > dstAspect ->
                // Source is wider: keep the full height, crop the sides.
                AspectTransform(1f, 1f, dstAspect / srcAspect, 1f)
            aspect == CameraAspect.FILL ->
                // Source is taller: keep the full width, crop top and bottom.
                AspectTransform(1f, 1f, 1f, srcAspect / dstAspect)
            srcAspect > dstAspect ->
                // FIT with a wider source: full width would overflow, so the
                // quad's height shrinks and bars land top and bottom.
                AspectTransform(1f, dstAspect / srcAspect, 1f, 1f)
            else ->
                // FIT with a taller source: bars land left and right.
                AspectTransform(srcAspect / dstAspect, 1f, 1f, 1f)
        }
    }
}
