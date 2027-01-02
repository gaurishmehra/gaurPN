package dev.gaurish.outlinelite.transfer

import java.io.ByteArrayOutputStream

/** Optional timing metadata carried inside an encrypted HEVC access unit. */
data class LiveTimestampSample(
    val captureUnixMs: Long,
    val encodeUnixMs: Long,
    val presentationUs: Long,
    val captureValid: Boolean,
    val encodeMonotonicUs: Long = 0L,
)

/**
 * Camera-only timing metadata. The SEI is standard HEVC, so decoders ignore it
 * while the desktop can measure capture and transport delay. No plaintext
 * reaches the relay: the complete access unit is sealed by CameraStream.
 */
object LiveTimestamp {
    private val UUID = byteArrayOf(
        0x67, 0x61, 0x75, 0x72, 0x50, 0x4e, 0x2d, 0x6c,
        0x69, 0x76, 0x65, 0x2d, 0x76, 0x31, 0x00, 0x01,
    )
    private const val PAYLOAD_TYPE_USER_UNREGISTERED = 5
    private const val VERSION = 2
    private const val FLAG_CAPTURE_VALID = 1
    private const val DATA_BYTES_V1 = 26
    private const val DATA_BYTES = 34
    private const val MAX_CAPTURE_AGE_US = 60_000_000L

    /**
     * Converts capture uptime and encode elapsed-realtime into one metadata
     * clock domain. Capture validity uses the camera's uptime; both values
     * sent to the desktop use elapsed realtime so sleep cannot distort deltas.
     */
    fun sample(
        presentationUs: Long,
        captureClockUs: Long,
        encodeClockUs: Long,
        unixMs: Long,
    ): LiveTimestampSample {
        val ageUs = captureClockUs - presentationUs
        val valid = presentationUs > 0L && captureClockUs > 0L && encodeClockUs > 0L &&
            ageUs >= 0L && ageUs <= MAX_CAPTURE_AGE_US
        val captureUnixMs = if (valid) unixMs - ageUs / 1_000L else unixMs
        val clockOffsetUs = encodeClockUs - captureClockUs
        return LiveTimestampSample(
            captureUnixMs = captureUnixMs,
            encodeUnixMs = unixMs,
            presentationUs = presentationUs + clockOffsetUs,
            captureValid = valid,
            encodeMonotonicUs = encodeClockUs,
        )
    }

    /** Inserts one SEI immediately before the first VCL NAL, leaving CSD alone. */
    fun attach(frame: ByteArray, sample: LiveTimestampSample): ByteArray {
        if (parse(frame) != null) return frame
        val firstVcl = nalViews(frame).firstOrNull { it.type in 0..31 } ?: return frame
        val sei = makeSei(sample)
        return frame.copyOfRange(0, firstVcl.start) + sei + frame.copyOfRange(firstVcl.start, frame.size)
    }

    /** Reads the first valid gaurPN timestamp SEI, or null when absent/malformed. */
    fun parse(frame: ByteArray): LiveTimestampSample? {
        for (nal in nalViews(frame)) {
            if (nal.type != 39 || nal.end - nal.payloadStart < 3) continue
            val payload = unescape(frame.copyOfRange(nal.payloadStart + 2, nal.end))
            val parsed = parsePayload(payload) ?: continue
            return parsed
        }
        return null
    }

    private data class NalView(val start: Int, val end: Int, val payloadStart: Int, val type: Int)

    private fun nalViews(frame: ByteArray): List<NalView> {
        val views = mutableListOf<NalView>()
        var index = 0
        while (index + 3 <= frame.size) {
            val startLength = startCodeLength(frame, index)
            if (startLength == 0) {
                index++
                continue
            }
            val payloadStart = index + startLength
            var next = payloadStart
            while (next + 3 <= frame.size && startCodeLength(frame, next) == 0) next++
            val end = if (next + 3 <= frame.size) next else frame.size
            if (payloadStart < end) {
                val type = (frame[payloadStart].toInt() and 0xff) ushr 1 and 0x3f
                views += NalView(index, end, payloadStart, type)
            }
            index = if (end > index) end else index + startLength
        }
        return views
    }

