package dev.gaurish.outlinelite.transfer

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class CameraLatencyTest {
    @Test
    fun latencyThresholdsHaveHysteresis() {
        val target = CameraTier.BALANCED.bitrate
        assertEquals(target, CameraGeometry.latencyBitrateAction(599L, target, target))
        assertEquals(CameraGeometry.adaptiveDownBitrate(target, target),
            CameraGeometry.latencyBitrateAction(600L, target, target))
        val reduced = target / 2
        assertEquals(reduced, CameraGeometry.latencyBitrateAction(251L, reduced, target))
        assertEquals(CameraGeometry.adaptiveUpBitrate(reduced, target),
            CameraGeometry.latencyBitrateAction(250L, reduced, target))
    }

    @Test
    fun syncThresholdPrecedesBitrateDownstep() {
        assertFalse(CameraGeometry.latencyNeedsSync(399L))
        assertTrue(CameraGeometry.latencyNeedsSync(400L))
        assertTrue(CameraGeometry.latencyNeedsSync(600L))
    }

    @Test
    fun severeLatencyHalvesBitrateWithoutCrossingTheFloor() {
        val target = CameraTier.BALANCED.bitrate
        assertEquals(2_800_000, CameraGeometry.latencyBitrateAction(1_499L, target, target))
        assertEquals(1_750_000, CameraGeometry.latencyBitrateAction(1_500L, target, target))
        assertEquals(500_000, CameraGeometry.latencyBitrateAction(5_000L, 1_000_000, target))
        assertEquals(250_000, CameraGeometry.latencyBitrateAction(5_000L, 500_000, target))
        assertEquals(437_500, CameraGeometry.latencyBitrateAction(5_000L, 875_000, CameraTier.HIGH.bitrate))
        assertEquals(250_000, CameraGeometry.latencyBitrateAction(5_000L, 437_500, CameraTier.HIGH.bitrate))
    }

    @Test
    fun latencyRecoveryRequiresSustainedLowDelay() {
        val recovery = CameraGeometry.LatencyRecovery(6_000L)
        val current = 2_800_000
        val target = CameraTier.BALANCED.bitrate

        assertFalse(recovery.stepUpAllowed(67L, 1_000L, current, target))
        assertFalse(recovery.stepUpAllowed(67L, 2_000L, current, target))
        assertFalse(recovery.stepUpAllowed(67L, 6_999L, current, target))
        assertTrue(recovery.stepUpAllowed(67L, 7_000L, current, target))

        recovery.reset()
        assertFalse(recovery.stepUpAllowed(67L, 8_000L, current, target))
        assertFalse(recovery.stepUpAllowed(300L, 9_000L, current, target))
        assertFalse(recovery.stepUpAllowed(100L, 15_000L, current, target))
        assertFalse(recovery.stepUpAllowed(100L, 20_999L, current, target))
        assertTrue(recovery.stepUpAllowed(100L, 21_000L, current, target))
    }

    @Test
    fun latencyControlRoundTrip() {
        val peerKey = Crypto.deriveSubKeys("camera-latency-test").second
        val requestId = "req-0011223344556677"
        val json = JSONObject().apply {
            put("request_id", requestId)
            put("session_id", CameraStream.sessionId(peerKey, requestId))
            put("action", "latency")
            put("ts", 1_000L)
            put("delay_ms", 700L)
            put("rtt_ms", 40L)
        }
        val parsed = CameraStream.parseControl(json)!!
        assertEquals(CameraAction.LATENCY, parsed.action)
        assertEquals(700L, parsed.delayMs)
        assertEquals(40L, parsed.rttMs)
    }

    @Test
    fun latencyControlRejectsMissingAndMisplacedFields() {
        val peerKey = Crypto.deriveSubKeys("camera-latency-test").second
        val requestId = "req-0011223344556677"
        val base = JSONObject().apply {
            put("request_id", requestId)
            put("session_id", CameraStream.sessionId(peerKey, requestId))
            put("action", "latency")
            put("ts", 1_000L)
            put("delay_ms", 700L)
        }
        assertNull(CameraStream.parseControl(base))
        base.put("rtt_ms", 40L)
        base.put("tier", "low")
        assertNull(CameraStream.parseControl(base))
    }
}
