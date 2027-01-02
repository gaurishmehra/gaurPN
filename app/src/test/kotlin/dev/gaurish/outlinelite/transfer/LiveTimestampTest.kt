package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class LiveTimestampTest {
    private val csd = byteArrayOf(
        0, 0, 0, 1, 0x40, 1, 0x0c, 1,
        0, 0, 1, 0x42, 1, 0x01,
        0, 0, 1, 0x44, 1, 0x02,
    )
    private val vcl = byteArrayOf(0, 0, 1, 0x28, 1, 0x80.toByte(), 0x55)
    private val sample = LiveTimestampSample(
        captureUnixMs = 1_700_000_000_123L,
        encodeUnixMs = 1_700_000_000_456L,
        presentationUs = 123_456L,
        captureValid = true,
        encodeMonotonicUs = 123_456L,
    )

    @Test
    fun attachPreservesCsdAndRoundTripsBeforeVcl() {
        val frame = csd + vcl
        val attached = LiveTimestamp.attach(frame, sample)
        assertArrayEquals(csd, attached.copyOfRange(0, csd.size))
        assertArrayEquals(vcl, attached.copyOfRange(attached.size - vcl.size, attached.size))
        assertEquals(sample, LiveTimestamp.parse(attached))
        val sei = attached.copyOfRange(csd.size, attached.size - vcl.size)
        assertEquals(
            "000000014e01053267617572504e2d6c6976652d763100010201000003018bcfe5687b000003018bcfe569c80000030000030001e2400000030000030001e24080",
            sei.joinToString("") { "%02x".format(it) },
        )
        assertArrayEquals(attached, LiveTimestamp.attach(attached, sample))
    }

    @Test
    fun csdOnlyAndMalformedFramesStayUnchanged() {
        assertArrayEquals(csd, LiveTimestamp.attach(csd, sample))
        assertNull(LiveTimestamp.parse(byteArrayOf(1, 2, 3, 4)))
        assertArrayEquals(byteArrayOf(1, 2, 3, 4), LiveTimestamp.attach(byteArrayOf(1, 2, 3, 4), sample))
    }

    @Test
    fun invalidPresentationTimeFallsBackToEncodeTime() {
        val invalid = LiveTimestamp.sample(
            presentationUs = 0L,
            captureClockUs = 10_000_000L,
            encodeClockUs = 10_000_000L,
            unixMs = 1_700_000_000_999L,
        )
        assertFalse(invalid.captureValid)
        assertEquals(0L, invalid.presentationUs)
        assertEquals(invalid.encodeUnixMs, invalid.captureUnixMs)
        val parsed = LiveTimestamp.parse(LiveTimestamp.attach(csd + vcl, invalid))
        assertEquals(invalid, parsed)
    }

    @Test
    fun captureAgeHasABoundedValidityWindow() {
        val valid = LiveTimestamp.sample(1_000_000L, 61_000_000L, 61_000_000L, 1_700_000_000_000L)
        assertTrue(valid.captureValid)
        val invalid = LiveTimestamp.sample(1_000_000L, 61_000_001L, 61_000_001L, 1_700_000_000_000L)
        assertFalse(invalid.captureValid)
    }

    @Test
    fun captureAndEncodeClocksAreNormalized() {
        val sample = LiveTimestamp.sample(
            presentationUs = 1_000_000L,
            captureClockUs = 10_000_000L,
            encodeClockUs = 15_000_000L,
            unixMs = 1_700_000_000_000L,
        )
        assertEquals(6_000_000L, sample.presentationUs)
        assertEquals(15_000_000L, sample.encodeMonotonicUs)
        assertEquals(1_699_999_991_000L, sample.captureUnixMs)
        assertTrue(sample.captureValid)
    }

    @Test
    fun versionOneRemainsReadable() {
        val legacy = "000000014e01052a67617572504e2d6c6976652d763100010101000003018bcfe5687b000003018bcfe569c80000030000030001e24080"
            .chunked(2).map { it.toInt(16).toByte() }.toByteArray()
        val parsed = LiveTimestamp.parse(csd + legacy + vcl)
        assertEquals(sample.copy(encodeMonotonicUs = 0L), parsed)
    }

    @Test
    fun zeroHeavyTimestampsSurviveEmulationPrevention() {
        val zeroSample = LiveTimestampSample(0L, 0L, 0L, false)
        val attached = LiveTimestamp.attach(csd + vcl, zeroSample)
        assertEquals(zeroSample, LiveTimestamp.parse(attached))
    }
}