    private fun startCodeLength(frame: ByteArray, index: Int): Int {
        if (index + 4 <= frame.size && frame[index] == 0.toByte() &&
            frame[index + 1] == 0.toByte() && frame[index + 2] == 0.toByte() &&
            frame[index + 3] == 1.toByte()
        ) return 4
        if (index + 3 <= frame.size && frame[index] == 0.toByte() &&
            frame[index + 1] == 0.toByte() && frame[index + 2] == 1.toByte()
        ) return 3
        return 0
    }

    private fun makeSei(sample: LiveTimestampSample): ByteArray {
        val data = ByteArrayOutputStream()
        data.write(VERSION)
        data.write(if (sample.captureValid) FLAG_CAPTURE_VALID else 0)
        data.writeLong(sample.captureUnixMs)
        data.writeLong(sample.encodeUnixMs)
        data.writeLong(sample.presentationUs)
        data.writeLong(sample.encodeMonotonicUs)
        val body = UUID + data.toByteArray()
        val payload = ByteArrayOutputStream()
        payload.write(PAYLOAD_TYPE_USER_UNREGISTERED)
        payload.write(body.size)
        payload.write(body)
        payload.write(0x80)
        val escaped = escape(payload.toByteArray())
        val out = ByteArrayOutputStream()
        out.write(byteArrayOf(0, 0, 0, 1, 0x4e, 0x01))
        out.write(escaped)
        return out.toByteArray()
    }

    private fun parsePayload(payload: ByteArray): LiveTimestampSample? {
        if (payload.size < 3) return null
        var index = 0
        val type = payload[index++].toInt() and 0xff
        if (type != PAYLOAD_TYPE_USER_UNREGISTERED) return null
        var size = 0
        while (true) {
            if (index >= payload.size) return null
            val next = payload[index++].toInt() and 0xff
            size += next
            if (next != 0xff) break
            if (size > 4096) return null
        }
        if (size < UUID.size + 1 || index + size > payload.size) return null
        if (!payload.copyOfRange(index, index + UUID.size).contentEquals(UUID)) return null
        index += UUID.size
        val version = payload[index++].toInt() and 0xff
        val dataBytes = when (version) {
            1 -> DATA_BYTES_V1
            VERSION -> DATA_BYTES
            else -> return null
        }
        if (size != UUID.size + dataBytes) return null
        val flags = payload[index++].toInt() and 0xff
        if (flags and FLAG_CAPTURE_VALID.inv() != 0) return null
        val capture = readLong(payload, index)
        index += 8
        val encode = readLong(payload, index)
        index += 8
        val presentation = readLong(payload, index)
        index += 8
        val encodeMonotonic = if (version == 1) 0L else readLong(payload, index)
        return LiveTimestampSample(
            capture,
            encode,
            presentation,
            flags and FLAG_CAPTURE_VALID != 0,
            encodeMonotonic,
        )
    }

    private fun readLong(bytes: ByteArray, offset: Int): Long {
        var value = 0L
        for (index in offset until offset + 8) {
            value = (value shl 8) or (bytes[index].toLong() and 0xff)
        }
        return value
    }

    private fun ByteArrayOutputStream.writeLong(value: Long) {
        for (shift in 56 downTo 0 step 8) write((value ushr shift).toInt() and 0xff)
    }

    private fun escape(payload: ByteArray): ByteArray {
        val out = ByteArrayOutputStream()
        var zeros = 0
        for (byte in payload) {
            val value = byte.toInt() and 0xff
            if (zeros >= 2 && value <= 3) {
                out.write(3)
                zeros = 0
            }
            out.write(value)
            zeros = if (value == 0) zeros + 1 else 0
        }
        return out.toByteArray()
    }

    private fun unescape(payload: ByteArray): ByteArray {
        val out = ByteArrayOutputStream()
        var zeros = 0
        var index = 0
        while (index < payload.size) {
            val value = payload[index].toInt() and 0xff
            if (zeros >= 2 && value == 3 && index + 1 < payload.size &&
                payload[index + 1].toInt() and 0xff <= 3
            ) {
                index++
                zeros = 0
                continue
            }
            out.write(value)
            zeros = if (value == 0) zeros + 1 else 0
            index++
        }
        return out.toByteArray()
    }
}
