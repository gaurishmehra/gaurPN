package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.IOException
import java.io.InputStream

class ScreenFrameReaderTest {
    private val peerKey = Crypto.deriveSubKeys("screen-reader-test-token").second
    private val session = ScreenStream.sessionId(peerKey, "req-0011223344556677")
    private val key = ScreenStream.screenKey(peerKey, session)

    private class OneByteInput(private val delegate: InputStream) : InputStream() {
        override fun read(): Int = delegate.read()
        override fun read(b: ByteArray, off: Int, len: Int): Int =
            delegate.read(b, off, minOf(len, 1))
    }

    @Test
    fun readsSequentialFramesAcrossFragmentedReads() {
        val first = byteArrayOf(0, 0, 0, 1, 0x40, 1, 0, 1)
        val second = byteArrayOf(0, 0, 1, 0x28, 1, 0x80.toByte(), 2)
        val stream = ScreenStream.sealFrame(key, session, 0, first) +
            ScreenStream.sealFrame(key, session, 1, second)
        val reader = ScreenFrameReader(OneByteInput(ByteArrayInputStream(stream)), key, session)

        assertArrayEquals(first, reader.next())
        assertArrayEquals(second, reader.next())
        assertNull(reader.next())
    }

    @Test
    fun rejectsReorderedAndTamperedFrames() {
        val sealed = ScreenStream.sealFrame(key, session, 1, byteArrayOf(1, 2, 3))
        val reader = ScreenFrameReader(ByteArrayInputStream(sealed), key, session)
        try {
            reader.next()
            throw AssertionError("out-of-order frame was accepted")
        } catch (expected: IOException) {
            assertTrue(expected.message!!.contains("authentication"))
        }

        val tampered = ScreenStream.sealFrame(key, session, 0, byteArrayOf(1, 2, 3))
        tampered[tampered.lastIndex] = (tampered.last().toInt() xor 1).toByte()
        val tamperedReader = ScreenFrameReader(ByteArrayInputStream(tampered), key, session)
        try {
            tamperedReader.next()
            throw AssertionError("tampered frame was accepted")
        } catch (expected: IOException) {
            assertTrue(expected.message!!.contains("authentication"))
        }
    }

    @Test
    fun rejectsTruncatedAndOversizedRecords() {
        val sealed = ScreenStream.sealFrame(key, session, 0, byteArrayOf(1, 2, 3))
        val truncated = sealed.copyOf(sealed.size - 1)
        try {
            ScreenFrameReader(ByteArrayInputStream(truncated), key, session).next()
            throw AssertionError("truncated frame was accepted")
        } catch (expected: IOException) {
            assertTrue(expected.message!!.contains("ended"))
        }

        val oversized = byteArrayOf(0x7f, 0xff.toByte(), 0xff.toByte(), 0xff.toByte())
        try {
            ScreenFrameReader(ByteArrayInputStream(oversized), key, session).next()
            throw AssertionError("oversized frame was accepted")
        } catch (expected: IOException) {
            assertTrue(expected.message!!.contains("length"))
        }
    }

    @Test
    fun receiverUrlUsesTheLivePipe() {
        assertEquals(
            "http://127.0.0.1:9876/pipe?transfer_id=$session&role=receiver&flush=1",
            ScreenStream.receiverPipeUrl("127.0.0.1:9876", session),
        )
    }
}
