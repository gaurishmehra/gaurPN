package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenFreshRequestGateTest {
    @Test
    fun olderResultsBecomeStaleWhenANewerGenerationStarts() {
        val gate = ScreenFreshRequestGate()
        val first = gate.next()
        val second = gate.next()

        assertEquals(1L, first)
        assertEquals(2L, second)
        assertFalse(gate.isCurrent(first))
        assertTrue(gate.isCurrent(second))
    }

    @Test
    fun invalidateRejectsEveryOutstandingResult() {
        val gate = ScreenFreshRequestGate()
        val outstanding = gate.next()
        gate.invalidate()

        assertFalse(gate.isCurrent(outstanding))
        val current = gate.next()
        assertTrue(gate.isCurrent(current))
        assertFalse(gate.isCurrent(outstanding))
    }

    @Test
    fun generationsAreUniqueAndMonotonic() {
        val gate = ScreenFreshRequestGate()
        val tokens = (1..1_000).map { gate.next() }

        assertEquals(1_000, tokens.distinct().size)
        assertEquals(tokens.sorted(), tokens)
        assertTrue(gate.isCurrent(tokens.last()))
        assertFalse(gate.isCurrent(tokens.first()))
    }
}
