package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenPlaybackClockTest {
    @Test
    fun earlyFramesWaitForTheirPresentationTime() {
        val clock = ScreenPlaybackClock()
        assertEquals(ScreenPlaybackDecision(0L, render = true),
            clock.decide(presentationUs = 200_000L, nowUs = 1_000_000L))
        assertEquals(ScreenPlaybackDecision(200_000L, render = true),
            clock.decide(presentationUs = 400_000L, nowUs = 1_000_000L))
        assertEquals(ScreenPlaybackDecision(100_000L, render = true),
            clock.decide(presentationUs = 600_000L, nowUs = 1_300_000L))
        assertEquals(ScreenPlaybackDecision(0L, render = true),
            clock.decide(presentationUs = 800_000L, nowUs = 1_600_000L))
    }

    @Test
    fun moderateLatenessRendersAndSpacesTheNextFrame() {
        val clock = ScreenPlaybackClock()
        clock.decide(presentationUs = 200_000L, nowUs = 1_000_000L)
        val late = clock.decide(presentationUs = 400_000L, nowUs = 1_700_000L)
        assertTrue(late.render)
        assertEquals(0L, late.delayUs)
        assertEquals(0L, clock.droppedFrames)

        val next = clock.decide(presentationUs = 600_000L, nowUs = 1_700_000L)
        assertTrue(next.render)
        assertEquals(200_000L, next.delayUs)
    }

    @Test
    fun onlySeverelyLateDisplayIsSkipped() {
        val clock = ScreenPlaybackClock()
        clock.decide(presentationUs = 200_000L, nowUs = 1_000_000L)
        val late = clock.decide(presentationUs = 600_000L, nowUs = 2_500_000L)
        assertFalse(late.render)
        assertEquals(1L, clock.droppedFrames)

        val next = clock.decide(presentationUs = 800_000L, nowUs = 2_500_000L)
        assertTrue(next.render)
        assertEquals(200_000L, next.delayUs)
        assertEquals(1L, clock.droppedFrames)
    }

    @Test
    fun resetStartsANewPresentationTimeline() {
        val clock = ScreenPlaybackClock()
        clock.decide(presentationUs = 200_000L, nowUs = 1_000_000L)
        clock.decide(presentationUs = 600_000L, nowUs = 2_500_000L)
        clock.reset()
        assertEquals(0L, clock.droppedFrames)
        assertEquals(ScreenPlaybackDecision(0L, render = true),
            clock.decide(presentationUs = 900_000L, nowUs = 5_000_000L))
        assertEquals(ScreenPlaybackDecision(0L, render = true),
            clock.decide(presentationUs = 0L, nowUs = 5_000_000L))
    }
}
