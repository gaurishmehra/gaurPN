package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Test

class TransferOfferCodecTest {

    private data class GeometryCase(
        val name: String,
        val fileSize: Long,
        val chunkSize: Int,
        val chunkCount: Int,
        val hashCount: Int,
        val want: Boolean,
    )

    private companion object {
        const val CHUNK_SIZE = 1048576
        const val MAX_COUNT = 65536
    }

    @Test
    fun offerGeometryMatchesDesktopBoundaries() {
        val cases = listOf(
            GeometryCase("empty file", 0, CHUNK_SIZE, 0, 0, true),
            GeometryCase("one full chunk", CHUNK_SIZE.toLong(), CHUNK_SIZE, 1, 1, true),
            GeometryCase("partial last chunk", CHUNK_SIZE.toLong() + 1L, CHUNK_SIZE, 2, 2, true),
            GeometryCase(
                "max chunk count",
                MAX_COUNT.toLong() * CHUNK_SIZE,
                CHUNK_SIZE,
                MAX_COUNT,
                MAX_COUNT,
                true,
            ),
            GeometryCase("chunk size mismatch", 1024, CHUNK_SIZE / 2, 1, 1, false),
            GeometryCase("chunk size zero", 1024, 0, 1, 1, false),
            GeometryCase("chunk count overflow", CHUNK_SIZE.toLong(), CHUNK_SIZE, MAX_COUNT + 1, MAX_COUNT + 1, false),
            GeometryCase("negative chunk count", 0, CHUNK_SIZE, -1, 0, false),
            GeometryCase("hash count mismatch", 1024, CHUNK_SIZE, 1, 0, false),
            GeometryCase("size exceeds chunks", CHUNK_SIZE.toLong() + 1L, CHUNK_SIZE, 1, 1, false),
            GeometryCase("negative size", -1, CHUNK_SIZE, 1, 1, false),
            GeometryCase("zero size with chunks", 0, CHUNK_SIZE, 1, 1, false),
            GeometryCase("non-empty with no chunks", 1, CHUNK_SIZE, 0, 0, false),
            GeometryCase("size underclaims the chunk count", 1, CHUNK_SIZE, 2, 2, false),
            GeometryCase("Long max size", Long.MAX_VALUE, CHUNK_SIZE, 1, 1, false),
        )
        for (tc in cases) {
            val got = TransferOfferCodec.offerGeometryOK(
                fileSize = tc.fileSize,
                chunkSize = tc.chunkSize,
                chunkCount = tc.chunkCount,
                hashCount = tc.hashCount,
            )
            assertEquals(tc.name, tc.want, got)
        }
    }

    private fun msg(open: Boolean): String = TransferOfferCodec.offerAuthMessage(
        transferId = "tx-abc123",
        receiverDeviceId = "android-1a2b3c4d",
        senderPubB64 = "QUJD",
        fileHash = "deadbeef",
        chunkCount = 4,
        chunkSize = 262144,
        openOnArrival = open,
    )

    @Test
    fun offerAuthMessageAppendsOpenBitWhenOpenRequested() {
        assertEquals(
            "offer:v2:tx-abc123:android-1a2b3c4d:QUJD:deadbeef:4:262144:1",
            msg(open = true),
        )
    }

    @Test
    fun offerAuthMessageAppendsZeroBitWhenOpenNotRequested() {
        assertEquals(
            "offer:v2:tx-abc123:android-1a2b3c4d:QUJD:deadbeef:4:262144:0",
            msg(open = false),
        )
    }

    @Test
    fun openBitFlipsSignedMessage() {
        org.junit.Assert.assertNotEquals(msg(true), msg(false))
        assertEquals(TransferOfferCodec.openBit(true), "1")
        assertEquals(TransferOfferCodec.openBit(false), "0")
    }

    @Test
    fun resolveMimeTypePrefersResolverMime() {
        assertEquals(
            "text/plain",
            TransferOfferCodec.resolveMimeType("text/plain", "application/pdf"),
        )
    }

    @Test
    fun resolveMimeTypeUsesExtensionMimeWhenResolverReturnsNull() {
        assertEquals(
            "application/pdf",
            TransferOfferCodec.resolveMimeType(null, "application/pdf"),
        )
    }

    @Test
    fun resolveMimeTypeFallsBackToOctetStream() {
        // contentResolver.getType returned null and the extension lookup found nothing.
        assertEquals(
            "application/octet-stream",
            TransferOfferCodec.resolveMimeType(null, null),
        )
        assertEquals(
            "application/octet-stream",
            TransferOfferCodec.resolveMimeType(null, ""),
        )
        assertEquals(
            "application/octet-stream",
            TransferOfferCodec.resolveMimeType("", "  "),
        )
    }
}
