package dev.gaurish.outlinelite.transfer

import java.io.DataInputStream
import java.io.EOFException
import java.io.IOException
import java.io.InputStream
import java.nio.ByteBuffer

/**
 * Reads and authenticates the desktop's sequential screen-frame records.
 * A null result is a clean EOF between records; truncation, bad lengths, and
 * authentication failures are terminal IOExceptions so the viewer never
 * feeds a partial access unit to MediaCodec.
 */
class ScreenFrameReader(
    input: InputStream,
    private val key: ByteArray,
    private val sessionId: String,
) {
    private val input = DataInputStream(input)
    private var frameIndex = 0L

    fun next(): ByteArray? {
        val header = ByteArray(4)
        val first = input.read()
        if (first < 0) return null
        header[0] = first.toByte()
        try {
            input.readFully(header, 1, header.size - 1)
        } catch (e: EOFException) {
            throw IOException("screen stream ended in a frame header", e)
        }
        val length = ByteBuffer.wrap(header).int
        if (length < ScreenStream.MIN_FRAME_BYTES || length > ScreenStream.MAX_FRAME_BYTES) {
            throw IOException("invalid screen frame length $length")
        }
        val record = ByteArray(4 + length)
        header.copyInto(record)
        try {
            input.readFully(record, 4, length)
        } catch (e: EOFException) {
            throw IOException("screen stream ended in frame $frameIndex", e)
        }
        val plain = ScreenStream.openFrame(key, sessionId, frameIndex, record)
            ?: throw IOException("screen frame $frameIndex failed authentication")
        if (plain.isEmpty()) throw IOException("screen frame $frameIndex is empty")
        frameIndex++
        return plain
    }
}
